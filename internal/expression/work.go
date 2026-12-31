// SPDX-License-Identifier: GPL-3.0-or-later

package expression

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Work is what an expression can ask about a work: one person's library entry
// as GET /library shows it.
type Work struct {
	ID uuid.UUID

	Title, Type, Status, ContentRating string
	Year                               int

	Chapters, Unread, NewChapters, Bookmarks, Downloaded, AttachedSources int
	Started, AutoDownload                                                 bool

	AddedAt time.Time
	// Nil when it never happened, or nobody knows when.
	LastReadAt, LastUpdatedAt, LatestChapterAt *time.Time
}

// Unknown stands for a type, status or content rating that isn't known.
const Unknown = "unknown"

// env is what expr-lang sees. It has no methods, and nothing but the names of
// the language.
type env struct {
	Title         string `expr:"title"`
	Type          string `expr:"type"`
	Status        string `expr:"status"`
	ContentRating string `expr:"content_rating"`
	Year          int    `expr:"year"`

	Chapters        int  `expr:"chapters"`
	Unread          int  `expr:"unread"`
	NewChapters     int  `expr:"new_chapters"`
	Bookmarks       int  `expr:"bookmarks"`
	Downloaded      int  `expr:"downloaded"`
	AttachedSources int  `expr:"attached_sources"`
	Started         bool `expr:"started"`
	AutoDownload    bool `expr:"auto_download"`

	ReadWithin     func(int) bool      `expr:"read_within"`
	UpdatedWithin  func(int) bool      `expr:"updated_within"`
	ReleasedWithin func(int) bool      `expr:"released_within"`
	AddedWithin    func(int) bool      `expr:"added_within"`
	Lower          func(string) string `expr:"lower"`
}

// fields are the names without brackets, and what they give.
var fields = map[string]kind{
	"title": text, "type": text, "status": text, "content_rating": text, "year": number,
	"chapters": number, "unread": number, "new_chapters": number, "bookmarks": number, "downloaded": number, "attached_sources": number,
	"started": truth, "auto_download": truth,
}

type function struct {
	takes, gives kind
	example      string
}

var functions = map[string]function{
	"read_within":     {number, truth, "read_within(30)"},
	"updated_within":  {number, truth, "updated_within(7)"},
	"released_within": {number, truth, "released_within(30)"},
	"added_within":    {number, truth, "added_within(90)"},
	"lower":           {text, text, "lower(title)"},
}

var names = slices.Sorted(maps.Keys(all()))

func all() map[string]bool {
	out := map[string]bool{}
	for k := range fields {
		out[k] = true
	}
	for k := range functions {
		out[k] = true
	}
	return out
}

// newEnv returns an environment, and the function that puts a work in it.
func newEnv(now time.Time) (*env, func(*Work)) {
	var w *Work
	within := func(at func() *time.Time) func(int) bool {
		return func(days int) bool {
			t := at()
			return t != nil && now.Sub(*t) <= time.Duration(days)*24*time.Hour
		}
	}
	e := &env{
		ReadWithin:     within(func() *time.Time { return w.LastReadAt }),
		UpdatedWithin:  within(func() *time.Time { return w.LastUpdatedAt }),
		ReleasedWithin: within(func() *time.Time { return w.LatestChapterAt }),
		AddedWithin:    within(func() *time.Time { return &w.AddedAt }),
		Lower:          strings.ToLower,
	}
	return e, func(next *Work) {
		w = next
		e.Title, e.Type, e.Status, e.ContentRating, e.Year = w.Title, known(w.Type), known(w.Status), known(w.ContentRating), w.Year
		e.Chapters, e.Unread, e.NewChapters, e.Bookmarks = w.Chapters, w.Unread, w.NewChapters, w.Bookmarks
		e.Downloaded, e.AttachedSources, e.Started, e.AutoDownload = w.Downloaded, w.AttachedSources, w.Started, w.AutoDownload
	}
}

func known(s string) string {
	if s == "" {
		return Unknown
	}
	return s
}
