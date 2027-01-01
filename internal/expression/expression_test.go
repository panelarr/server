// SPDX-License-Identifier: GPL-3.0-or-later

package expression

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var now = time.Date(2030, 5, 20, 12, 0, 0, 0, time.UTC)

func ago(days float64) *time.Time {
	t := now.Add(-time.Duration(days * 24 * float64(time.Hour)))
	return &t
}

// shelf is a small library in which the works differ in what people ask for.
var shelf = []Work{
	{Title: "Caught Up", Type: "manga", Status: "releasing", ContentRating: "safe", Year: 2019, Chapters: 40, Started: true, AttachedSources: 2, AddedAt: *ago(400), LastReadAt: ago(2), LastUpdatedAt: ago(3), LatestChapterAt: ago(3)},
	{Title: "Behind", Type: "manhwa", Status: "releasing", ContentRating: "suggestive", Year: 2021, Chapters: 80, Unread: 50, NewChapters: 4, Bookmarks: 1, Downloaded: 10, Started: true, AutoDownload: true, AttachedSources: 1, AddedAt: *ago(30), LastReadAt: ago(29.9), LastUpdatedAt: ago(30.1), LatestChapterAt: ago(60)},
	{Title: "Untouched", Type: "manga", Status: "completed", ContentRating: "erotic", Year: 2001, Chapters: 12, Unread: 12, AttachedSources: 1, AddedAt: *ago(1)},
	{Title: "Empty", AddedAt: *ago(4000)},
}

func titles(works []Work) string {
	out := make([]string, len(works))
	for i, w := range works {
		out[i] = w.Title
	}
	return strings.Join(out, ",")
}

func TestFilter(t *testing.T) {
	t.Parallel()
	const everything = "Caught Up,Behind,Untouched,Empty"
	for source, want := range map[string]string{
		// The one it is all about: hide what is caught up, and only that.
		"!(unread == 0 && started)":          "Behind,Untouched,Empty",
		"not (unread == 0 and started)":      "Behind,Untouched,Empty",
		"unread > 0 || !started":             "Behind,Untouched,Empty",
		"unread > 0":                         "Behind,Untouched",
		"started":                            "Caught Up,Behind",
		"started == false":                   "Untouched,Empty",
		"auto_download":                      "Behind",
		"new_chapters >= 1":                  "Behind",
		"bookmarks != 0":                     "Behind",
		"downloaded < chapters":              "Caught Up,Behind,Untouched",
		"unread * 2 > chapters":              "Behind,Untouched",
		"chapters - unread == 30":            "Behind",
		"chapters + 1 == 1":                  "Empty",
		"-unread < 0":                        "Behind,Untouched",
		"10 < unread && unread <= 12":        "Untouched",
		"unread > 11.5":                      "Behind,Untouched",
		"attached_sources == 0":              "Empty",
		"attached_sources in [1, 2]":         "Caught Up,Behind,Untouched",
		"status == \"unknown\"":              "Empty",
		"type == 'unknown'":                  "Empty",
		"(unread > 0) == started":            "Behind,Empty",
		"type in [\"manga\", \"manhwa\"]":    "Caught Up,Behind,Untouched",
		"status not in [\"completed\"]":      "Caught Up,Behind,Empty",
		"content_rating in []":               "",
		"year == 0":                          "Empty",
		"year >= 2019":                       "Caught Up,Behind",
		"title contains \"up\"":              "",
		"lower(title) contains \"up\"":       "Caught Up",
		"title startsWith \"Un\"":            "Untouched",
		"title not endsWith \"d\"":           "Caught Up,Empty",
		"title matches \"^(Beh|Emp)\"":       "Behind,Empty",
		"title matches \"(?i)^caught\\\\s\"": "Caught Up",
		// Two alphabets, written as numbers.
		"title matches \"(?i)^[\\\\x{63}-\\\\x{63}\\\\x{430}-\\\\x{44F}]\"": "Caught Up",
		"title < \"C\"":              "Behind",
		"read_within(2)":             "Caught Up",
		"read_within(1)":             "",
		"read_within(30)":            "Caught Up,Behind",
		"!read_within(30)":           "Untouched,Empty",
		"updated_within(30)":         "Caught Up",
		"updated_within(31)":         "Caught Up,Behind",
		"released_within(59)":        "Caught Up",
		"added_within(30)":           "Behind,Untouched",
		"true":                       everything,
		"title == 'it\\'s \"\\\\\"'": "",
		"title matches '^\\\\w+$'":   "Behind,Untouched,Empty",
		"title == \"a // b /* c\"":   "",
		"\n unread\t>\n0 ":           "Behind,Untouched",
	} {
		e, err := Compile(source)
		if err != nil {
			t.Errorf("%s: %v", source, err)
			continue
		}
		got, err := e.Filter(context.Background(), shelf, now)
		if err != nil || titles(got) != want {
			t.Errorf("%s: %q, %v; want %q", source, titles(got), err, want)
		}
	}
}

