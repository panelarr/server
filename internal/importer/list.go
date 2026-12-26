// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// FormatList is a list of titles, collected in a draft or uploaded as a
// JSON file.
const FormatList = "list"

// Limits of a list.
const (
	// MaxListItems is how many items one import holds.
	MaxListItems = 5000
	// MaxListBatch is how many items one call adds.
	MaxListBatch = 100
	// MaxListChapters is how many chapters one import holds, as many as a
	// backup: without it, a draft could grow by a request body per call.
	MaxListChapters = 1_000_000
	// MaxListCategories is how many different categories one import has.
	MaxListCategories = 1000
	// MaxListName is the longest name of an import, in characters.
	MaxListName = 100

	maxItemChapters   = 5000
	maxItemCategories = 50
	maxAltTitles      = 50
	maxAuthors        = 20
	maxExternalIDs    = 20
	maxTitleLen       = 500
	maxAuthorLen      = 200
	maxIDLen          = 200
	maxCategoryLen    = 100
	maxChapterNumber  = 100_000
	maxPage           = 10_000
	minYear, maxYear  = 1800, 2200
	// maxItemSize is the most JSON one item of a file may take, as much
	// as a request body of a batch.
	maxItemSize = 1 << 20
	// maxFileErrors is how many problems of a file are reported at once.
	maxFileErrors = 20
)

