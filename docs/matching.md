# Works and source matching

Panelarr keeps **one work per actual work**, not one per site. A work is created from an entry of the metadata catalogue the first time anyone adds it; everyone who adds the same entry shares that work. A series the catalogue doesn't have can be [a work without an entry](#works-without-a-metadata-entry). Each user's library is the list of works they follow.

## How a work finds its series on the sources

Sites name the same series differently (an English title, a romanized one, a translation), and many only know one title. So when a work is added, the server searches every source that can search, one task per source (so each source's rate limits apply):

1. It searches with the work's main title, then with its other titles: first those in the source's language, then romanized ones, then English, then the rest (at most 5 searches per source).
2. It stops at the first search that turns up results whose title is close enough (similarity at least 0.6) to any of the work's titles.
3. For the best few results it fetches the full details: the authors and artists, and how many chapters there are.
4. A result is attached automatically when its title matches one of the work's titles exactly (after normalizing case, width, accents and punctuation) **and** it shares an author or artist with the work, and it is the only such result. Placeholder names that sites write for an unknown person ("Unknown", "N/A", "Updating", "Various", "Anonymous" and the like) are nobody: they never count as a shared person, and a result credited only to placeholders has unknown people rather than different ones. Everything else is kept as a **candidate** with its evidence (the title that matched, the search, the similarity, whether the people match, the chapter count).

Each source then shows one of: matched, candidates, no match, or failed (with the reason). A failure that may pass, such as the site being down or refusing the request, is retried; a definite one, such as the source not supporting a search, isn't (run the match again once it's fixed).

## Fixing matches

Users with the `may_manage_matches` grant (and admins) can:

- attach a candidate, or another series by source and key, or by pasting its URL (see below);
- detach a series: it is remembered as rejected and never attached automatically again;
- set a series' priority (used when the same chapter is on several sources);
- run matching again (optionally including sources that already have a series; attached series stay).

