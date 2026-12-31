# Joining two works that became one

The metadata service merges catalogue entries that are the same title. When both had a work here, a user has the series
twice, with their reading split. The server can then join the two works, **once an admin says so**. The same happens when
somebody matches a [work without an entry](matching.md#matching-it-later) to an entry that another work has. Reading is personal and files can't be downloaded
again when a source is gone, so where a rule had to choose, it keeps more rather than less, and leaves both works alone
when joining could mix up two different series.

The work that already has the surviving entry **stays**; the other one is **joined into** it. If neither has it, the one
refreshed first takes the entry and stays. A work without an entry is always the one that is joined into the other. Three works are joined one after the other.

## What refers to a work

| Table | Refers by | When joined |
|---|---|---|
| `library_entries` | work | One entry per user, see below |
| `source_series` | work | Moved; the same series on both becomes one |
| `work_source_matches` | work | The staying work's, else the other's; "matched" where a series is attached |
| `work_source_details` | work | Goes with the joined work; the record below keeps it. The staying work's, if it was matched later, stays |
| `work_entry_matches`, `work_entry_suggestions`, `work_entry_requests` | work | Go with the joined work: they are about finding its entry. The staying work's match can't be taken back any more |
| `chapters` | work | The same number becomes one chapter, the rest move and keep their ID |
| `progress`, `bookmarks` | work, chapter | Combined per user and chapter, see below |
| `history_hidden` | work | Kept; the later moment when both have one |
| `join_known_chapters` | chapter | Marks of an earlier join: which chapters are no news to a user. Worked out again |
| `import_items` | work, entry | Pointed at the staying work, with all reading that waits |
| `update_run_items` | series | Nothing to do: the work of a line is its series'. The line of a series that becomes one with another goes with it |
| `source_chapters` | series, chapter | Moved; the same copy on both becomes one |
| `chapter_files` | chapter, copy | Moved; a second file of one chapter is kept as a spare |
| `reader_settings` | `work:<id>`, no foreign key | Moved; the one changed last when both have one |
| `tasks` | IDs in payload and dedupe key, no foreign key | Pointed at the staying work, chapter or series; one that is queued there already is cancelled |

"Continue" kept from an earlier join, and old IDs from one, follow as well.

Categories, tracking, requests and covers chosen by hand don't exist yet. Saved library views and the updates feed store no
work. A test lists the foreign keys of the database and fails when one is added that joining doesn't handle.

## Rules, for every user

| What | Rule |
|---|---|
| Library | In the library if either was. The earlier added date, "download new chapters" on if it was on either. Someone who followed neither gets no entry |
| Read marks | A chapter read on either side is read. Nothing read becomes unread |
| Date of a chapter | The later one. Undated reading loses against any date |
| Page | Of the newer reading once the chapter is read; if it is unfinished on both sides, the further page |
| "Continue" | Never moves back among numbered chapters; among chapters without a number it can still open an earlier one, as joining can change their order. When the newest reading is on the side that was further behind, "Continue" stays where the further side had it until the user reads something. The dates aren't changed for that; the chapter is remembered on its own |
| Bookmarks | All of them, with the earlier date |
| Hidden history | Hidden on either side stays hidden, so up to that moment the other side's reading leaves the History view as well (read marks stay) |
| Reading nobody follows | Moves like any other, so adding the entry again finds it |
| Imported reading that waits | Goes along: what lists mark ("read up to N"), what they marked already and a backup's deadline. It is looked at again after the join |
| New chapters | Nothing old is announced as new: a chapter the user's own work didn't have as a "new" one or as an update becomes neither, and none is downloaded or notified about. An update that was in their feed stays in it, and a "new" badge stays when the chapter was new on every side they had it. Somebody who followed both keeps the earlier "last looked", with what they saw since marked as seen. "Download new chapters" counts for chapters found after the join |

**Sources.** Attached series, their priority and their chapters move. The same series on both sides is one series: a choice by
hand or a priority on either side is kept, the staying work's when both have one. A series rejected by hand stays rejected.
A chapter's pinned copy stays; the staying work's when both pinned one.

**Files are never moved, renamed, overwritten or deleted.** The records point at the staying work, both folders stay on
disk, and new downloads go to the staying work's folder. If a chapter was downloaded on both sides, the staying work's
file is read and the other stays as a spare: it is still known, so nothing takes its name, moving a storage moves it too, and
it takes over when the first is deleted. The IDs written inside files keep resolving.

**What can be lost:** a chapter marked unread on one side is read when the other side has it read; the earlier of two dates
of one chapter; a bookmark's later date. Of a chapter both works had: the "new" badge in the chapter list when the user had
seen it on the other side, or the other work had found it before they last looked; and an update of it moves in the feed to
when it was first found, leaving the feed when that was before they added either. The record below keeps the old values.

## When a pair needs a closer look

These pairs aren't safe to join along with the others. Both works stay, usable as before, with the reason:

- **Two different series of the same source are attached.** The source says these are two series (seasons, a remake),
  so chapter 5 of one may not be chapter 5 of the other.
- **A person rejected the series that the other work has attached.**
- **A follower would no longer see the work**, because it is attached only to sources they may not use, or because the
  staying entry's content rating is above what they may see. (When the rating of a single work rises, it leaves the
  library of those who may not see it and their reading is kept. A join never causes that by itself.)
- **One of the two is kept apart from a third work, and the other isn't.** The catalogue says that all three are one and an
  admin said that two of them aren't, so which two belong together is for an admin to say.

