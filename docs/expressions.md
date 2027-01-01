# Expressions

An expression is a condition on the works of a library, written as text:

```
!(unread == 0 && started)
```

That one is true for everything except the series you are caught up with. A [saved library view](api.md#saved-library-views) can have an expression beside its other filters, and admins can use one to choose the works of the [frequent update](updates.md#the-conditions).

The names and rules here are part of the public API: within v1 they are only added to, and what an expression means doesn't change.

## What you can ask about

Every value is the one `GET /library` shows for the person the expression is applied for: their own reading, their own library.

| Name | Gives | |
|---|---|---|
| `title` | text | |
| `type` | text | `"manga"`, `"manhwa"`, …, or `"unknown"` |
| `status` | text | `"releasing"`, `"completed"`, `"hiatus"`, `"cancelled"`, …, or `"unknown"` |
| `content_rating` | text | `"safe"`, `"suggestive"`, `"erotic"`, `"pornographic"` or `"unknown"` |
| `year` | number | `0` when it isn't known, so `year < 2000` is true for those works too; add `&& year > 0` to leave them out |
| `chapters` | number | Chapters that a source lists |
| `unread` | number | Those not finished. A chapter that no source lists any more isn't counted |
| `new_chapters` | number | Chapters that came since you last looked at the work |
| `bookmarks` | number | |
| `downloaded` | number | Chapters with a file on the server |
| `attached_sources` | number | |
| `started` | true or false | A chapter was opened or marked read |
| `auto_download` | true or false | New chapters are downloaded automatically |
| `read_within(days)` | true or false | You read it in the last so many days |
| `updated_within(days)` | true or false | A chapter appeared in the last so many days |
| `released_within(days)` | true or false | Its newest chapter was released in the last so many days |
| `added_within(days)` | true or false | It was added to the library in the last so many days |
| `lower(text)` | text | The text in lower case, to compare without regard to case |

`days` is a fixed whole number from 1 to 3650. A day is 24 hours, counted back from now, not a date in the calendar: `read_within(1)` at noon goes back to noon yesterday. When something never happened, or nobody knows when, it isn't within any number of days: `!read_within(30)` is also true for a work that was never read. A date in the future is within any number of days, as when a source dates a chapter ahead.

## Operators

| | |
|---|---|
| `&&` `and`, `\|\|` `or`, `!` `not` | Combine conditions. `&&` goes before `\|\|`; use brackets when in doubt |
| `==` `!=` `<` `<=` `>` `>=` | Compare two numbers or two texts. `started == false` works too. Write `1 < unread && unread < 9`, not `1 < unread < 9` |
| `in`, `not in` | One of a list of fixed values: `status in ["completed", "cancelled"]` |
| `contains`, `startsWith`, `endsWith` | Look for a text in another. Upper and lower case differ. `not` may go before these and `matches`, as in `title not contains "x"` |
| `matches` | A fixed regular expression ([RE2 syntax](https://github.com/google/re2/wiki/Syntax)): `title matches "^(The\|A) "` |
| `+` `-` `*` | Calculate with numbers |

Texts are written in double or single quotes, and numbers in plain digits, such as `12` or `0.5`. There are no comments.

In a text, a backslash only goes before another backslash or before the quote the text is written in: `"\\"` is one backslash, and `"say \"hi\""` has quotes in it. Patterns have many, so each is written twice: `title matches "\\d+$"` looks for digits at the end. In JSON, as in a request to the API, each of those is doubled once more.

## Examples

| | |
|---|---|
| `unread > 0 && started && !read_within(60)` | Started, not finished and forgotten for two months |
| `status == "completed" && unread > 0 && unread <= 20` | Finished series that are nearly read |
| `!started && added_within(30)` | Added lately and not begun |
| `unread > 0 && downloaded == 0` | Nothing on the server to read offline |
| `attached_sources == 0 \|\| (status == "releasing" && !released_within(180))` | May need another source |
| `lower(title) contains "tower" && type in ["manhwa", "manhua"]` | By title and type |

## When something is wrong

An expression is checked when it is saved, so that a saved one doesn't fail later. What can't be used answers `400 invalid_request`. The entry in `errors` has a message, and the `position` of the character it is about, counted from 1, unless it is about the whole expression:

| Expression | Position | Message |
|---|---|---|
| `unred > 0` | 1 | … did you mean unread? |
| `unread = 0` | 8 | … use == to compare |
| `unread == "3"` | 8 | == can't compare a number with a text |
| `(unread > 0` | 11 | a bracket isn't closed … |

## Limits

- 500 characters, and 200 names, values and operators.
- The patterns of `matches` have a size limit together: 1,000 steps, which is about one for each character or class. Repetitions such as `{100}` count as often as they repeat.
- Patterns that ignore case with `(?i)` may not have ranges over all of Unicode more than once. Ranges within alphabets are far from that limit.
- Trying the works of a library may take 2 seconds. An expression that takes longer, which only large patterns on a large library can, answers with an error.
- One request of a person is worked on at a time, and seven more wait for it. What goes beyond that, or waits for more than 15 seconds, answers `429`, code `busy`, with `Retry-After`.

There is no division and no remainder (they fail on zero), no ranges, variables, `if`, or functions beside those above. This keeps every expression short to run and safe to take from anyone: it can read the values above and nothing else.

## In the conditions of an update

The conditions of the frequent update can use every value above, reading numbers too. Only admins set them. In an update for everyone they are looked at for each person who has the work, with that person's own reading. The run's list shows the works that were picked, never whose reading picked them, so an admin who tries conditions can learn how far somebody has read a work, and roughly when, although no name is shown. With an expression, works a person may not see don't count for them. Without one, they still do in an update for everyone. Whoever runs the server can see the same in the database anyway.

## For clients

Nearly everyone stays below the limit of requests: some tabs, a phone and a computer may open a view at the same moment. While somebody types, wait for a pause before asking, and cancel the request before. The server stops working on a request that is cancelled. A page that counts the works of many views at once should ask for a few at a time, and after a `429` wait as long as `Retry-After` says.

`POST /api/v1/library/matches` with `{"expression": "…"}` returns the IDs of the caller's works for which it is true, by title. Use it to apply a view's expression and to try one while it is typed. Works the caller may not see, such as those above their content-rating ceiling, are taken out before the expression is looked at, so neither the answer nor an error says anything about them.

Don't evaluate expressions in the client: the server's answer is the one that counts for updates too.

## How it is built

The language is a small part of [expr-lang](https://expr-lang.org). Panelarr reads the expression with its parser, refuses everything that isn't listed here and checks the types itself, so the messages speak of works and not of Go. Only what passed is compiled and run, without the library's own functions, with limits on memory and time.

The values are counted once for the whole library, with a few queries that see the same state of the database, and only those the expression names. A library of 10,000 works with a million chapters takes about half a second, up to two when the expression asks for everything or the machine is busy.

One person's requests don't slow down the others':

- Every limit on a pattern is checked on what is written, before it is worked out. A short pattern can stand for a very large one.
- Two people's libraries are looked at at a time, from reading the values to trying the last work, and only one for each person. People who wait take turns, whoever sent more.
- Checking an expression, as when a view is saved, has places of its own, so it doesn't wait for a library.
- A scheduled update needs none of these places. It is one at most, and shares only the reading of the values with the people, where it takes turns with them. An update that a person starts counts as their request.
