// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/textmatch"
	"github.com/panelarr/server/internal/users"
)

// This file matches the items of a list. The rules, and why, are in
// docs/import.md, "Matching a list": an item is matched by itself only when
// nothing it says speaks against the entry found.

const (
	// maxIDLookups is how many of an item's IDs the metadata service is
	// asked for: one it doesn't know may cost a request at another site.
	maxIDLookups = 5
	// maxLookupTimeouts in a row, and a preview stops asking for IDs of
	// that site: every further try may wait as long. An answer that the
	// site can't be asked costs no time and doesn't count, as the service
	// still knows most IDs itself.
	maxLookupTimeouts = 3
	// lookupTimeout bounds one ID's lookup, which may wait for a
	// provider's rate limit.
	lookupTimeout = 30 * time.Second
	// maxExactReads is how many entries with the title are read beyond the
	// first hits.
	maxExactReads = 3
	// maxCandidates of an item.
	maxCandidates = 5
)

// Why an item of a list needs a choice, for the user.
const (
	whyIDsDisagree = "its IDs lead to different works"
	whyIDShared    = "several works carry its ID"
	whyIDTitle     = "its ID leads to a work with another title"
	whyIDOther     = "the work found has another ID at a site this item gives an ID for"
	whyIDPeople    = "its ID leads to a work with the same title, but other authors"
	whyIDYear      = "its ID leads to a work with the same title, but another year"
	whyIDBoth      = "its ID leads to a work with the same title, but other authors and another year"
	whyNoType      = "the work found is a novel, and the item gives no type"
	whyKind        = "the work found is of another type, for example a novel instead of a comic"
	whyIDUnknown   = "the catalogue doesn't know its IDs"
	whyIDUnchecked = "not all of its IDs could be checked; matching again later may help"
	whySitesDown   = "%s couldn't be asked, so not all of its IDs were looked up; matching again later may help"
)

// everyone sees the whole catalogue: entries above the user's limit are
// looked for too, so one that is clear is reported as not allowed instead
// of not found, and one that isn't still counts as a second one.
func (m *matcher) everyone() library.Viewer {
	return library.Viewer{UserID: m.v.UserID, Admin: true, System: true, Grants: users.AdminGrants()}
}

// listMatch is what the catalogue has for an item of a list.
type listMatch struct {
	// entry is the one entry nothing speaks against, else nil.
	entry *metav1.Entry
	// candidates otherwise, best first; the caller leaves out what the
	// user may not see.
	candidates []library.EntryCandidate
	// why there is no entry, when there is something to say, and the
	// entries that is about, if any.
	why   string
	about []*metav1.Entry
	// plain is what there is to say about IDs that lead nowhere: said
	// instead of why when that is about an entry the user may not see.
	plain string
}

// matchList finds an item's entry by its IDs, then by title and author,
// then by title, year and type. choose is false when the item's own choice
// is gone: then only candidates are wanted.
func (m *matcher) matchList(ctx context.Context, title string, d *ListDetails, choose bool) (listMatch, error) {
	names := append([]string{title}, d.AltTitles...)
	ids, err := m.lookUpIDs(ctx, d.ExternalIDs)
	if err != nil {
		return listMatch{}, err
	}
	why, about := "", ids.entries
	if len(ids.entries) > 0 {
		e, common := ids.decided()
		switch {
		case e != nil:
			about = []*metav1.Entry{e}
			if why = againstID(e, names, d); why == "" {
				why = against(e, d, ids)
			}
			if why == "" && choose {
				return listMatch{entry: e}, nil
			}
		case !common:
			why = whyIDsDisagree
		case len(ids.entries) > 1 || m.seesAll():
			why = whyIDShared
			// With one ID and two works to show, saying so tells of no
			// other one.
			shown, err := m.visible(ctx, ids.entries)
			if err != nil {
				return listMatch{}, err
			}
			if len(ids.leads) == 1 && len(shown) > 1 {
				about = shown
			}
		default:
			// Saying that others carry the ID of the one entry would tell
			// of works this user may not see.
			why = ids.note(d)
		}
	}

	em, err := m.s.lib.MatchEntry(ctx, m.everyone(), names, d.Authors)
	if err != nil {
		return listMatch{}, err
	}
	if em.Missed != nil {
		return listMatch{}, em.Missed // an entry that wasn't read may be a second one
	}
	if len(ids.entries) == 0 {
		if err := m.readExact(ctx, em.Exact, names, d.Authors); err != nil {
			return listMatch{}, err
		}
		if c := clearByTitle(em.Exact, d, ids); c != nil {
			if why, about = against(c.Full, d, ids), []*metav1.Entry{c.Full}; why == "" && choose {
				return listMatch{entry: c.Full}, nil
			}
		}
		if why == "" {
			why, about = ids.note(d), nil
		}
	}

	out := listMatch{why: why, about: about, plain: ids.note(d)}
	have := map[string]bool{}
	add := func(cs ...library.EntryCandidate) {
		for _, c := range cs {
			if id := c.Entry.GetId(); !have[id] {
				have[id] = true
				out.candidates = append(out.candidates, c)
			}
		}
	}
	for _, e := range append(slices.Clone(about), ids.entries...) {
		if ids.leadTo(e) {
			add(library.CandidateOf(e, names, d.Authors))
		}
	}
	add(em.Exact...)
	add(em.Candidates...)
	return out, nil
}