An admin can join such a pair anyway (a series attached by hand then wins over an automatic one, then the staying work's; the
other stays as a candidate) or keep it apart.

## How it runs

- A request that meets a join waits for it and then applies to the staying work: page turns, bookmarks, marks, hiding from
  the history and reader settings sent at that moment are saved there.
- One pair at a time, each in **one transaction**: after an interruption it is either not joined or fully joined. What
  follows (rebuilding the chapters, placing waiting reading) is recorded as open and done again after a restart.
- A join is refused while a download, chapter check, matching, import or move of files of either work runs, and when
  somebody holds one of its rows for longer than a quarter of a second. It changes nothing then and is tried again later.
- Somebody reading one of the two works waits until its join ends; everyone else isn't held up. Measured with 5,000
  works of 100 chapters and two readers: 500 joins took 4 minutes, half a second each (1.2 at most). Reading the same works
  meanwhile took 0.03 seconds in the middle and 0.7 at most. `PANELARR_MANY_JOINS=1 go test -run TestManyJoins
  ./internal/joins` measures it again.

## Finding pairs

The server finds pairs and **only records them**. Nothing is joined until an admin asks for it, or turns joining
automatically on.

A work whose entry was merged into one that no other work has simply takes that entry. When another work has it, the two
are a pair. The metadata service has no list of its merges, so each work is asked about by its entry:

- at once, for the two entries of a duplicate that an admin confirms on this server;
- for every work, followed or not, in a pass that goes round all of them in a day (job "Find works that became one", a
  step every 10 minutes; running it by hand with a limit looks at more at once);
- along the way, when followed works are refreshed from the catalogue.

After an update of the server, merges from before it are listed as the first pass reaches them.

**A work without an entry** has none that could be merged, so the pass neither finds nor drops a pair with it. Such a pair is
recorded when a person matches the work to the other one's entry, and has `unmatched` on that side. When nothing speaks
against it and that person may see both works, it is joined right away; else it waits here for an admin. Joining
automatically leaves it out, as only a person said that the two are one. Keeping such a pair apart also says that the
entry isn't that work's: the server doesn't take it by itself, also not after the catalogue merged it into another one.

## Deciding

Admins see the pairs under `/api/v1/system/joins`: what each side has as numbers (followers, chapters, files, attached
sources), never who, and why a pair is left apart.

- **Join one**, or **join all safe ones**. Joining is a task with progress. Each pair is looked at again when its turn
  comes, inside its transaction.
- A pair is named with the **revision** the admin saw. When the works, their entries, their series or the reasons have
  changed since, it isn't joined: the list is read again. Chapters and files arriving don't count.
- "Join all" goes by the list it was asked from (`as_of`): a pair that was found or changed after that list was read is left
  out and stays listed. It includes the pairs that the setting below has queued.
- **Join a held pair anyway**, or **keep a pair apart**.
- **"Keep apart" is about the two works**, not about the entries they had then, and only an admin takes it back. It holds
  whatever entries are merged later, whichever of the two would stay, and whoever asks for the join; the join looks once more
  with both works locked. When one of the two is joined with a third work, the work that stays is kept apart from the
  other. The pair stays listed under `apart` all along. When its first work has no entry any more, because a match was taken
  back, allowing the join again just forgets the pair.
- **Join automatically** is a setting, **off by default**, also after an update. While on, safe pairs are joined one at
  a time, behind what people ask for. Held ones and ones that failed wait for an admin, and so does a pair with a work that
  the server [matched to its entry by itself](matching.md#looking-for-the-entry): a join can't be undone, and nobody has
  said yet what that work is. Turning it off stops what hasn't
  started.

**Joining can't be undone with a button. Back up the database before the first time**, and before turning the setting
on.

### Going back to an older version

Before anything was joined, a version from before joining works with the database as it is. **After the first join, going
back needs the backup from before it.** An older version doesn't know the old IDs, so old links stop working, and it
doesn't know spare files: where both works had downloaded a chapter, it may read, move or delete the wrong one. What
people read since the backup is lost with it, and files downloaded since stay on disk without being known.

### Load

A step of the pass makes one call to the metadata service per work it looks at, one after the other: a 144th of the
works. A call that isn't answered in 15 seconds counts as failed, and five in a row end the step. It takes no queue slot, so matching and imports go on as before. Measured with 5,000 works against a stand-in for
the metadata service (so without its own answer time or a network), on a machine busy with other work: a step (35
works) took under 0.2 seconds, a whole pass of 5,000 calls 9 to 14 seconds, listing 50 pairs 0.2 to 0.4 seconds (200
pairs: up to 1.3), and joining 500 pairs, their works with 100 chapters each, 55 seconds.
`PANELARR_MANY_WORKS=1 go test -run TestManyWorks ./internal/joins` measures it again.

A batch call would help the metadata service's side: "which of these entry IDs were merged, and into what", or a list
of merges since a point in time. With either, the pass would take one call instead of one per work.

## What people see

- One series in the library, with everything. Open pages get a `work.joined` event with both IDs.
- **The old address keeps working**: old work and chapter IDs answer with the staying work and chapter, in links, open reader
  tabs and progress sent by them, for good. An old series ID (used only on the page that fixes matches) doesn't.
- **It can't be undone** with a button, as the metadata service can't undo its merge either. `work_joins` records both works,
  their entries, and every row that was combined or replaced as it was before, so whoever runs the server can restore it by
  hand. It holds what people read, so no API returns it and nothing of it is logged. A user's rows are deleted with the user.
