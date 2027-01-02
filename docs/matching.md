# Works and source matching

Panelarr keeps **one work per actual work**, not one per site. A work is created from an entry of the metadata catalogue the first time anyone adds it; everyone who adds the same entry shares that work. A series the catalogue doesn't have can be [a work without an entry](#works-without-a-metadata-entry). Each user's library is the list of works they follow.

## How a work finds its series on the sources

Sites name the same series differently (an English title, a romanized one, a translation), and many only know one title. So when a work is added, the server searches every source that can search, one task per source (so each source's rate limits apply):

1. It searches with the work's main title, then with its other titles: first those in the source's language, then romanized ones, then English, then the rest (at most 5 searches per source).
2. It stops at the first search that turns up results whose title is close enough (similarity at least 0.6) to any of the work's titles.
3. For the best few results it fetches the full details: the authors and artists, and how many chapters there are.
4. A result is attached automatically when its title matches one of the work's titles exactly (after normalizing case, width, accents and punctuation) **and** it shares an author or artist with the work, and it is the only such result. Placeholder names that sites write for an unknown person ("Unknown", "N/A", "Updating", "Various", "Anonymous" and the like) are nobody: they never count as a shared person, and a result credited only to placeholders has unknown people rather than different ones. Everything else is kept as a **candidate** with its evidence (the title that matched, the search, the similarity, whether the people match, the chapter count).

Each source then shows one of: matched, candidates, no match, or failed (with the reason). A failure that may pass, such as the site being down or refusing the request, is retried; a definite one, such as the source not supporting a search, isn't (run the match again once it's fixed). When a source keeps failing, its searches [wait until it answers](configuration.md#when-a-source-keeps-failing) instead: a work it wasn't asked about yet stays pending there.

## Fixing matches

Users with the `may_manage_matches` grant (and admins) can:

- attach a candidate, or another series by source and key, or by pasting its URL (see below);
- detach a series: it is remembered as rejected and never attached automatically again;
- set a series' priority (used when the same chapter is on several sources);
- run matching again (optionally including sources that already have a series; attached series stay). A source that is being searched for the work then is searched once more when that search ends.

Attaching another series on a source replaces the one attached there (it becomes a candidate). The work's chapters are rebuilt: chapters only the old series had go, except those someone's progress or bookmark, a downloaded file, a pin or a pending download points at (see [Chapters](#chapters)).

### Attaching by URL

A pasted URL is offered to every enabled plugin that has a source the user may use: first the plugins with a source that resolves URLs natively (the `resolve_url` capability), then the others, which may still find the series another way, for example by searching the site for the URL. A plugin that doesn't implement URL resolution, fails (logged as a warning) or doesn't know the URL is skipped, and each plugin gets at most 15 seconds to answer, so one that hangs doesn't hold up the rest; when none knows it the answer is `url_unknown`. A plugin may say it only guessed the series (**best effort**, e.g. the only result of a search): a certain answer from another plugin wins over a guess. A guess is attached with `evidence.best_effort` set, its `title_score` (and the series' score) comparing the series' titles with all of the work's titles (its main title when the catalogue doesn't answer), `entry_title` saying which of the work's titles was closest, the URL as the evidence's query, and is logged; clients should ask the user to check it. A certain answer is attached with a title score of 1, like any series picked by hand.

### Matching again where it failed

A source that is down for a while (or its site shows a challenge, or the browser service is missing) can leave works "failed" at that source, and nothing asks it again about those by itself, unless it [kept failing](configuration.md#when-a-source-keeps-failing). Admins run the job **Match again where a source failed** (`works.rematch-failed`, never scheduled) once the source works again. Its description says how many works failed per source; the parameter `source` (a source's ID) limits it to one.

- It asks only where the work's status at the source is **failed**: not where it is matched, has candidates or has no match, not where a series is attached, and not at sources that are turned off, gone or can't search. Works without a metadata entry are included (searched with what their source said), since an admin runs it by hand.
- It queues one task per work and source, at the priority of an import: behind everything people do and behind downloads, within each source's limits. A work that already has a task waiting gets no second one, however often the job is started.
- A run **takes over** the searches that earlier runs left queued or running at its sources, after a server stop or because a source kept failing: it counts them with its own, reports how they end and cancels them with its own (though at a source that is resting the run ends after one more try, which leaves hardly time to cancel). Starting it for one source leaves the other sources' searches to a later run.
- One run goes at a time. To ask another source while a run waits for its searches, cancel it (which drops its searches that haven't started) and start one without `source`, or for that source.
- Where a source [keeps failing](configuration.md#when-a-source-keeps-failing), the run ends and its notes say so. The works not asked yet stay "failed" but keep their searches, which go on by themselves when the source answers again. Starting the job again tries such a source once more at once.
- A work matched by hand while it waits is left as it is.
- The run stays until its searches have ended and then says per source how many were asked again and how they ended. **Cancelling** it drops the searches that haven't started, except those of works somebody asked to match again meanwhile. **Stopping the server** doesn't drop any: the queued searches continue after the restart (the run is recorded as cancelled, or as failed, "interrupted", if the server didn't stop cleanly; running the job again takes them over, and asks for what has no task).

## Searching the sources

People who may add series (`may_add`, and admins) look for something to add by searching one source at a time: `GET /search/sources`, `POST /search/sources/{source_id}` and `GET /search/sources/{source_id}/series?key=`.

- **Which sources.** Those that are on, can search, and that the user's source grants and rating ceiling allow. What a source returns carries no rating, so where the instance hides unrated works only sources rated safe are searched, by admins too.
- **Marks.** A result that is already a work carries its ID and whether it is in the user's library. A work the user may not see leaves no mark.
- **Limits.** Every request to the source takes part in its limits (see below), together with matching, update checks and reading. A person waits at most 10 seconds for a turn, then gets `429 source_busy` with `Retry-After`. Who goes next is in [Who goes first](#who-goes-first-at-a-source). Each user has one request at a source at a time, so one person can't take all of it. A source has a minute to answer. A series read is two requests (the series, then its chapters), each with its own minute, so a source that hangs can hold its slot a little over two minutes, the waits included.
- **Everything else that asks a source** takes the same turns. Adding a series from a source (`POST /library/from-source`, or `POST /library` with `source`), attaching one by source and key, searching a work's source by hand, choosing an entry on an applied import, and the admins' browsing (popular, latest, search, filters, series, chapters) are a person waiting: `429 source_busy` after 10 seconds, `502 source_failed` when the source doesn't answer, and nothing is half added. An import's preview and apply read series as background work: they wait for their turn, after people, as long as it takes, so a busy source makes an import slower and never fails one of its series, and the source has 5 minutes to answer (more than a plugin may take for a call).
- **What doesn't.** Attaching by URL asks the plugins which source the URL belongs to, so there is no source to take a turn at. The reader's list of a chapter's pages keeps the source's rate but takes no slot, so reading never waits behind searches. Page images, read or downloaded, have the source's image limits (those its plugin or network profile declares). So do covers that the server fetches through a source, whoever asks for them.
- **What a source says** is cut like what is kept of an unmatched work; at most 200 results of a page and 10,000 chapters of a series are passed on. A result without a key or with one over 2,000 characters is left out, as is a second result with the same key; a chapter number or upload date that can't be written is left out of its chapter.

### Who goes first at a source

Everything that waits at a source stands in one line, for a slot as for the source's rate, and the same goes for its image limits. There are two classes:

| | A person is waiting | Background work |
|---|---|---|
| The source's slots and rate | searches, browsing, adding, attaching, choosing on an applied import, a chapter's list of pages | imports, matching, update checks, downloads |
| Its image slots and rate | the page images people read | covers, downloaded pages |

- **People go first**, each class in the order they came. A call that is going on is never cut short, so with one slot a person waits for that one to end.
- **Background work isn't shut out:** while it waits, it gets a turn after every four people, however many more come.
- **Tasks and imports take turns** among the background work. A task holds no slot while it waits; one is kept for it when its turn comes (see [Background work](configuration.md#background-work)).
- **Covers wait for the rate first and take a slot only then**, one cover at a time, so a cover that waits doesn't keep a slot from a page.
- **Who gives up leaves the line** without using a turn: a person after 10 seconds, a cover after 30, and a cover nobody's browser waits for any more at once. A wait for the rate that can't end in time isn't begun, also not behind other covers whose turns at the rate already fill a cover's 30 seconds. A cover without a turn answers `429 source_busy` (a work's own cover `502 image_unavailable`), and the next request for it tries again.

A download holds its slot at the source only while it reads the chapter's list of pages, so people and imports don't wait for the rest of the chapter. The source's next task does: where a source has one slot, its chapter checks and matching wait until the download ends. Downloaded pages keep the image rate but take no image slot, so they are fetched beside the source's other calls.

## Adding from a source

A series found while browsing a source (an admin view) can be added directly. The server searches the catalogue with the series' titles; when the entry is clear (an exact title and a shared author, and only one such entry) the work is added with the series attached. Otherwise the likely entries are offered to pick from.

## Works without a metadata entry

A person who wants a series the catalogue doesn't know, or not clearly, adds it from its source with `without_entry` (`POST /library/from-source`). Only that makes such a work: imports, matching and jobs never do. It also works with no metadata provider, and when the metadata service is down or not set up (it gets 15 seconds to answer).

What happens, in order:

1. A clear entry is used, as without `without_entry`.
2. A work that has this series attached is used: one in the user's library first, then one with an entry, then the oldest, and only one the user may see.
3. Otherwise a work without an entry is created with the series attached, and what the source says about it: title, other titles, authors, artists, description, genres, status and cover. A work made from this series earlier that lost it, because its source was removed and is back, gets it again instead, also when it has a series on another source by now; a series that was detached by hand from such a work is attached again, unless another source's series took its place. Very long titles, lists of people or genres and descriptions are cut. Steps 2 and 3 hold a lock on the source and the series' key, so people who add it at the same moment share one work.

The add is refused (`series_refused`) when the series clearly is an entry above the user's ceiling or the instance's limit (dropping the metadata would drop its rating), when only works the user may not see have it, and when the instance hides unrated works. The answer is the same each time and doesn't say which of these it was. (Where unrated works aren't hidden, a refusal still lets a user guess that it is one of the other two.)

An entry is "clearly" the series only with the same title **and a shared author**, so a series whose source names no authors is added as unrated, like any work without an entry. The catalogue is also not checked while the metadata service doesn't answer (or none is set up): the series is added then, and only what Panelarr itself already has can refuse it.

In the API such a work has `unmatched: true` and an empty `entry_id`; `GET /works/{work_id}` returns what the source said as `details`. `PUT /library/{work_id}` puts a work that exists into a library again, with or without an entry.

It is **a work like any other without a content rating**: everyone who may use one of its sources sees it, unless the instance hides unrated works, and then those who have it in their library keep it. The rating of the source adds no rule of its own; as for every work, reading from a source needs that source to be within the user's ceiling.

Where the server asks the catalogue about a work:

| Where | Without an entry |
|---|---|
| Daily refresh (`works.refresh`) | Skipped: the work stays as its source described it |
| Looking for merged entries ([joining.md](joining.md)) | Skipped: it has no entry that could be merged, and the pass leaves a pair a person made with it alone |
| Looking for its entry (`works.suggest`) | See [below](#looking-for-the-entry) |
| Finding the work of an entry, marking catalogue results as in the library | Never found by an entry |
| Matching on the other sources | Not by itself. When someone with `may_manage_matches` runs it, or an admin [matches again where it failed](#matching-again-where-it-failed), the source's titles and people are used |
| Scoring a pasted URL that was a guess | The source's titles |
| Cover | Fetched through the source's plugin, within its image limits, and cached; never from the address directly |
| ComicInfo of downloads | People, genres and description from the source; no entry in the notes |
| Imports | Found by its series, added for a user who doesn't have it, and its reading placed; without asking the catalogue about it |

### Matching it later

A user with `may_manage_matches` can match such a work to a catalogue entry (`/works/{work_id}/entry`). They first get a preview of what it would do, and send its `revision` back: when the work, its series, the entry or its rating, or the entry's own work changed since, nothing happens and they look again (`match_changed`).

| The entry | What happens |
|---|---|
| No work has it | The work **takes it in place**. Only the work's own title, cover, rating and the like change: chapters, copies, files, series, pins and everybody's reading and bookmarks stay as they are, with their IDs. The sources without a series are then searched with the entry's titles |
| Another work has it | The work is **joined into that one**, by the rules of [joining.md](joining.md). This can't be undone |
| Another work has it, and an admin keeps the two apart | Refused (`kept_apart`) until an admin takes that back |

Some matches are **held for an admin**, who gets the reason and may do it anyway:

- somebody who follows the work could no longer see it, because the entry's rating is above their ceiling;
- the join is held (see [joining.md](joining.md#when-a-pair-needs-a-closer-look));
- another work has the entry, and the person asking may not see that work.

Anybody else is only told that an admin has to decide, in the same words for all of these: neither that there is a work they may not see, nor that somebody has a limit. What waits is on the list of pairs when it is about two works, and under `/system/entry-matches` otherwise. Asking again for another entry replaces it; `DELETE /works/{work_id}/entry` withdraws or declines it, and the entry then counts as rejected.

**Taking a match back** (`DELETE /works/{work_id}/entry`) makes the work again what its source described. A series that a person attached meanwhile stays, and so does all reading. A series that matching attached because of the entry becomes a candidate, by the rules for detached series above. The entry is remembered as rejected.

Nothing chosen by hand is lost: a candidate with a chapter pinned to its copy, or with a priority set, stays when later searches replace the source's candidates.

It is refused (`match_kept`) once

- **somebody else added the work to their library** after the match (`added_since`): they may have chosen the entry, and would find another series in its place. Those who had it at the time of the match don't count, also when they remove it and add it again; nor does the person who matched it. It stays refused when whoever added it removes it again;
- **another work was joined into it** (`joined_since`): its reading and files can't be told apart any more.

An **admin** may take a match back all the same (`force=true`) when `added_since` is the only reason. Those who added the series keep it in their library, as its source described it: its title, cover and rating change for them too, and because a series that matching attached because of the entry becomes a candidate, somebody who can use only that source no longer sees the work.

After a join nobody can take the match back. An admin then has what there is for any work with a wrong match: detach the wrong series and attach the right ones, which repairs the chapters but keeps the entry; or add the right entry with the series attached, which makes a second work, and the reading stays on the first. The server can't change the entry of such a work. What a join combined is recorded for whoever runs the server (see [joining.md](joining.md#what-people-see)).

#### Looking for the entry

The job "Look for works' missing entries" (`works.suggest`, hourly, 25 works at a time) asks the catalogue about works without an entry that somebody follows, those it asked about longest ago first. It searches with what the source said when the work was added and **asks no source**. While nothing is matched, it waits 1, 2, 4, 8, 16 and then 30 days before it asks about the work again. When the catalogue fails three times in a row, the run ends; those works are tried again after an hour. Works with a match that waits are left out.

What it finds is **suggested**, best first. "Not this one" (`PUT /works/{work_id}/entry/rejected/{entry_id}`) is remembered, also when the entry is merged into another one later. A user doesn't get suggestions above their own limit.

An entry is **taken without asking** only when all of this holds:

- one of its titles is the source's main title, the same but for upper and lower case and spaces (a difference in punctuation or accents is only suggested, as it can be all that tells a series from its sequel), and that title is more than a number or one or two characters;
- both name an author or artist, and share one; placeholders such as "Unknown" are nobody;
- no other entry goes by any of the source's titles, not even as an alternative title, and the title isn't so common that there are more results than the server looks at (50);
- it isn't a novel, an art book or another kind that a comic source doesn't have;
- nobody rejected it for this work, no work has it, no follower would lose sight of the work, and it is within the instance's limit.

The server never joins works by itself this way, and [joining automatically](joining.md#deciding) leaves out a pair with a work that was matched this way. The work says that it was matched by the server and when (`entry_match`), and can be given back like any match.

Two people who match at the same moment, or somebody who adds the entry meanwhile, end with one work that has it; the other request is told to look again. A download that runs keeps its chapter, and names its folder by the title the work had when it started. A search of the sources that ran with the old names is done again with the new ones.

### Going back to an older version

After going back past `00030`, works that were matched later keep their entry, but that can't be taken back any more; suggestions, rejected entries and what waits for an admin are lost, and so is which works the server matched by itself: after upgrading again, [joining automatically](joining.md#deciding) no longer leaves them out. Also after upgrading again, the server may match a work by itself to an entry that somebody had taken back or rejected before.

An older server can't read a work without an entry: lists and pages with one fail. As long as there is none, it runs with the newer database as it is. Otherwise, before going back, stop the server and run `panelarr migrate down` **with the newer version** until `00029` is taken back (each run takes back one migration, the newest first). That gives these works a stand-in entry no catalogue knows, so the older version keeps them readable with their chapters, progress and files, like works whose entry is gone. They lose their cover, description, people and genres; after the next upgrade they are works without an entry again, with their cover, but the other details stay lost. Restoring the backup from before the upgrade works too, and loses what was read since.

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

[Updates of the library](updates.md) check the attached series of followed works for chapters within each source's limits: every few hours those of works people are reading, once a day all of them. A work's page can ask for a check now. A check someone asks for while the series is being checked isn't dropped: the series is checked once more when that one ends (once, however often it is asked), since the running check may have read the list already. A newly attached series is checked right away. Chapters found after a user last opened a work show as **new** for them until they mark it seen. The **updates feed** (`GET /api/v1/me/updates`) lists, newest first, the chapters that *appeared* in a user's library: found by a check of a series after its first listing, and after the user added the work. When it appeared is when the check found it, not the source's upload date. What a series lists the first time it's checked (a newly added work, or a newly attached source) isn't news, and neither is a chapter made again when the unified list is rebuilt: a variant is announced once, by the first rebuild after the check that found it. Each entry has the chapter's read and download state. `GET /api/v1/me/updates/status` gives the latest check of the user's series, how many checks are running or due and how many series failed their last check; `POST /api/v1/me/updates/refresh` starts an update of the user's library (bringing scheduled checks forward), and the status shows when they're done. Works the user may no longer see are left out of all three. The `works.refresh` job (daily) refreshes works' titles, covers and statuses from the catalogue; works without an entry stay as they are.