// seesAll reports whether the user may see every entry.
func (m *matcher) seesAll() bool {
	return m.v.AllowsRating("pornographic") && m.v.AllowsRating("unknown") &&
		m.v.InstanceAllows("pornographic") && m.v.InstanceAllows("unknown")
}

// visible are those of es the user may see.
func (m *matcher) visible(ctx context.Context, es []*metav1.Entry) ([]*metav1.Entry, error) {
	var out []*metav1.Entry
	for _, e := range es {
		why, err := m.s.refusal(ctx, m.v, e.GetId(), meta.RatingName(e.GetContentRating()))
		if err != nil {
			return nil, err
		}
		if why == "" {
			out = append(out, e)
		}
	}
	return out, nil
}

// readExact reads the entries that have the title but were too far down
// the hits to be read, such as one found by an alternative title. A few:
// with more, the title is unclear anyway.
func (m *matcher) readExact(ctx context.Context, exact []library.EntryCandidate, names, people []string) error {
	read := 0
	for i := range exact {
		if exact[i].Full != nil {
			continue
		}
		if read++; read > maxExactReads {
			return nil
		}
		e, err := m.s.meta.GetEntry(ctx, exact[i].Entry.GetId(), "", m.everyone().Meta())
		if errors.Is(err, meta.ErrNotFound) {
			continue // stays unread, so nothing is clear
		}
		if err != nil {
			return err
		}
		exact[i] = library.CandidateOf(e, names, people)
	}
	return nil
}

// clearByTitle is the one entry an item's title and author, or its title,
// year and type, leave no choice about. exact are all entries that have
// the title.
func clearByTitle(exact []library.EntryCandidate, d *ListDetails, ids listIDs) *library.EntryCandidate {
	var byAuthor []*library.EntryCandidate
	for i, x := range exact {
		if x.Full == nil {
			return nil // more entries of that title than were read
		}
		if x.AuthorsMatch != nil && *x.AuthorsMatch {
			byAuthor = append(byAuthor, &exact[i])
		}
	}
	if len(byAuthor) == 1 {
		return byAuthor[0]
	}
	if len(exact) != 1 || ids.unchecked {
		return nil
	}
	c := exact[0]
	year := yearOf(c.Full)
	switch {
	case c.AuthorsMatch != nil && !*c.AuthorsMatch,
		d.Year == 0 || year == 0 || apart(d.Year, year) > 1,
		d.Type == "" || d.Type != meta.TypeName(c.Full.GetType()):
		return nil
	}
	return &c
}

func yearOf(e *metav1.Entry) int { return int(e.GetDates().GetStart().GetYear()) }

func apart(a, b int) int { return max(a-b, b-a) }

// listIDs are what an item's IDs lead to.
type listIDs struct {
	// entries are the different entries they lead to.
	entries []*metav1.Entry
	// leads has where each ID that leads somewhere does.
	leads map[ExternalID]idLead
	// unchecked: some couldn't be asked for.
	unchecked bool
	// down are the sites that couldn't be asked.
	down []string
}