var (
	typePattern     = regexp.MustCompile(`^[a-z_]{1,40}$`)
	providerPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,49}$`)
)

// ListItem is one title of a list, as the caller gives it. The same shape
// is read from an uploaded file.
type ListItem struct {
	Ref         string        `json:"ref" required:"true"`
	Title       string        `json:"title" required:"true"`
	AltTitles   []string      `json:"alt_titles"`
	Authors     []string      `json:"authors"`
	Year        *int          `json:"year"`
	Type        *string       `json:"type"`
	ExternalIDs []ExternalID  `json:"external_ids"`
	EntryID     *string       `json:"entry_id"`
	AddedAt     *time.Time    `json:"added_at"`
	LastReadAt  *time.Time    `json:"last_read_at"`
	ReadThrough *float64      `json:"read_through"`
	Chapters    []ListChapter `json:"chapters"`
	Categories  []string      `json:"categories"`
}

// ListChapter is the reading of one chapter of a list's item.
type ListChapter struct {
	Number   *float64   `json:"number" required:"true"`
	Read     bool       `json:"read"`
	Page     int        `json:"page"`
	ReadAt   *time.Time `json:"read_at"`
	Bookmark bool       `json:"bookmark"`
}

// ExternalID is a title's ID at another site.
type ExternalID struct {
	Provider string `json:"provider" required:"true"`
	ID       string `json:"id" required:"true"`
}

// ListDetails is what only an item of a list has, stored with it
// (import_items.list).
type ListDetails struct {
	AltTitles   []string     `json:"alt_titles,omitempty"`
	Authors     []string     `json:"authors,omitempty"`
	Year        int          `json:"year,omitempty"`
	Type        string       `json:"type,omitempty"`
	ExternalIDs []ExternalID `json:"external_ids,omitempty"`
	// EntryID is the catalogue entry the caller chose; the row's own
	// entry_id is what the preview found.
	EntryID     string     `json:"entry_id,omitempty"`
	LastReadAt  *time.Time `json:"last_read_at,omitempty"`
	ReadThrough *float64   `json:"read_through,omitempty"`
	Counts      ListCounts `json:"counts"`
}

// ListCounts count the chapters kept of an item, so an import's totals
// need no look into every item's chapters.
type ListCounts struct {
	Chapters   int32 `json:"chapters"`
	InProgress int32 `json:"in_progress"`
	Dated      int32 `json:"dated"`
}

// FieldError says what isn't right with a field of a list.
type FieldError struct {
	Field, Message string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

// BadListError is an uploaded file that isn't a usable list: everything
// found wrong with it, up to a limit.
type BadListError struct{ Errors []FieldError }

func (e *BadListError) Error() string {
	if len(e.Errors) == 0 {
		return "not a usable list"
	}
	return e.Errors[0].Error()
}

// listRow is a valid item, ready to be stored.
type listRow struct {
	ref, title, author string
	addedAt            *time.Time
	categories         []string
	chapters           []byte
	read, bookmarks    int32
	list               []byte
	counts             ListCounts
}

// rowOfItem checks an item and builds its row.
func rowOfItem(it ListItem) (listRow, *FieldError) {
	bad := func(field, format string, args ...any) (listRow, *FieldError) {
		return listRow{}, &FieldError{Field: field, Message: fmt.Sprintf(format, args...)}
	}
	row := listRow{}
	det := ListDetails{}
	var ferr *FieldError
	if row.ref, ferr = cleanText("ref", it.Ref, maxIDLen); ferr != nil {
		return listRow{}, ferr
	}
	if row.title, ferr = cleanText("title", it.Title, maxTitleLen); ferr != nil {
		return listRow{}, ferr
	}
	if det.AltTitles, ferr = cleanTexts("alt_titles", it.AltTitles, maxAltTitles, maxTitleLen); ferr != nil {
		return listRow{}, ferr
	}
	if det.Authors, ferr = cleanTexts("authors", it.Authors, maxAuthors, maxAuthorLen); ferr != nil {
		return listRow{}, ferr
	}
	row.author = strings.Join(det.Authors, ", ")
	if it.Year != nil {
		if det.Year = *it.Year; det.Year < minYear || det.Year > maxYear {
			return bad("year", "must be from %d to %d", minYear, maxYear)
		}
	}
	if it.Type != nil {
		if det.Type = *it.Type; !typePattern.MatchString(det.Type) {
			return bad("type", "must be 1 to 40 lower case letters or _, e.g. manga or light_novel")
		}
	}
	if len(it.ExternalIDs) > maxExternalIDs {
		return bad("external_ids", "at most %d", maxExternalIDs)
	}
	for i, x := range it.ExternalIDs {
		if !providerPattern.MatchString(x.Provider) {
			return bad(fmt.Sprintf("external_ids.%d.provider", i), "must be a site's key of 1 to 50 lower case letters, digits, ., _ or -, e.g. anilist")
		}
		id, ferr := cleanText(fmt.Sprintf("external_ids.%d.id", i), x.ID, maxIDLen)
		if ferr != nil {
			return listRow{}, ferr
		}
		det.ExternalIDs = append(det.ExternalIDs, ExternalID{Provider: x.Provider, ID: id})
	}
	if it.EntryID != nil {
		if det.EntryID, ferr = cleanText("entry_id", *it.EntryID, maxIDLen); ferr != nil {
			return listRow{}, ferr
		}
	}
	if row.addedAt, ferr = cleanTime("added_at", it.AddedAt); ferr != nil {
		return listRow{}, ferr
	}
	if det.LastReadAt, ferr = cleanTime("last_read_at", it.LastReadAt); ferr != nil {
		return listRow{}, ferr
	}
	if it.ReadThrough != nil {
		if ferr := checkNumber("read_through", *it.ReadThrough); ferr != nil {
			return listRow{}, ferr
		}
		det.ReadThrough = it.ReadThrough
	}
	cats, ferr := cleanTexts("categories", it.Categories, maxItemCategories, maxCategoryLen)
	if ferr != nil {
		return listRow{}, ferr
	}
	row.categories = []string{}
	for _, c := range cats {
		if !slices.Contains(row.categories, c) {
			row.categories = append(row.categories, c)
		}
	}

	if len(it.Chapters) > maxItemChapters {
		return bad("chapters", "at most %d", maxItemChapters)
	}
	chs := []Chapter{}
	listed := map[float64]Chapter{}
	for i, c := range it.Chapters {
		field := fmt.Sprintf("chapters.%d.", i)
		if c.Number == nil {
			return bad(field+"number", "is missing")
		}
		if ferr := checkNumber(field+"number", *c.Number); ferr != nil {
			return listRow{}, ferr
		}
		if c.Page < 0 || c.Page > maxPage {
			return bad(field+"page", "must be from 0 to %d", maxPage)
		}
		at, ferr := cleanTime(field+"read_at", c.ReadAt)
		if ferr != nil {
			return listRow{}, ferr
		}
		if !c.Read && !c.Bookmark && c.Page == 0 {
			if at != nil {
				return bad(field+"read", "a chapter with read_at needs read, page or bookmark, or none of it would be kept")
			}
			continue // nothing to import
		}
		ch := Chapter{Number: float32(*c.Number), Read: c.Read, Page: int64(c.Page), Bookmark: c.Bookmark}
		if at != nil {
			ch.ReadAt = at.UnixMilli()
		}
		// Placing merges a number's entries into one, losing a page or time.
		if first, ok := listed[*c.Number]; ok {
			if first == ch {
				continue // the same twice
			}
			return bad(field+"number", "an earlier chapter of this item has the same number, with other data")
		}
		listed[*c.Number] = ch
		if at != nil {
			det.Counts.Dated++
		}
		switch {
		case c.Read:
			row.read++
		case c.Page > 0:
			det.Counts.InProgress++
		}
		if c.Bookmark {
			row.bookmarks++
		}
		chs = append(chs, ch)
	}
	det.Counts.Chapters = int32(len(chs)) //nolint:gosec // at most maxItemChapters
	row.counts = det.Counts
	var err error
	if row.chapters, err = json.Marshal(chs); err != nil {
		return bad("chapters", "%v", err)
	}
	if row.list, err = json.Marshal(det); err != nil {
		return bad("", "%v", err)
	}
	return row, nil
}

// cleanText trims a text and checks it: not blank, not too long and
// without NUL, which PostgreSQL can't store.
func cleanText(field, s string, longest int) (string, *FieldError) {
	s = strings.TrimSpace(s)
	switch {
	case s == "":
		return "", &FieldError{field, "can't be blank"}
	case utf8.RuneCountInString(s) > longest:
		return "", &FieldError{field, fmt.Sprintf("at most %d characters", longest)}
	case strings.ContainsRune(s, 0):
		return "", &FieldError{field, "can't contain the NUL character (U+0000)"}
	}
	return s, nil
}

func cleanTexts(field string, ss []string, most, longest int) ([]string, *FieldError) {
	if len(ss) > most {
		return nil, &FieldError{field, fmt.Sprintf("at most %d", most)}
	}
	var out []string
	for i, s := range ss {
		s, ferr := cleanText(fmt.Sprintf("%s.%d", field, i), s, longest)
		if ferr != nil {
			return nil, ferr
		}
		out = append(out, s)
	}
	return out, nil
}

// cleanTime refuses times at or before 1970, which other apps write for
// "unknown": they would show as real dates.
func cleanTime(field string, t *time.Time) (*time.Time, *FieldError) {
	if t == nil {
		return nil, nil
	}
	if t.UnixMilli() <= 0 {
		return nil, &FieldError{field, "must be after 1970-01-01; leave it out when it isn't known"}
	}
	u := t.UTC()
	return &u, nil
}

// checkNumber checks a chapter number. Imports keep numbers as 32-bit
// floats, as backups do, so one that wouldn't come back the same is
// refused instead of landing on another chapter.
func checkNumber(field string, n float64) *FieldError {
	if math.IsNaN(n) || n < 0 || n > maxChapterNumber {
		return &FieldError{field, fmt.Sprintf("must be from 0 to %d", maxChapterNumber)}
	}
	if number(float32(n)) != n {
		return &FieldError{field, "has too many digits: at most 7"}
	}
	return nil
}

// listBudget is what an import holds, against what it may hold.
type listBudget struct {
	items, chapters int32
	categories      map[string]bool
}

// admit counts row in, or says which limit it is over. replaces is the
// chapter count of the item row replaces, or -1 for a new item.
func (b *listBudget) admit(row listRow, replaces int32) *FieldError {
	items, chapters := b.items, b.chapters+row.counts.Chapters
	if replaces < 0 {
		items++
	} else {
		chapters -= replaces
	}
	fresh := 0
	for _, c := range row.categories {
		if !b.categories[c] {
			fresh++
		}
	}
	switch {
	case items > MaxListItems:
		return &FieldError{"ref", fmt.Sprintf("the import is full: at most %d items", MaxListItems)}
	case chapters > MaxListChapters:
		return &FieldError{"chapters", fmt.Sprintf("the import is full: at most %d chapters over all items", MaxListChapters)}
	case len(b.categories)+fresh > MaxListCategories:
		return &FieldError{"categories", fmt.Sprintf("the import has too many categories: at most %d different ones", MaxListCategories)}
	}
	b.items, b.chapters = items, chapters
	for _, c := range row.categories {
		b.categories[c] = true
	}
	return nil
}

// readList reads a list from a JSON file: {"name": …, "items": [ … ]}.
// Items are decoded one at a time, so what is in memory is the largest
// item's text and the rows. The file is taken whole or not at all: a
// *BadListError names everything wrong with it, up to maxFileErrors.
func readList(r io.Reader) (string, []listRow, error) {
	// Some editors start a file with a byte order mark.
	br := bufio.NewReader(r)
	if b, _ := br.Peek(3); string(b) == "\xef\xbb\xbf" {
		_, _ = br.Discard(3)
	}
	dec := json.NewDecoder(br)
	var errs []FieldError
	bad := func(field, message string) error {
		errs = append(errs, FieldError{field, clip(message)})
		return &BadListError{errs}
	}
	// broken is a file that can't be read on: not JSON, or cut short.
	broken := func(err error) error {
		var syn *json.SyntaxError
		switch {
		case errors.As(err, &syn):
			return bad("file", fmt.Sprintf("not valid JSON at byte %d: %s", syn.Offset, syn.Error()))
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return bad("file", "not valid JSON: the file ends too early")
		}
		return err
	}
	expect := func(field string, want json.Delim, what string) error {
		t, err := dec.Token()
		if err != nil {
			return broken(err)
		}
		if t != want {
			return bad(field, "must be "+what)
		}
		return nil
	}
	if err := expect("file", '{', "a JSON object with items"); err != nil {
		return "", nil, err
	}
	var name string
	var rows []listRow
	seen, refs := map[string]bool{}, map[string]bool{}
	budget := listBudget{categories: map[string]bool{}}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", nil, broken(err)
		}
		key, _ := t.(string)
		if seen[key] {
			return "", nil, bad(key, "is there twice")
		}
		seen[key] = true
		switch key {
		case "name":
			var raw json.RawMessage
			if err := dec.Decode(&raw); err != nil {
				return "", nil, broken(err)
			}
			if isNull(raw) {
				return "", nil, bad("name", whyNull)
			}
			if err := json.Unmarshal(raw, &name); err != nil {
				return "", nil, bad("name", "must be text")
			}
			if name != "" {
				var ferr *FieldError
				if name, ferr = cleanText("name", name, MaxListName); ferr != nil {
					return "", nil, bad(ferr.Field, ferr.Message)
				}
			}
		case "items":
			if err := expect("items", '[', "a list"); err != nil {
				return "", nil, err
			}
			for i := 0; dec.More(); i++ {
				if i >= MaxListItems {
					return "", nil, bad("items", fmt.Sprintf("at most %d", MaxListItems))
				}
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return "", nil, broken(err)
				}
				row, ferr := rowOfRaw(raw)
				if ferr == nil && refs[row.ref] {
					ferr = &FieldError{"ref", "an earlier item has the same ref"}
				}
				if ferr == nil {
					refs[row.ref] = true
					ferr = budget.admit(row, -1)
				}
				if ferr != nil {
					err := bad(strings.TrimSuffix(fmt.Sprintf("items.%d.%s", i, ferr.Field), "."), ferr.Message)
					if len(errs) >= maxFileErrors {
						return "", nil, err
					}
					continue
				}
				rows = append(rows, row)
			}
			if _, err := dec.Token(); err != nil { // the closing ]
				return "", nil, broken(err)
			}
		default:
			return "", nil, bad(key, "isn't a field of a list")
		}
	}
	if _, err := dec.Token(); err != nil { // the closing }
		return "", nil, broken(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", nil, bad("file", "has something after the list")
	}
	if len(errs) > 0 {
		return "", nil, &BadListError{errs}
	}
	if len(rows) == 0 {
		return "", nil, bad("items", "at least one")
	}
	return name, rows, nil
}

// CheckListItem says what is wrong with one item as JSON, or nil: what a
// call or a file takes of it.
func CheckListItem(raw json.RawMessage) *FieldError {
	_, ferr := rowOfRaw(raw)
	return ferr
}

// rowOfRaw decodes one item of a file, as strictly as the API's own
// validation.
func rowOfRaw(raw json.RawMessage) (listRow, *FieldError) {
	if len(raw) > maxItemSize {
		return listRow{}, &FieldError{"", fmt.Sprintf("at most %d KiB of JSON per item", maxItemSize>>10)}
	}
	var it ListItem
	if ferr := decodeStrict("", raw, reflect.ValueOf(&it).Elem()); ferr != nil {
		return listRow{}, ferr
	}
	return rowOfItem(it)
}

const (
	whyNull         = "can't be null; leave it out"
	whyNullRequired = "can't be null; it is required, so give it a value"
)

func isNull(raw []byte) bool { return string(raw) == "null" }

// decodeStrict reads raw, the value of the field at path, into v. Unlike
// encoding/json it refuses null and a name in another letter case, as the
// API does, and it says which field is wrong.
func decodeStrict(path string, raw json.RawMessage, v reflect.Value) *FieldError {
	if isNull(raw) {
		return &FieldError{path, whyNull}
	}
	if v.Kind() == reflect.Pointer {
		v.Set(reflect.New(v.Type().Elem()))
		v = v.Elem()
	}
	at := func(name string) string {
		if path == "" {
			return name
		}
		return path + "." + name
	}
	switch {
	case v.Type() == reflect.TypeFor[time.Time]():
		if json.Unmarshal(raw, v.Addr().Interface()) != nil {
			return &FieldError{path, "must be a date and time, e.g. 2024-03-01T10:00:00Z"}
		}
	case v.Kind() == reflect.Struct:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return &FieldError{path, "must be an object"}
		}
		for i := range v.NumField() {
			name := v.Type().Field(i).Tag.Get("json")
			val, ok := fields[name]
			if !ok {
				continue
			}
			delete(fields, name)
			if isNull(val) && v.Type().Field(i).Tag.Get("required") != "" {
				return &FieldError{at(name), whyNullRequired}
			}
			if ferr := decodeStrict(at(name), val, v.Field(i)); ferr != nil {
				return ferr
			}
		}
		if len(fields) > 0 {
			return &FieldError{path, fmt.Sprintf("unknown field %q", slices.Sorted(maps.Keys(fields))[0])}
		}
	case v.Kind() == reflect.Slice:
		var elems []json.RawMessage
		if json.Unmarshal(raw, &elems) != nil {
			return &FieldError{path, "must be a list"}
		}
		v.Set(reflect.MakeSlice(v.Type(), len(elems), len(elems)))
		for i, e := range elems {
			if ferr := decodeStrict(at(strconv.Itoa(i)), e, v.Index(i)); ferr != nil {
				return ferr
			}
		}
	default:
		if err := json.Unmarshal(raw, v.Addr().Interface()); err != nil {
			var te *json.UnmarshalTypeError
			if errors.As(err, &te) {
				return &FieldError{path, "must be " + wantedType(v.Kind()) + ", not " + givenType(te.Value)}
			}
			return &FieldError{path, strings.TrimPrefix(err.Error(), "json: ")}
		}
	}
	return nil
}

func wantedType(k reflect.Kind) string {
	switch k { //nolint:exhaustive // the kinds a list's fields have
	case reflect.String:
		return "text"
	case reflect.Bool:
		return "true or false"
	case reflect.Int:
		return "a whole number"
	}
	return "a number"
}

// givenType names what encoding/json says it found.
func givenType(value string) string {
	switch value {
	case "string":
		return "text"
	case "bool":
		return "true or false"
	case "object":
		return "an object"
	case "array":
		return "a list"
	}
	return value // "number 1.5"
}

// clip shortens a message that may quote the file.
func clip(s string) string {
	const longest = 200
	if utf8.RuneCountInString(s) <= longest {
		return s
	}
	return string([]rune(s)[:longest]) + "…"
}