// TestErrors: every message says what is wrong and where.
func TestErrors(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		source   string
		position int
		says     string
	}{
		{"", 0, "write a condition"},
		{" \n\t", 0, "write a condition"},
		// Names.
		{"unred > 0", 1, "did you mean unread?"},
		{"started && Unread > 0", 12, "did you mean unread?"},
		{"new > 0", 1, "did you mean new_chapters?"},
		{"rating == \"safe\"", 1, "did you mean content_rating?"},
		{"readwithin(3)", 1, "did you mean read_within?"},
		{"favourite", 1, "the names are added_within, "},
		{"é > 0", 1, "unknown name"},
		// Kinds.
		{"unread", 0, "gives a number, not true or false"},
		{"lower(title)", 0, "gives a text"},
		{"unread == \"3\"", 8, "can't compare a number with a text"},
		{"started > 1", 9, "can't compare true or false with a number"},
		{"started > started", 9, "needs numbers or texts"},
		{"unread && started", 1, "&& needs true or false here, and this gives a number"},
		{"!unread", 2, "! needs true or false"},
		{"title + title == \"a\"", 1, "+ needs a number"},
		{"-title == 1", 2, "- needs a number"},
		{"unread contains \"1\"", 1, "contains needs a text"},
		{"title contains 1", 16, "contains needs a text"},
		{"unread in [\"1\"]", 12, "in needs a number"},
		{"status in [\"a\", 1]", 17, "in needs a text"},
		{"status in [type]", 12, "fixed values"},
		{"status in title", 8, "in a list"},
		{"started in [true]", 9, "in a list"},
		{"[1] == [1]", 1, "a list only goes after in"},
		// Slips.
		{"unread = 0", 8, "use == to compare"},
		{"started & unread > 0", 9, "use &&"},
		{"started | lower()", 9, "use ||"},
		{"(unread > 0", 11, "a bracket isn't closed"},
		{"unread >", 8, "ends too early"},
		{"unread > 0)", 11, "\")\" doesn't fit here"},
		{"started unread", 9, "\"unread\" doesn't fit here"},
		{"title == \"a", 11, "isn't closed"},
		{"unread > 99999999999999999999", 0, "number can't be used"},
		{"unread @ 0", 8, "unrecognized character"},
		// Other ways to write something: there is one.
		{"unread > 0 // still to read", 12, "comments"},
		{"/* now */ unread > 0", 1, "comments"},
		{"unread /* now */ > 0", 8, "comments"},
		{"unread > 0 /* now", 0, "comments"},
		{"unread > 0x10", 10, "plain digits"},
		{"unread > 0b1", 10, "plain digits"},
		{"unread > 0o7", 10, "plain digits"},
		{"unread > 007", 10, "plain digits"},
		{"unread > 1_000", 10, "plain digits"},
		{"unread > 1e3", 10, "plain digits"},
		{"unread > .5", 10, "plain digits"},
		{"unread > 5.", 10, "plain digits"},
		{"unread > 5x", 0, "number can't be used"},
		{"type == `manga`", 9, "double or single quotes"},
		{"title matches \"\\d\"", 0, "a pattern needs two"},
		{"title == \"a\\n\"", 12, "only goes before another"},
		{"title == \"\\x41\"", 11, "only goes before another"},
		{"title == \"\\u{41}\"", 11, "only goes before another"},
		{"title == \"\\'\"", 0, "only goes before another"},
		{"1 < unread < 9", 12, "only two things"},
		{"1 < unread <= 9 && started", 12, "only two things"},
		{"unread == 0 == started", 13, "only two things"},
		{"title contains \"a\" == started", 20, "only two things"},
		{"(started && 1 < unread < 9)", 24, "only two things"},
		{"status in [\"a\",]", 16, "missing after the comma"},
		{"read_within(1,)", 15, "missing after the comma"},
		{"+unread > 1", 1, "between two numbers"},
		// Functions.
		{"read_within", 1, "as in read_within(30)"},
		{"read_within()", 1, "takes one value"},
		{"read_within(1, 2)", 1, "takes one value"},
		{"read_within(0)", 13, "from 1 to 3650"},
		{"read_within(3651)", 13, "from 1 to 3650"},
		{"read_within(-1)", 13, "from 1 to 3650"},
		{"read_within(unread)", 13, "a fixed number of days"},
		{"read_within(1.5)", 13, "a fixed number of days"},
		{"lower(unread) == \"a\"", 7, "lower needs a text"},
		{"unread(1)", 1, "without brackets"},
		// What the language leaves out: it could fail or grow while running.
		{"unread in 1..9", 12, "isn't available"},
		{"len(1..100000000) > 0", 6, "isn't available"},
		{"unread % 2 == 0", 8, "isn't available"},
		{"unread / 0 > 1", 8, "division isn't available"},
		{"2 ** 9 > unread", 3, "isn't available"},
		{"2 ^ 9 > unread", 3, "isn't available"},
		{"let a = 1; unread > a", 1, "isn't available"},
		{"if started { true } else { false }", 1, "isn't available"},
		{"started ? true : false", 9, "combine them"},
		{"started; started", 8, "isn't available"},
		{"title.x == 1", 6, "isn't available"},
		{"title?.x == 1", 6, "isn't available"},
		{"title[0] == \"a\"", 0, "isn't available"},
		{"title[0:1] == \"a\"", 8, "isn't available"},
		{"{\"a\": 1} == 1", 1, "isn't available"},
		{"b\"a\" == title", 1, "isn't available"},
		{"nil == title", 1, "isn't available"},
		{"title ?? \"a\" == \"a\"", 7, "isn't available"},
		{"$env == 1", 1, "unknown name"},
		{"$env[\"title\"] == 1", 0, "isn't available"},
		{"len(title) > 1", 1, "unknown name"},
		{"::len(title) > 1", 1, "isn't available"},
		{"all([1], # > 0)", 10, "isn't available"},
		{"any([1], true)", 1, "unknown name"},
		{"now() == 1", 1, "unknown name"},
		{"title.String() == \"a\"", 6, "isn't available"},
		{"started(\"a\")(1)", 0, ""},
		// Patterns.
		{"title matches type", 15, "a fixed pattern"},
		{"title matches lower(\"a\")", 15, "a fixed pattern"},
		{"title matches \"(\"", 15, "missing closing )"},
		{"title matches \"(a{100}){100}\"", 15, "pattern"},
		{"title matches \"a{900}\" || title matches \"b{900}\"", 41, "too large"},
		{"title matches \"(?i)[" + strings.Repeat("B-\U0001E921", 2) + "]\"", 15, "too wide"},
		{"title matches \"(?m-s:(?si)[\\\\x{100}-\\\\x{1e921}\\\\x{100}-\\\\x{1e921}])\"", 15, "too wide"},
		{"title matches \"(?i)[\\\\x{42}-\\\\x{1E921}\\\\x{42}-\\\\x{1E921}]\"", 15, "too wide"},
		{"title matches \"(?i)[B-\\\\x{1e921}\\\\x{42}-\U0001E921]\"", 15, "too wide"},
		{"title matches \"(?i)[\\\\x{1e943}}-\U0001E921\\\\x{1e943}}-\U0001E921]\"", 15, "too wide"},
		{"title matches \"(?i)[B-\U0001E921]\" && title matches \"(?i)[B-\U0001E921]\"", 44, "too wide"},
	} {
		_, err := Compile(c.source)
		var bad *Error
		if !errors.As(err, &bad) {
			t.Errorf("%q: %v", c.source, err)
			continue
		}
		if !strings.Contains(bad.Message, c.says) || (c.position != 0 && bad.Position != c.position) || strings.Contains(bad.Message, "\n") {
			t.Errorf("%q: %q at %d; want %q at %d", c.source, bad.Message, bad.Position, c.says, c.position)
		}
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	pad := func(s string, n int) string { return s + strings.Repeat(" ", n-len([]rune(s))) }
	for _, c := range []struct{ name, source, says string }{
		{"longest", pad("title != \"é\"", MaxLength), ""},
		{"too long", pad("title != \"é\"", MaxLength+1), "at most 500 characters"},
		{"many parts", strings.Repeat("!", 190) + "started", ""},
		{"too many parts", strings.Repeat("!", 210) + "started", "at most 200 names"},
		{"deep", strings.Repeat("(", 240) + "started" + strings.Repeat(")", 240), ""},
		{"deep and open", strings.Repeat("(", 490) + "started", "isn't closed"},
		{"a long number", "unread > " + strings.Repeat("9", 400), "number can't be used"},
	} {
		_, err := Compile(c.source)
		if (err == nil) != (c.says == "") || (err != nil && !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// TestTime: an evaluation that takes too long ends with an error, not with
// some of the works. It changes MaxTime, so it isn't parallel.
func TestTime(t *testing.T) {
	was := MaxTime
	MaxTime = 0
	defer func() { MaxTime = was }()
	e, err := Compile("true")
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Filter(context.Background(), shelf, now)
	var bad *Error
	if !errors.As(err, &bad) || got != nil || !strings.Contains(bad.Message, "too long") {
		t.Errorf("%v %v", got, err)
	}
}

func TestUses(t *testing.T) {
	t.Parallel()
	e, err := Compile("lower(title) contains \"a\" && !(unread == 0 || read_within(3)) && type in [\"started\"]")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if want := slices.Contains([]string{"lower", "title", "unread", "read_within", "type"}, n); e.Uses(n) != want || e.Uses("", n) != want {
			t.Errorf("%s: %t", n, !want)
		}
	}
}

// TestPanics: whatever goes wrong inside ends the evaluation, not the server.
func TestPanics(t *testing.T) {
	t.Parallel()
	var bad *Error
	if _, err := (&Expression{}).Filter(context.Background(), shelf, now); !errors.As(err, &bad) {
		t.Errorf("without a program: %v", err)
	}
}

// TestNames keeps what expr-lang sees and what is checked here the same, and
// free of methods.
func TestNames(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[env]()
	if n := reflect.TypeFor[*env]().NumMethod(); n != 0 {
		t.Errorf("%d methods", n)
	}
	var seen []string
	for i := range typ.NumField() {
		f := typ.Field(i)
		name := f.Tag.Get("expr")
		seen = append(seen, name)
		want := map[reflect.Kind]kind{reflect.Bool: truth, reflect.Int: number, reflect.String: text}
		if k, ok := fields[name]; ok && want[f.Type.Kind()] != k {
			t.Errorf("%s is %s", name, k)
		}
		if fn, ok := functions[name]; ok && (f.Type.Kind() != reflect.Func || want[f.Type.In(0).Kind()] != fn.takes || want[f.Type.Out(0).Kind()] != fn.gives) {
			t.Errorf("%s is %s", name, f.Type)
		}
	}
	slices.Sort(seen)
	if !slices.Equal(seen, names) {
		t.Errorf("%v\n%v", seen, names)
	}
	for name, f := range functions {
		if f.gives == truth {
			if _, err := Compile(f.example); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

// FuzzCompile: what is let through never fails while it runs.
func FuzzCompile(f *testing.F) {
	for _, s := range []string{"!(unread == 0 && started)", "title matches \"a+\" or lower(type) in ['x', \"y\"]", "1 < unread * -2 <= 1e9", "read_within(3) == started", "unread in [1, 2.5]", "let a = 1; a"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		begin := time.Now()
		defer func() {
			if d := time.Since(begin); d > 5*time.Second {
				t.Fatalf("%q took %v", s, d)
			}
		}()
		e, err := Compile(s)
		if err != nil {
			var bad *Error
			if !errors.As(err, &bad) || bad.Message == "" || bad.Position < 0 || bad.Position > utf8.RuneCountInString(s) {
				t.Fatalf("%q: %#v", s, err)
			}
			return
		}
		if _, err := e.Filter(context.Background(), shelf, now); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	})
}

func BenchmarkFilter(b *testing.B) {
	works := make([]Work, 10_000)
	for i := range works {
		works[i] = shelf[i%len(shelf)]
		works[i].Title = fmt.Sprintf("%s %d of a longer title", works[i].Title, i)
	}
	for _, s := range []string{"!(unread == 0 && started)", "status in [\"releasing\", \"hiatus\"] && (read_within(30) || lower(title) contains \"longer\")", "title matches \"(a|o|e){300}x\""} {
		e, err := Compile(s)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(s, func(b *testing.B) {
			for b.Loop() {
				if _, err := e.Filter(context.Background(), works, now); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