// idLead is where one ID leads.
type idLead struct {
	// entries that carry it.
	entries []string
	// more carry it than entries.
	more bool
}

// decided is the entry the IDs leave no choice about: every ID that leads
// somewhere leads to it, and at least one to nothing else. Else nil, and
// common says whether some entry is one every ID leads to, so that what is
// left open is a shared ID rather than IDs that disagree.
func (l listIDs) decided() (e *metav1.Entry, common bool) {
next:
	for _, c := range l.entries {
		alone := false
		for x, lead := range l.leads {
			// A lead that names only some of the carriers: the entry says
			// itself whether it is one.
			if listed, _ := idAt(c, x); !slices.Contains(lead.entries, c.GetId()) && (!lead.more || !listed) {
				continue next
			}
			alone = alone || len(lead.entries) == 1 && !lead.more
		}
		if alone {
			return c, true
		}
		common = true
	}
	return nil, common
}

// leadTo reports whether some ID leads to e: an entry that is only about a
// doubt, found by title, isn't a candidate for its ID.
func (l listIDs) leadTo(e *metav1.Entry) bool {
	return slices.ContainsFunc(l.entries, func(o *metav1.Entry) bool { return o.GetId() == e.GetId() })
}

// note says what kept an item's IDs from deciding.
func (l listIDs) note(d *ListDetails) string {
	switch {
	case len(l.down) > 0:
		return fmt.Sprintf(whySitesDown, strings.Join(l.down, ", "))
	case l.unchecked:
		return whyIDUnchecked
	case len(d.ExternalIDs) > 0:
		return whyIDUnknown
	}
	return ""
}

// lookUpIDs asks the metadata service where an item's IDs lead, in a fixed
// order so that the order of the list changes nothing. An ID that an entry
// found already lists needs no call, until some ID turns out to be shared:
// then others may be too.
func (m *matcher) lookUpIDs(ctx context.Context, xs []ExternalID) (listIDs, error) {
	out := listIDs{leads: map[ExternalID]idLead{}}
	asked, shared := 0, false
	xs = slices.Clone(xs)
	slices.SortFunc(xs, func(a, b ExternalID) int {
		return cmp.Or(strings.Compare(a.Provider, b.Provider), strings.Compare(a.ID, b.ID))
	})
	for _, x := range slices.Compact(xs) {
		if !shared {
			i := slices.IndexFunc(out.entries, func(e *metav1.Entry) bool {
				same, _ := idAt(e, x)
				return same
			})
			if i >= 0 {
				out.leads[x] = idLead{entries: []string{out.entries[i].GetId()}}
				continue
			}
		}
		if m.timeouts[x.Provider] >= maxLookupTimeouts {
			out.couldNotAsk(x.Provider)
			continue
		}
		if asked >= maxIDLookups {
			out.unchecked = true
			continue
		}
		asked++
		found, late, err := m.lookUp(ctx, x)
		var down *meta.ProviderUnavailableError
		switch {
		case errors.Is(err, meta.ErrNotFound):
			m.timeouts[x.Provider] = 0
			continue
		case errors.As(err, &down):
			if late {
				m.timeouts[x.Provider]++
			} else {
				m.timeouts[x.Provider] = 0
			}
			out.couldNotAsk(x.Provider)
			m.s.log.InfoContext(ctx, "import: an ID can't be looked up", "provider", x.Provider, "err", err)
			continue
		case err != nil:
			return listIDs{}, err
		}
		m.timeouts[x.Provider] = 0
		lead := idLead{more: found.More}
		for _, e := range append([]*metav1.Entry{found.Entry}, found.Others...) {
			switch e.GetState() {
			case metadatav1.EntryState_ENTRY_STATE_REMOVED, metadatav1.EntryState_ENTRY_STATE_MERGED:
				continue // no work to add any more
			}
			lead.entries = append(lead.entries, e.GetId())
			if !out.leadTo(e) {
				out.entries = append(out.entries, e)
			}
		}
		if len(lead.entries) > 0 {
			out.leads[x] = lead
			shared = shared || len(lead.entries) > 1 || lead.more
		}
	}
	return out, nil
}

// couldNotAsk notes a site that an ID couldn't be asked at.
func (l *listIDs) couldNotAsk(site string) {
	l.unchecked = true
	if !slices.Contains(l.down, site) {
		l.down = append(l.down, site)
	}
}