Attaching another series on a source replaces the one attached there (it becomes a candidate). The work's chapters are rebuilt: chapters only the old series had go, except those someone's progress or bookmark, a downloaded file, a pin or a pending download points at (see [Chapters](#chapters)).

### Attaching by URL

A pasted URL is offered to every enabled plugin that has a source the user may use: first the plugins with a source that resolves URLs natively (the `resolve_url` capability), then the others, which may still find the series another way, for example by searching the site for the URL. A plugin that doesn't implement URL resolution, fails (logged as a warning) or doesn't know the URL is skipped, and each plugin gets at most 15 seconds to answer, so one that hangs doesn't hold up the rest; when none knows it the answer is `url_unknown`. A plugin may say it only guessed the series (**best effort**, e.g. the only result of a search): a certain answer from another plugin wins over a guess. A guess is attached with `evidence.best_effort` set, its `title_score` (and the series' score) comparing the series' titles with all of the work's titles (its main title when the catalogue doesn't answer), `entry_title` saying which of the work's titles was closest, the URL as the evidence's query, and is logged; clients should ask the user to check it. A certain answer is attached with a title score of 1, like any series picked by hand.

## Searching the sources

People who may add series (`may_add`, and admins) look for something to add by searching one source at a time: `GET /search/sources`, `POST /search/sources/{source_id}` and `GET /search/sources/{source_id}/series?key=`.

- **Which sources.** Those that are on, can search, and that the user's source grants and rating ceiling allow. What a source returns carries no rating, so where the instance hides unrated works only sources rated safe are searched, by admins too.
- **Marks.** A result that is already a work carries its ID and whether it is in the user's library. A work the user may not see leaves no mark.
- **Limits.** Every request to the source takes part in its rate and concurrency limits, together with matching, update checks and reading. A person waits at most 10 seconds for a turn, then gets `429 source_busy` with `Retry-After`. Queued work of a source (update checks, matching, downloads) that is due while searches take its slots gets the next free one, before the people waiting; once queued work has all the slots, the next one goes to who waits longest. So they take turns and neither shuts the other out (see [Background work](configuration.md#background-work)). Each user has one search or series read at a source at a time, so one person can't take all of it. A source has a minute to answer.
- **What a source says** is cut like what is kept of an unmatched work; at most 200 results of a page and 10,000 chapters of a series are passed on. A result without a key or with one over 2,000 characters is left out, as is a second result with the same key; a chapter number or upload date that can't be written is left out of its chapter.

## Adding from a source

A series found while browsing a source (an admin view) can be added directly. The server searches the catalogue with the series' titles; when the entry is clear (an exact title and a shared author, and only one such entry) the work is added with the series attached. Otherwise the likely entries are offered to pick from.

## Works without a metadata entry

A person who wants a series the catalogue doesn't know, or not clearly, adds it from its source with `without_entry` (`POST /library/from-source`). Only that makes such a work: imports, matching and jobs never do. It also works with no metadata provider, and when the metadata service is down or not set up (it gets 15 seconds to answer).

What happens, in order:

1. A clear entry is used, as without `without_entry`.
2. A work that has this series attached is used: one in the user's library first, then one with an entry, then the oldest, and only one the user may see.
3. Otherwise a work without an entry is created with the series attached, and what the source says about it: title, other titles, authors, artists, description, genres, status and cover. A work made from this series earlier that lost it, because its source was removed and is back, gets it again instead; a series that was detached by hand from such a work is attached again. Very long titles, lists of people or genres and descriptions are cut. Steps 2 and 3 hold a lock on the source and the series' key, so people who add it at the same moment share one work.

The add is refused (`series_refused`) when the series clearly is an entry above the user's ceiling or the instance's limit (dropping the metadata would drop its rating), when only works the user may not see have it, and when the instance hides unrated works. The answer is the same each time and doesn't say which of these it was. (Where unrated works aren't hidden, a refusal still lets a user guess that it is one of the other two.)

An entry is "clearly" the series only with the same title **and a shared author**, so a series whose source names no authors is added as unrated, like any work without an entry. The catalogue is also not checked while the metadata service doesn't answer (or none is set up): the series is added then, and only what Panelarr itself already has can refuse it.

In the API such a work has `unmatched: true` and an empty `entry_id`; `GET /works/{work_id}` returns what the source said as `details`. `PUT /library/{work_id}` puts a work that exists into a library again, with or without an entry.

It is **a work like any other without a content rating**: everyone who may use one of its sources sees it, unless the instance hides unrated works, and then those who have it in their library keep it. The rating of the source adds no rule of its own; as for every work, reading from a source needs that source to be within the user's ceiling.

Where the server asks the catalogue about a work:

| Where | Without an entry |
|---|---|
| Daily refresh (`works.refresh`) | Skipped: the work stays as its source described it |
| Looking for merged entries ([joining.md](joining.md)) | Skipped: it has no entry that could be merged, and it is never in a pair |
| Finding the work of an entry, marking catalogue results as in the library | Never found by an entry |
| Matching on the other sources | Not by itself. When someone with `may_manage_matches` runs it, the source's titles and people are used |
| Scoring a pasted URL that was a guess | The source's titles |
| Cover | Fetched through the source's plugin and cached; never from the address directly |
| ComicInfo of downloads | People, genres and description from the source; no entry in the notes |
| Imports | Found by its series, added for a user who doesn't have it, and its reading placed; without asking the catalogue about it |

### Going back to an older version

An older server can't read a work without an entry: lists and pages with one fail. As long as there is none, it runs with the newer database as it is. Otherwise, before going back, stop the server and run `panelarr migrate down` once **with the newer version** (it takes back one migration, `00029`; run it again for any newer one). It gives these works a stand-in entry no catalogue knows, so the older version keeps them readable with their chapters, progress and files, like works whose entry is gone. They lose their cover, description, people and genres; after the next upgrade they are works without an entry again, with their cover, but the other details stay lost. Restoring the backup from before the upgrade works too, and loses what was read since.

## Who sees what

A work is shown to a user when its content rating is within their ceiling (one without a rating always is, unless the instance hides those) and it either has no series attached yet or has one on a source they may use. Removing a work from a library never deletes files.

## Tuning

The instance setting `matching` (JSON) overrides the defaults: `max_queries` (5), `candidate_score` (0.6), `max_candidates` (5), `details` (3).

## Chapters

Every attached series' chapters are kept exactly as its source lists them (the per-source view on a work's page). Across sources, chapters with the same number become **one chapter**. Numbers come from the source, or from the name when the source gives none: "Chapter 12.5", "Ch. 3", "Ep. 7", "#7", "第12话", a bare "12", ranges such as "10-11" (by their first number). The volume comes from the source, or from the name ("Vol. 2", "Volume 2", "v2", "第2卷"), and a chapter takes the one most of its copies give. Names starting with "Extra", "Special", "Side Story", "Bonus", "Notice", "Hiatus" and the like are extras: they stand apart from the numbered run even when the source numbers them. Chapters without a number (extras included) stay per source and are listed after the numbered ones. Each chapter also gets a **display title**, its own name without the number, volume, release tags at either end (official, fan translation, scanlation, TL, MTL, raw, HQ, LQ, …), bracketed tags and a trailing group name in parentheses ("Vol. 1 Volume 1 Chapter 1: Double Dungeon" → "Double Dungeon"; "Ch. 200 OFFICIAL TRANSLATION" → none, shown as "Chapter 200"); downloads use it as the ComicInfo title. After an update that reads chapter names better, the `chapters.reunify` job (run by hand) rebuilds every work's chapters from what's stored, without asking any source. So a chapter missing on one source is filled from another.

A chapter a later check finds is **news** (the updates feed, and the library's "Recently updated" order) only when the work didn't have it. Numbered chapters are told apart by number. Chapters without one are compared by name, ignoring case, punctuation and bracketed tags (tags with a digit, such as "[Part 2]", count), and by volume and source-given number when both copies give one:

- A source that moves such a chapter to a new key keeps the same chapter, with reading progress and downloads, when the old key was listed within the last 7 days and it is clear which chapter the new key is. After that, a chapter of the same name is a new one.
- Which is which. A new copy with the same upload date as a chapter that the same series listed within the last 7 days takes that chapter, even if the source has dropped it since.
- Otherwise copies are paired only when as many chapters of the name went as came in one check, counting only chapters listed until then. Where several are alike, they pair in list order. So a special that moves keeps its progress, and so do several that move together. The exception: when their volumes are given for only some of them and no dates tell them apart, all of them come up as new.
- Otherwise the special comes up as new and unread, and the old chapter stays, unavailable, with its progress and downloads. This happens when one of the name is new or withdrawn in the same check in which others move, or when a source left one out of a listing and then moved it without a date that tells. A new chapter without progress is a smaller loss than progress and a downloaded file on the wrong one.
- It can still go wrong:
  - When one is withdrawn and a new one of the name appears in the same check, it looks like one special moving: the new one takes the withdrawn one's chapter, even when their dates differ, because sources sometimes change a date. The same happens when a special that was missing from an earlier listing comes back under a new key in that check.
  - A new one with the same upload date as one withdrawn up to 7 days before takes its chapter.
  - When one is withdrawn, a new one appears and others move in the same check, the moved ones can shift too.
  - Several that move together can swap when they are listed in another order and their dates don't tell them apart.
- Another source's copy of one is listed as its own chapter but isn't news while the first source lists a chapter of that name, or did within the last 7 days. A source listing more chapters of a name than any other has found a new one.

Each chapter shows one chosen copy and why:

1. `pinned`: a user with `may_manage_matches` chose it (until it disappears from its source, or while its source is unusable and another copy isn't);
2. `healthier_source`, first for usability: a copy on a usable source beats one on a source that is turned off, no longer listed by its plugin (absent) or whose plugin is turned off;
3. `language`: the instance setting `chapters.languages` (a JSON list such as `["en", "de"]`) prefers copies in those languages, in order;
4. `healthier_source`: a copy on a working source beats one on a failing source (a failing source still serves a chapter only it has);
5. `priority`: the series' priority for the work;
6. `newest_upload`, then `first_listed`.

`only_source` means just one source has it. A chapter no attached series lists any more stays, shown as unavailable, and becomes available again (same chapter) when a source lists it again. The exception is a **ghost**: a chapter that no attached series has any copy of at all, listed or not, because only a replaced or detached series had it. A ghost is deleted when the work's chapters are rebuilt (after every check of a series, and when a series is attached, replaced or detached), unless something points at it: any user's reading progress or bookmark, a downloaded file, a pinned copy, or a waiting or running download. Those stay, unavailable. A series that is still attached keeps its copies of chapters it stopped listing (marked absent), so a source that lists nothing for a while (a broken site, an outage) deletes nothing. A deleted ghost comes back as a new chapter when a series that has it is attached again. The candidates are locked before they are deleted, so a reference written meanwhile (e.g. a download's file record) is seen and keeps the chapter.

### When a source goes away

A source can stop being usable: an admin turns it or its plugin off, or its plugin stops listing it (an extension uninstalled, its language turned off). Nothing of the work is deleted: its series stay attached, their chapters, read progress and downloaded files stay, and the work's page keeps the chapters. As soon as the server notices (the admin's switch, or the plugin's next sync), every work with a series on that source chooses its copies again, so reading and downloads move to other sources that have the chapters. Matching, update checks (skipped, not failed) and a work's source search leave the source alone meanwhile. When it is usable again, the copies are chosen again the same way and its copies come back.

### Update checks

The `updates.check` job (every 6 hours) checks every attached series of followed works for chapters, spread over half an hour and within each source's limits; a work's page can ask for a check now. A newly attached series is checked right away. Chapters found after a user last opened a work show as **new** for them until they mark it seen. The **updates feed** (`GET /api/v1/me/updates`) lists, newest first, the chapters that *appeared* in a user's library: found by a check of a series after its first listing, and after the user added the work. When it appeared is when the check found it, not the source's upload date. What a series lists the first time it's checked (a newly added work, or a newly attached source) isn't news, and neither is a chapter made again when the unified list is rebuilt: a variant is announced once, by the first rebuild after the check that found it. Each entry has the chapter's read and download state. `GET /api/v1/me/updates/status` gives the latest check of the user's series, how many checks are running or due and how many series failed their last check; `POST /api/v1/me/updates/refresh` queues a check of every series in the user's library (bringing scheduled ones forward), and the status shows when they're done. Works the user may no longer see are left out of all three. The `works.refresh` job (daily) refreshes works' titles, covers and statuses from the catalogue; works without an entry stay as they are.
