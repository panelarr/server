# Joining two works that became one

The metadata service merges catalogue entries that are the same title. When both had a work here, a user has the series
twice, with their reading split. The server then joins the two works. Reading is personal and files can't be downloaded
again when a source is gone, so where a rule had to choose, it keeps more rather than less, and leaves both works alone
when joining could mix up two different series.

The work that already has the surviving entry **stays**; the other one is **joined into** it. If neither has it, the one
refreshed first takes the entry and stays. Three works are joined one after the other.

## What refers to a work

| Table | Refers by | When joined |
|---|---|---|
| `library_entries` | work | One entry per user, see below |
| `source_series` | work | Moved; the same series on both becomes one |
| `work_source_matches` | work | The staying work's, else the other's; "matched" where a series is attached |
| `chapters` | work | The same number becomes one chapter, the rest move and keep their ID |
| `progress`, `bookmarks` | work, chapter | Combined per user and chapter, see below |
| `history_hidden` | work | Kept; the later moment when both have one |
| `import_items` | work, entry | Pointed at the staying work, with all reading that waits |
| `source_chapters` | series, chapter | Moved; the same copy on both becomes one |
| `chapter_files` | chapter, copy | Moved; a second file of one chapter is kept as a spare |
| `reader_settings` | `work:<id>`, no foreign key | Moved; the one changed last when both have one |
| `tasks` | IDs in payload and dedupe key, no foreign key | Pointed at the staying work, chapter or series; one that is queued there already is cancelled |

Categories, tracking, requests and covers chosen by hand don't exist yet. Saved library views and the updates feed store no
work. A test lists the foreign keys of the database and fails when one is added that joining doesn't handle.

## Rules, for every user

| What | Rule |
|---|---|
| Library | In the library if either was. The earlier added date, the later "last looked", "download new chapters" on if it was on either. Someone who followed neither gets no entry |
| Read marks | A chapter read on either side is read. Nothing read becomes unread |
| Date of a chapter | The later one. Undated reading loses against any date |
| Page | Of the newer reading once the chapter is read; if it is unfinished on both sides, the further page |
| "Continue" | Never moves back. When the newest reading is on the side that was further behind, "Continue" stays where the further side had it until the user reads something. The dates aren't changed for that; the chapter is remembered on its own |
| Bookmarks | All of them, with the earlier date |
| Hidden history | Hidden on either side stays hidden, so up to that moment the other side's reading leaves the History view as well (read marks stay) |
| Reading nobody follows | Moves like any other, so adding the entry again finds it |
| Imported reading that waits | Goes along: what lists mark ("read up to N"), what they marked already and a backup's deadline. It is looked at again after the join |
| Chapter seen by an update check | The earlier date, so nothing leaves the updates feed |

**Sources.** Attached series, their priority and their chapters move. The same series on both sides is one series: a choice by
hand or a priority on either side is kept, the staying work's when both have one. A series rejected by hand stays rejected.
A chapter's pinned copy stays; the staying work's when both pinned one.

**Files are never moved, renamed, overwritten or deleted.** The records point at the staying work, both folders stay on
disk, and new downloads go to the staying work's folder. If a chapter was downloaded on both sides, the staying work's
file is read and the other stays as a spare: it is still known, so nothing takes its name, moving a storage moves it too, and
it takes over when the first is deleted. The IDs written inside files keep resolving.

**What can be lost:** a chapter marked unread on one side is read when the other side has it read; the earlier of two dates
of one chapter; the "new" badge of chapters found before the user last looked at either; a bookmark's later date. The record
below keeps the old values.

## When it isn't done by itself

Both works stay, usable as before, and the pair is listed for admins with the reason:

- **Two different series of the same source are attached.** The source says these are two series (seasons, a remake),
  so chapter 5 of one may not be chapter 5 of the other.
- **A person rejected the series that the other work has attached.**
- **A follower would no longer see the work**, because it is attached only to sources they may not use.

An admin can join such a pair anyway (a series attached by hand then wins over an automatic one, then the staying work's; the
other stays as a candidate) or keep it apart. These should be rare, as entries merged for being the same usually
match the same series, but it depends on the library: a dry run of the job counts them without changing anything.

## When

- After an admin confirms a duplicate here, and hourly by the job `works.join`, which asks the metadata service for the
  entry of **every** work, followed or not. Works already in conflict are found by its first run.
- One pair per task, one at a time, behind everything people ask for. One pair is **one transaction**: after an
  interruption it is either not joined or fully joined. What follows (rebuilding the chapters, placing waiting reading)
  is recorded as open and done again after a restart.
- It waits while a download, chapter check, matching, import or move of files of either work runs, and gives way to a
  reader instead of making them wait for longer than half a second.

## What people see

- One series in the library, with everything. Open pages get a `work.joined` event with both IDs.
- **The old address keeps working**: old work and chapter IDs answer with the staying work and chapter, in links, open reader
  tabs and progress sent by them, for good.
- Admins see what was joined, when, and what waits for a decision.
- **It can't be undone** with a button, as the metadata service can't undo its merge either. `work_joins` records both works,
  their entries, and every row that was combined or replaced as it was before, so a person can restore it by hand. Those
  rows are deleted with their user.