// lookUp asks where an ID leads. late reports that no answer came in time.
func (m *matcher) lookUp(ctx context.Context, x ExternalID) (found *meta.ExternalMatch, late bool, err error) {
	limit := m.s.lookupTimeout
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	found, err = m.s.meta.LookupExternal(tctx, x.Provider, x.ID, m.everyone().Meta())
	// The service is told the deadline and may give up just before it.
	late = err != nil && !errors.Is(err, meta.ErrNotFound) && ctx.Err() == nil && time.Since(start) >= limit*9/10
	if late {
		err = &meta.ProviderUnavailableError{Provider: x.Provider, Message: "no answer in time"}
	}
	return found, late, err
}

// idAt reports whether an entry has the ID x, and whether it has another
// one at that site.
func idAt(e *metav1.Entry, x ExternalID) (same, other bool) {
	look := func(ref *metadatav1.ExternalId) {
		switch {
		case ref.GetProvider() != x.Provider || ref.GetId() == "":
		case strings.EqualFold(ref.GetId(), x.ID):
			same = true
		default:
			other = true
		}
	}
	for _, ref := range e.GetExternalIds() {
		look(ref)
	}
	for _, src := range e.GetSources() {
		look(src.GetRef())
	}
	return same, other && !same
}

// against says what of an item speaks against an entry found for it,
// however it was found: "" when nothing does.
func against(e *metav1.Entry, d *ListDetails, ids listIDs) string {
	for _, x := range d.ExternalIDs {
		if slices.Contains(ids.leads[x].entries, e.GetId()) {
			continue // also an ID of an entry merged into this one
		}
		if _, other := idAt(e, x); other {
			return whyIDOther
		}
	}
	a, b := kindOf(d.Type), kindOf(meta.TypeName(e.GetType()))
	if a != "" && b != "" && a != b {
		return whyKind
	}
	// Many titles exist as a novel and as a comic: without a type, the
	// list doesn't say it means the novel.
	if d.Type == "" && b == "prose" {
		return whyNoType
	}
	return ""
}

// againstID says what speaks against the entry an ID leads to: an
// assistant can get an ID wrong. Another author or another year is enough,
// unless the other of the two confirms the entry.
func againstID(e *metav1.Entry, names []string, d *ListDetails) string {
	if !titleFits(names, library.EntryTitles(e)) {
		return whyIDTitle
	}
	people, listed := textmatch.RealNames(library.EntryPeople(e)), textmatch.RealNames(d.Authors)
	year := yearOf(e)
	others := len(people) > 0 && len(listed) > 0 && !textmatch.PeopleOverlap(people, listed)
	shared := len(people) > 0 && len(listed) > 0 && !others
	dated := d.Year != 0 && year != 0
	near := dated && apart(d.Year, year) <= 1
	far := dated && !near
	switch {
	case others && far:
		return whyIDBoth
	case others && !near:
		return whyIDPeople
	case far && !shared:
		return whyIDYear
	}
	return ""
}

// titleFits reports whether one of an item's titles is one of an entry's:
// the same letters and digits, whatever the case, accents, punctuation and
// spaces. Extra words don't fit: they tell a sequel from the work.
func titleFits(names, titles []string) bool {
	key := func(s string) string { return strings.ReplaceAll(textmatch.Normalize(s), " ", "") }
	have := map[string]bool{}
	for _, t := range titles {
		if k := key(t); k != "" {
			have[k] = true
		}
	}
	for _, n := range names {
		if have[key(n)] {
			return true
		}
	}
	return false
}

// kindOf groups the catalogue's types into kinds of work that are never the
// same work, though they may share title and author. "" is a type that says
// nothing, or one the catalogue doesn't have.
func kindOf(typ string) string {
	switch typ {
	case "novel", "light_novel", "web_novel":
		return "prose"
	case "manga", "manhwa", "manhua", "oel", "comic", "western_comic", "graphic_novel", "webcomic", "webtoon",
		"doujinshi", "one_shot", "anthology":
		return "comic"
	case "visual_novel", "artbook", "guidebook", "magazine", "fanfic":
		return typ
	}
	return ""
}
