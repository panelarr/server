# Importing a library

Panelarr can import a library and its reading state from a Suwayomi or Mihon backup, or from [a list of
titles](#importing-a-list). This page describes the backup reader, the preview, applying an import and lists. The API is in [api.md](api.md#imports).

## Why the backup file

Suwayomi and Mihon write the same backup format (`.tachibk`): protobuf with Mihon's field numbers, gzip-compressed.
Reading the file needs no credentials and no network access to the old server, works after that server is gone,
and covers both apps with one reader. Suwayomi exports only series in its library, while Mihon also keeps series that
are only in its history.

## Finding the sources

A backup names each series' source by the app's own source ID. Panelarr's core doesn't know any app's IDs: plugins
report, per source, the IDs it is known by elsewhere (`compat_ids`, `"<scheme>:<id>"`, e.g. `mihon:<id>` from a plugin
that runs Mihon extensions). The server stores them with the source on every sync (`sources.compat_ids`, a GIN index
for lookups; well-formed values only, at most 32 per source) and shows them to admins on the source calls
(`GET /sources`, and a source after a change), never to users.

The importer looks a source up by the ID its format uses (`Host.SourcesByCompatID`). More than one installed source
may claim one ID (two plugins serving the same extensions), so the lookup returns all of them, best first: sources
the importing user may use, then the others; within each, the plugin added first. Sources the user may not use and
ones their plugin no longer lists stay in the list, so the import can tell "not allowed" or "missing" from
"unknown". Series an import attaches are recorded with the origin `import`.

## The reader (`internal/importer/mihonbackup`)

`mihonbackup.Read` parses a backup into a plain model: the series with their source id, series URL, title, author,
artist, status, date added and categories; their chapters with the read mark, bookmark, last page read and
last-read time; the history; the categories; the names of the sources; and the trackers each series is linked to.
`Backup.Summary` counts these for a preview.

It decodes the wire format directly (`google.golang.org/protobuf/encoding/protowire`) instead of generating code
from a schema: it needs a handful of fields out of a large, app-specific format, and decoding only those makes
skipping everything else the default. Fields it reads:

| Message | Fields |
|---|---|
| `Backup` | 1 series, 2 categories, 101 sources |
| `BackupManga` | 1 source id, 2 URL, 3 title, 4 artist, 5 author, 8 status, 13 date added, 16 chapters, 17 category orders (packed or not), 18 tracking, 100 in library (defaults to true when absent), 104 history |
| `BackupChapter` | 1 URL, 2 name, 3 scanlator, 4 read, 5 bookmark, 6 last page read, 7 date fetched, 8 date uploaded, 9 number (float) |
| `BackupHistory` | 1 chapter URL, 2 last read |
| `BackupCategory` | 1 name, 2 order |
| `BackupTracking` | 1 tracker id (an entry without one is skipped) |
| `BackupSource` | 1 name, 2 source id |

Everything else is skipped: preferences, extension repositories, reader settings, fields only one of the apps
writes (such as Suwayomi's own fields from 9000 up) and the legacy source list (field 100, whose inner field 0 isn't
valid protobuf). Times are milliseconds since the epoch; 0 means unknown. Text has invalid UTF-8 replaced and NUL
characters removed, since PostgreSQL text holds neither.

Joins the reader makes:

- **Categories by order.** A series refers to its categories by their `order`, not their id, as Mihon restores
  them. Orders without a category are dropped; when two categories share an order, the first one wins.
- **Last-read times by chapter URL.** History entries name the chapter by its URL. Backups from older versions (Suwayomi
  before mid-2025, for one) have no history: read marks without times.
- **Source names by source id.** The backup lists names without a language.

### Rejected input

`Read` fails with one of these errors (wrapped with a detail for the user):

| Error | When |
|---|---|
| `ErrNotBackup` | Empty, not gzip or protobuf, damaged (truncated, bad checksum, a field of the wrong type) or missing a field Mihon requires (a series' source or URL, a chapter's URL, …) |
| `ErrUnsupported` | A legacy JSON backup |
| `ErrTooLarge` | Over one of the limits below |
| `ErrEmpty` | A valid backup with no series in the library |

An error of the reader passed in (a dropped upload) is returned as it is, not as a bad backup.

### Limits

The reader streams the file and holds one top-level message (one series with its chapters) at a time, plus the
model. Every collection the model keeps has a cap, and so does its text, so the memory an upload takes is bounded
however the file is crafted: a few bytes on the wire can become a much larger value (a 4-byte empty chapter is a
136-byte `Chapter`), and the decompressed size alone doesn't bound that. Going over any limit fails with
`ErrTooLarge`. Each limit can be set; zero takes the default. The defaults leave room for libraries far larger than
real ones (a large library has a thousand or so series with a few hundred chapters each):

| Limit | Default | What it bounds |
|---|---|---|
| `MaxFileSize` | 64 MiB | Bytes of the file as uploaded: the import upload's body limit |
| `MaxDataSize` | 256 MiB | Bytes after decompression, counted as they stream: a decompression bomb |
| `MaxMessageSize` | 16 MiB | One top-level message (a series with its chapters, a category or a source), which is buffered whole |
| `MaxSeries` | 50,000 | Series, in the library or not |
| `MaxChapters` | 1,000,000 | Chapters over all series |
| `MaxHistory` | 1,000,000 | History entries over all series |
| `MaxCategoryRefs` | 500,000 | Category orders listed by series, over all series, repeats included |
| `MaxTrackerLinks` | 200,000 | Tracking entries over all series, including those skipped for having no tracker id |
| `MaxCategories` | 1,000 | Categories |
| `MaxSources` | 5,000 | Source names |
| `MaxText` | 128 MiB | Bytes of text the model keeps (titles, URLs, names, …) after cleaning. Replacing invalid UTF-8 can double text, so the data size alone doesn't bound it |

The chapter, history and tracking counts of a series are checked before it is decoded, and its lists are allocated
once at their final size. Categories are joined to series on small integers: each distinct category name is hashed
once, every order maps to an index, and a series' orders are deduplicated on those indexes. The join is linear in the
orders listed and doesn't depend on how long the names are (a name can be megabytes).

What the defaults allow at most, from the size of each element on 64-bit platforms:

| Part | Worst case |
|---|---|
| Series (240 bytes each) | 11 MiB |
| Chapters (136 bytes each) | 130 MiB |
| History (40 bytes each) | 38 MiB |
| Category orders, then joined names | 8 MiB |
| Tracking, categories, sources and the maps that join them | 2 MiB |
| Text | 128 MiB |
| **Model, by element sizes** | **about 320 MiB** |
| Allocation overhead (size classes, string headers, slack in maps) | about 30 MiB more |
| **Model, as measured** | **about 352 MiB** |
| While reading: one message buffer, the text of the message being decoded, the series list growing, one series' last-read times | about 90 MiB more |
| **Peak heap, as measured** | **about 445 MiB** |
| **Peak RSS of the process, as measured** | **about 465 MiB** |

The measured figures come from the worst file a review could build within the defaults. The tests read a backup at
every count limit at once and small, hostile files (a few hundred KiB that hold millions of entries of one kind, text
that doubles when cleaned, or megabyte-long category names referred to half a million times), and check the memory
and time `Read` takes against these figures.

### One read at a time

These figures are for one `Read`. Each call holds its own buffers and model, so concurrent reads add up: a caller
must allow only one `Read` at a time or budget the memory of each. The importer does the first: one gate per process
(`importer.ProcessGate`) allows one read at a time, held from the read until the parsed series are stored and the
model can be collected. An upload that can't get the gate within a few seconds is refused (`429` with `Retry-After`)
instead of queueing in memory.

The gated section does more than `Read`: it turns the model into rows (each series' chapters as compact JSON) and
stores them with one `COPY`. Done naively, the model and all the rows are in memory together, on top of what
`Read` left for the collector. A review measured that at **614 MiB** on a backup of 50,000 series with 1,000,000
read, bookmarked chapters (with about 100-byte URLs), against 286 MiB for `Read` alone. The upload therefore:

- builds each row only when `COPY` asks for it (`pgx.CopyFromFunc`), and empties that series of the model once its
  row is built, so the model shrinks as the rows go out;
- runs the collector after every 16 MiB of rows built. Without that, the series dropped and the rows sent would stay
  on the heap until it reached twice the model, the collector's default target.

Measured with `TestUploadMemory` (`PANELARR_IMPORT_MEMORY=1 go test ./internal/importer -run TestUploadMemory -v`),
the heap above the process' own:

| Backup | `Read` alone | Whole upload, before | Whole upload, now |
|---|---|---|---|
| 50,000 series, 1,000,000 read and bookmarked chapters, 100-byte URLs (3.2 MiB file) | 285 MiB | about 545 MiB | 288 MiB |
| The same with 40-byte URLs and a last-read time per chapter (5.9 MiB file) | 419 MiB | about 610 MiB | 385 MiB |

The whole upload now peaks at the read's own peak, and the test checks it stays within 32 MiB of it. **Budget one
read at the limits, about 445 MiB of heap (465 MiB of RSS, see the table above), per server for imports**: that is
the most the gated section takes, whatever the file.

## The preview (`internal/importer`)

`POST /me/imports` copies the upload to a private temporary file, hashing it on the way, and checks two things first,
without the gate:

- **The same file again?** If the user already has an import of a file with the same SHA-256 that didn't fail or get
  cancelled, they get that import back.
- **Another import running?** If one of the user's imports is still running, the upload is refused. A partial unique
  index on `imports` enforces this (a test runs two uploads that both pass the first check and expects the index to
  refuse one).
- **Too many imports?** Each user keeps at most 20 imports (`importer.MaxImports`). Each holds the parsed series of a
  backup, tens of MiB for a huge one, and a preview of series that match nothing finishes quickly. Without a cap,
  imports would pile up. With 20, the upload answers `409 too_many_imports` until the user deletes one. The list of
  imports is paged.

Then it takes the gate, reads the backup and deletes the file. A process that stops mid-upload can't delete its file,
so at startup the server deletes every `panelarr-import-*` file left in its temporary directory (`<data>/.tmp`). It stores the import (`imports`, state `previewing`)
and one row per series in the backup's library (`import_items`), and queues the task `import.preview`. A file that
isn't a usable backup creates nothing.

A row keeps what later steps need, so nothing is uploaded twice:

- the title, author, artist, source (`mihon:<id>` and the backup's name for it), series key, date added and
  categories;
- the chapters with something to import (read, a page, a bookmark), as compact JSON. Each chapter's time is its
  last-read time; failing that, the chapter's fetch date; failing that, the series' date added. This way undated marks
  sort below real reading.

The task matches each series that is still `pending`, in file order, so a preview interrupted by a restart picks up
where it stopped. It finds the work in this order:

1. **The same series.** A work that already has this series (by key) attached on one of the Panelarr sources known
   by the backup's source ID: a re-import, or a series another user already has.
2. **The source's own details.** When the user may use that source, the source's title, alternative titles and
   people for the series, matched against the catalogue (`library.MatchEntry`, the same matching as adding a series
   found on a source).
3. **The backup's own title and people**, when the source isn't usable or doesn't answer.

Reading a series takes its turn in the source's [limits](matching.md#searching-the-sources), as queued work: the
preview and apply wait for it as long as it takes and stay in their state meanwhile. A busy source makes an import
slower; it is never taken for a source that didn't answer. So a large import from one source takes a while, in the
background: at the default limits (2 requests at once, 2 a second) 1,000 series take roughly 10 minutes to preview and
30 to apply, where the first matching and chapter checks of the new works share the source's rate.

A source has 5 minutes to answer (a plugin may take two for one call). Every failed read except "no such series"
counts as no answer: a timeout, a source that is down, rate limiting, a challenge. Such a series is never
`not_found`: unless the backup's own title finds the work for certain, it is `needs_choice`, with a message that says
so. A series that is attached to its work already isn't read again.

#### A source that doesn't answer

A preview or an apply stops asking a source when its reads keep failing, with no answer in between ("no such series"
is an answer):

| | When | Why |
|---|---|---|
| It hangs | 3 reads failed that each took 30 seconds or more, or ran out of time | Each one holds the import, one of the source's slots and one of the two places for backups' previews for minutes |
| It refuses | 20 reads in a row failed, over at least 2 minutes | A refusal costs next to nothing, and the source may only be restarting or have asked us to slow down |

So a silent source costs a run at most about 15 minutes, however many series it has (6 when its plugin gives up
after two), and a hiccup shorter than a minute and a half never ends it. The other sources go on. In a preview the
source's other series are matched by the backup's title, and those left open say that the source wasn't asked. In
an apply they are imported without being attached, and say so ([they can be asked for again](#applying-importapply)). What was counted is kept with the import, so a
restart goes on from there; the next run starts anew.

Series that were asked for in vain, by the preview or an apply, come last in the next run, so ones that always hang
don't keep the source's other series from being asked: an apply takes them after the others.

**Match again** (`POST …/rematch` with `needs_choice`) asks about the series a preview left open because of their
source, and only those of a backup's. The import counts them (`source_unanswered`) and each of their items says so,
until one is chosen or skipped. It doesn't revisit a series an apply imported without attaching it:
[attaching again](#applying-importapply) does.

Choosing an entry on an import that was applied already has somebody waiting: it answers `429 source_busy` after a few
seconds, or `502 source_failed` when the source doesn't answer, and changes nothing. Many choices in one call don't
wait for that over and over: after a source gave one of them no turn or no answer, the later ones for it are refused
without asking, and after 30 seconds so is every further choice that needs a source. The others go through, and the
refused ones can be sent again. A series its source didn't answer for before goes after the other choices of the
call, so one that always hangs holds them up only once.

Matching never guesses. A work counts as clear only with exactly one catalogue entry that has the exact title and a
shared author; anything else is a set of candidates. The catalogue is searched past the user's content rating limit,
so a series above the limit is reported as such instead of "not found". Entries above the limit are never offered as
candidates.

The outcome follows from the work found and the user's grants, the first that applies:

| Outcome | When |
|---|---|
| `not_allowed` | The work is above the user's content rating limit, above the instance's [content limit](configuration.md#content-limit) (and not in the user's library), or only on sources they may not use |
| `in_library` | The work is in the user's library already. This works without `may_add` too: their reading can still be imported |
| `not_allowed` | The user may not add works (`may_add`), or the source exists in Panelarr but they may not use it |
| `ready` | The work is clear and the source is usable: it will be attached |
| `source_missing` | The work is clear but no plugin provides the source: it imports without it |
| `needs_choice` | Several catalogue entries could be it |
| `not_found` | Nothing in the catalogue |

**Package hints.** For sources no plugin provides, the preview asks each enabled plugin with packages which
packages it offers but hasn't installed, and matches their sources' `compat_ids` against the missing ones. The
import's summary then says, for example, "Multi Comics would let Panelarr attach 2 series". A plugin that doesn't
answer is skipped.

Progress (series matched out of the total) is computed from the rows, so it survives reloads and restarts.
`import.progress` and `import.finished` go to the importing user only. If the task ends without finishing an import,
for example because an admin cancelled it or it ran out of attempts, the import is marked `failed` the next time the
user's imports are read, so a dead import never blocks a new one.

## The states of an import

| State | Means | Goes to |
|---|---|---|
| `previewing` | `import.preview` (a list's: `import.preview_list`) matches the series | `preview`; `cancelled` (`POST …/cancel`); `failed` |
| `preview` | Every series is matched; nothing changed yet | `applying` (`POST …/apply`) |
| `applying` | `import.apply` goes through the series | `done`; `cancelled`; `failed` |
| `done` | Every series was gone through | (resolving a series applies it, the state stays) |
| `cancelled`, `failed` | Stopped by the user, or the task ran out of attempts or ended early | `applying` again, once every series was matched: apply resumes |

`previewing` and `applying` count as running: a user runs one import at a time. Any import can be deleted, which
stops it first and keeps what it imported.

A cancelled or failed import can be applied again only if its preview finished. A preview stopped early left series
unmatched, so that import can't be applied: re-uploading the file makes a new import (an upload offers an earlier
import of the same file only if it didn't fail or get cancelled). Applying again is safe: series already applied are
skipped, and the rest go through as on a first apply. A cancel only signals the running task, which stops at the next
series: applying again before it has stopped answers `409 import_running` (rather than reusing that task, which would
end the new apply with it), so the client tries again a moment later.

## Applying (`import.apply`)

The counts don't show every change since a preview: a skip leaves them as they were, and so does choosing another
entry. So an import has a `revision`, a short hash over each series' outcome, chosen entry and result. Apply takes it
(optional in the API, required by the assistant tool `import_apply`) and compares it in the transaction that starts
the apply. A choice locks the import's row while it is written, so it is made before that comparison or refused.

`POST /me/imports/{id}/apply` moves an import to `applying` and queues the task `import.apply`. The task goes through
each series that is `ready`, `in_library` or `source_missing` and hasn't been applied or skipped, in file order, those
[their source didn't answer for](#a-source-that-doesnt-answer) before after the others. A
restart therefore resumes after the last series applied, and a cancel (`POST …/cancel`) stops between two series.
What was applied stays, and the rest keeps its preview outcome.

**Grants are checked again.** The preview's outcome reflects the user's grants when it ran. Apply loads the user
again and checks each series as it is then:

- whether the user can still see the work (content rating limit, sources);
- `may_add` for a work not in their library;
- whether the user may still use the backup's source;
- `may_add` or `may_manage_matches` to attach the backup's series to a work (see below).

A series that no longer passes becomes `not_allowed` with the reason. What apply did is kept apart from the preview's
`outcome`, as the series' `result`: `applied`, `already_imported` or `skipped`. A series whose work is already in the library
still gets its reading without `may_add`.

**The work and its source series.** A work not in the library yet is added like any add (`library.AddWith`), which
starts its matching on the other sources. A new entry takes the backup's added date (never a future one), and an
existing entry keeps its own. Works are shared, so attaching the backup's series (`library.AttachImported`, origin
`import`) never changes what other users rely on:

| The work, on that source | The import |
|---|---|
| No attached series | Attaches the backup's series |
| The same series attached | Nothing to do |
| Another series attached | Keeps it. The backup's series is recorded as a candidate, and the chapters are placed by number |
| The backup's series was rejected (detached by someone) | Doesn't attach it again. Chapters are placed by number |
| The source doesn't answer for the series | Doesn't attach. Chapters are placed by number |
| The user has neither `may_add` nor `may_manage_matches` | Doesn't attach, nor record a candidate. Chapters are placed by key when this very series is attached already, else by number |

The last row follows the manual paths: attaching a series by hand (`POST /works/{id}/series`) needs
`may_manage_matches`, and adding a work with a source (`POST /library`) needs `may_add`. An import never lets a user
change a shared work in a way neither would allow. Their own reading is still imported, and the series' message says
the series isn't attached.

**Asking a source again.** A series whose source didn't answer is imported without being attached, and applying
doesn't come back to it. The import counts these series (`without_source`) and each of their items says so.
`POST /me/imports/{id}/attach` does, on an applied import: it runs as `applying` over those
series only, asks each source again (those asked in vain last), and attaches by the rules above. It adds no work and
places no chapter twice. What it adds is the reading only the source's own chapters can take: chapters without a
number, and waiting chapters that were given up on meanwhile. For a series applied before attaching again existed,
those given up on were only counted: it takes back the numbered ones the work has no chapter for. The others are left
as they are, since they may have been placed and marked unread since. That is also so for a series of that time that
somebody attached by hand before this run: the chapters the work got by then stay without their imported reading, and
the series' message goes on counting them as ones that couldn't be placed, although Panelarr has them now. Deleting the
import and importing the same backup again places them; it also marks read again what was marked unread since. It needs `may_add` or `may_manage_matches`. A series
whose work is gone, or out of the user's library, is dropped from what can be asked again; one whose source still
doesn't answer, or isn't usable now, stays. A source that stopped listing itself (its language was turned off, say)
answers for a series as for one it doesn't have, so before believing that, the source's list is refreshed.

Attaching a series by hand on its work (`POST /works/{id}/series`) is the other way, and needs
`may_manage_matches`: an account that may only add works can ask the source again, but can't attach by hand.

**Placing chapters.** Each chapter with something to import goes on one of the work's chapters:

- by the source's chapter key, when the backup's series is the work's attached series on that source (whatever
  number the backup gives it);
- otherwise by chapter number. Backups store numbers as 32-bit floats, read by their shortest decimal form so that
  1.1 matches 1.1.

When two backup chapters land on one Panelarr chapter (two copies of chapter 5, say), they merge: read if either is,
with the later time and that copy's page, and bookmarked if either is.

**Reading never goes backwards.** Read marks and pages go through their own upsert, not the reader's:

```sql
completed  = progress.completed OR EXCLUDED.completed,
page       = CASE WHEN EXCLUDED.updated_at > progress.updated_at AND NOT progress.completed
                  THEN EXCLUDED.page ELSE progress.page END,
updated_at = GREATEST(progress.updated_at, EXCLUDED.updated_at)
-- written only when it changes something
```

What this means for the user:

- A chapter read in Panelarr stays read.
- A page or time that is newer in Panelarr is kept.
- History shows the backup's own last-read times, never the import's.
- "Continue" follows the chapter read last.
- History hidden or cleared before those times stays hidden.

A read mark has a time from the backup's history, else the chapter's fetch date, else the series' added date (see
the preview). Without any of them, it takes the time of the upload, which says nothing about when it was read. Such
an undated mark goes through a narrower upsert (`ImportUndatedProgress`): it may add a missing row (at the upload's
time) and mark an existing row read, but never moves the page or time of reading already in Panelarr. Otherwise it
would win as the newer reading, move pages back and flood History with "read just now". When two copies of a chapter
merge, a dated copy wins over an undated one. A time in the future (a wrong clock, or a crafted
file) is capped at the time of the apply, so it can't outrank later reading forever. The import's summary counts the
capped times (`clamped_times`). Bookmarks are added with the
mark's time and never removed. A series with nothing left to change gets the result `already_imported`, so applying a
backup again adds nothing. A series' reading and its record are written in one transaction, so a series interrupted
midway is applied again from the start (adding the work and attaching are idempotent).

**Chapters that arrive later.** (For a list, see [Reading of a list](#reading-of-a-list).) A newly attached series has no chapters until its first check, and a new work gets
its sources from matching. Chapters that can't be placed yet are kept with the series (`pending`), and are placed:

- whenever the work's chapters are rebuilt. The chapters service calls `OnUnified` hooks, and the importer queues
  `import.place` for the work, which costs one indexed query when nothing waits;
- by `import.pending`, which retries the import's waiting chapters with a backoff (5 minutes, doubling, at most 3
  hours).

Either of the two tells the owner's open apps with `progress.synced` when it placed something: once for each work, after
the reading is committed.

As long as a series of a backup waits, its import has a live `import.pending`. Whoever makes a series wait (apply, a
choice made after it, asking a source again, or given up chapters that turn up) queues it in the same transaction, so
neither a cancelled run nor a server that stops can leave a series waiting with nothing to end that. A task that finds
nothing waiting looks once more while new waiting series are held back, and frees its key with its end. A series that
starts to wait while the task runs doesn't make it start over: it goes on after its pause, and series whose chapters
arrive don't need it. At startup, imports that wait without a task (from versions before this rule, or because an admin
cancelled it) get one, due after 5 minutes. It asks no source, and a deadline that passed meanwhile counts as passed. A
series whose work was deleted waits for nothing and needs no task.

Chapters can also arrive while apply records the series: after it looked for them, and before what waits is committed and
visible to the hook. So apply looks once more after the commit; whichever commits last sees the other. An error there
doesn't fail the series, which is applied: `import.pending` tries again.

An import's works are matched and first checked behind downloads, which can take days. So what waits has no deadline
while the work's matching or the first check of one of its series is queued or running. 24 hours
(`importer.PendingFor`) after that is over (chapters listed, no source found, the check failed for good or was
cancelled; noticed at the next retry, at most 3 hours later), what is left after one more try at placing it counts as
`unplaced` and the series' message says so. That only ends the waiting: the chapters are kept as long as the import is, and are placed when a later
chapter check brings them. A later, scheduled check of a series that was never listed doesn't stop the clock again. A chapter
without a number that has no key to go by is unplaced right away. Each chapter is placed once and never again, so a
chapter the user marks unread later stays unread.

**A source that stays down.** Where all of a work's matching and first checks still to come wait for a source that
[keeps failing](configuration.md#when-a-source-keeps-failing), that could last for ever, so the 24 hours start when a
retry notices it, and the series' message says why it waits. If the source answers before they are over, the
deadline and the note go again, and what is still missing once the first check is done gets 24 hours of its own,
however late the rest ended. Else the chapters count as `unplaced` and the message says that the source keeps
failing.

**Chapters given up** are no longer waiting, for whatever reason they were given up. When a later chapter check brings
any of them (one that a person asks for is tried at once, also during a rest), they wait and are placed like before.
As the first time, the chapter key of the series' own source says which chapter is meant, and the number only where the
work has no chapter by that key; reading done in Panelarr since is never overwritten by older reading of the backup.
The message says that Panelarr has no such chapters, or, where the work has none at all, that no chapters of the work
are listed; one that blames a source changes so once every attached series of the work has been listed without an
error. Rests are forgotten at a restart, so a restart can start the 24 hours anew. What a list has waits without a
deadline, here too.

**Resolving by hand.** `POST …/items/{idx}/resolve` sets a series' catalogue entry, or skips it.

- The entry must be one the user may see. The series is checked like apply checks it, and refused with the reason
  when it doesn't pass.
- Before apply, the series then waits for apply with the others.
- After apply (`done`, `failed` or `cancelled`), it is applied at once, chapters and all, without uploading the
  backup again.
- A choice that fails, or is refused, leaves the series as it was: not found, waiting for a choice or skipped. It can
  be made again. One that fails because a [join of works](joining.md) ran at the same time is made once more first.
- A choice is refused when things changed while it was checked: an apply started, or even went by as a whole, or the
  series was chosen for otherwise. Recorded all the same, nothing would apply it. Skipping a series is fine after an apply.
- An applied series can't be resolved again: what it imported is the user's own to change.
- A series that goes to a work without a [metadata entry](matching.md#works-without-a-metadata-entry) takes an entry in place of it in one step,
  while it isn't applied or skipped. Skipping it first would lose that work: no choice can name it. A refused choice
  (a busy or silent source, an entry the user may not add, an import that runs) leaves the series and its work as
  they were, also when the import was applied already and applying the choice is what failed.

**A stop in between.** A choice made after the apply is recorded first and applied next. Until it is applied or
refused, the series is marked (`chosen_at`). If the server stops in between, the next start marks the series skipped,
with the message "the server stopped before this choice was applied: choose again", and choosing again applies it. The
start applies nothing itself: what was read, marked unread or taken out of the library since stays as it is. Adding the
work to the library or attaching its series may already have happened before the stop, and stays too.

A server that is applying a choice holds a lock on that series in the database for as long as it does, on one
connection of its own besides the pool, and another server that starts meanwhile leaves the series alone. The lock goes
with the connection: a database that hasn't noticed yet that a server is gone leaves its series marked until a later
start.

Only marked series are skipped at a start. Versions before the mark could leave a choice recorded that looks the same,
after a stop or an error, possibly long ago; those are never touched. Such a version can run on the newer database: it
knows nothing of the mark, so one that is left over leads at most to being asked to choose again.

## Importing a list

A list of titles is the second import format (`format: list`), for libraries that come from anywhere else: a
spreadsheet, another app's export, or an assistant that calls the API. It only replaces the backup file. The preview,
the choices, apply and the report are the ones described above, with the same states, grants and limits.

There are two ways in:

1. **A draft, in small calls.** `POST /me/imports/lists` opens a draft, `POST /me/imports/{id}/items` adds up to 100
   items per call, and `POST /me/imports/{id}/preview` starts matching. A thousand titles take a dozen calls.
2. **A JSON file.** `POST /me/imports/lists/upload` takes the whole list at once, `{"name": "…", "items": [ … ]}`, and
   starts its preview, like uploading a backup. It shares the backup's gate, so one file is read at a time.

### Items

```json
{
  "ref": "42",
  "title": "Paper Cranes",
  "authors": ["A. Author"],
  "added_at": "2024-03-01T10:00:00Z",
  "chapters": [{"number": 1, "read": true, "read_at": "2025-01-10T20:00:00Z"}, {"number": 2, "page": 4}]
}
```

The format is complete, so it doesn't change when later versions use more of it. What each field does today:

| Field | Today |
|---|---|
| `ref`, `title` | Required. `ref` is the caller's own ID for the item |
| `alt_titles`, `authors` | Matching, with the title |
| `entry_id` | The catalogue entry, already chosen: taken without looking at anything else |
| `added_at` | The date of a new library entry |
| `chapters` | Read marks, pages, times and bookmarks, placed by chapter number |
| `read_through`, `last_read_at` | Read marks for every numbered chapter up to a number, and when it was last read: see [Reading of a list](#reading-of-a-list) |
| `external_ids`, `year`, `type` | Matching, see [Matching a list](#matching-a-list) |
| `categories` | **Kept, not applied yet**, as for backups |

Nothing is ignored silently. The import's `summary.not_used_yet` names each kept field with how many items have it,
in the draft and in the preview, and an unknown field (a score, a status, notes) is refused.

### Reading of a list

These are the rules for a list's `read_through`, `last_read_at` and `chapters`. A backup's reading follows
[Applying](#applying-importapply) and is unchanged. Read marks are personal data that can't be taken back in bulk, so
where a rule had to choose, it leaves reading out rather than making some up, and never removes any.

**What "read up to N" covers**

| Chapter | With `read_through` 45 |
|---|---|
| 0, 1, 12.5, 45 | Read: every chapter whose number is at most 45, compared as a decimal number |
| 45.5 | Not read. `read_through` 45.5 covers it |
| Without a number (specials, side stories, notices) | Not read, and not waited for: nothing says whether they were |
| On several sources or in several languages | One chapter per number in Panelarr, so marked once, whoever has a copy |
| Known, but no source lists it now | Read |
| Also in `chapters` | Read, with the page, date and bookmark given there |

**Later chapters.** The rule stays with the item for as long as the import is kept:

- A chapter up to N that appears later (a second source has 12.5, or the first check brings the first chapters) is marked
  read then. One above N never is.
- Listed chapters wait for theirs in the same way. Neither has a deadline, unlike a backup's 24 hours: a list brings no
  source series, so its chapters may appear only when somebody confirms a match, weeks later.
- **Each number is marked once per item.** The item remembers the numbers it marked (`import_items.read_numbers`),
  whether or not the chapter was read already. So a chapter the user marks unread stays unread: also when new chapters
  arrive, and when a chapter is deleted and made again because its source was replaced.
- Reading a chapter again gives it a newer date and page, which nothing from the list touches.

**Reading that exists already**

- A read chapter stays read, and a newer date or page stays.
- A chapter started before the import was made is marked read, with its page and date kept (unless the list's date is
  newer). One the user opened after that is left as it is: they are reading it.

**Several imports.** Each keeps its own rule, so the higher N counts. A chapter that an earlier **list** of the user
marked read and that isn't read now was marked unread by them, so another list doesn't mark it again; the item's message
says how many. That holds also for one the earlier list left as it was because the user was reading it. Deleting the
earlier import deletes this memory: importing again after that marks them. Only lists keep it: a chapter a **backup**
marked read and the user marked unread since is marked read again by a later list. Applying the same list again changes
nothing (`already_imported`).

**Dates**

- Reading without a date is stored with the time `1970-01-01T00:00:00Z` (`reader.Undated`), since `progress.updated_at`
  can't be empty and API clients expect it. It is older than any real reading, so everything that compares times is right
  as it is, and any real reading replaces it. History leaves such rows out, and they don't count for `last_read_at`, which
  the "recently read" sorting uses. A series with nothing but undated reading is `started` without a `last_read_at`.
- `last_read_at` goes to the item's last chapter: the highest one it marked read or started. That is not done when the
  chapter has its own `read_at`, or when another chapter in the list is dated as late, which already tells it.
- **It is given once**, by the first placement that marks anything for the item (`import_items.read_marked`). Chapters
  marked later from `read_through` have no date, also higher ones, so they stay out of History; the dated chapter keeps
  its date. When nothing is known at first, the first chapters to arrive get it. A listed chapter's own `read_at` is used
  whenever it is placed. One consequence: with chapter 50 started (and unfinished) and a higher one listed as read that
  appears only after 50 got the date, "Continue" opens 50, not the chapter after the higher one.
- A date in the future counts as the time of the apply, also for chapters placed much later.
- **"Continue" never moves back.** With everything undated, it opens the chapter after the highest one read. If the list's
  dates would make it open an earlier chapter than now (the user is at 50 here, the list says 30 was read last month), those
  dates that are later than the user's last reading here are dropped, and the chapters are marked without a date. The
  import's `summary.dropped_dates` says for how many chapters.

**The library entry and the work**

| What happens | The reading |
|---|---|
| The user removes the work from their library and adds it again | Nothing changes: reading isn't deleted with the entry, and what waits is still placed |
| The catalogue merges the entry into another | The work stays, or its entry changes: what waits goes with the work |
| The work itself is deleted | Its reading goes with it. The item's message and the import's `waiting.works_gone` say that the rest can't be placed. Importing the title again brings it back |
| The import is deleted | What was placed stays, what waits is given up: `DELETE` answers how much. Chapters that appear later aren't marked any more |

**In the report.** An item says whether apply `added` its work to the library, how many chapters were `placed` (marked by
either rule), how many listed ones are `pending`, and the `highest_chapter` Panelarr knows. Its `message` warns when N is
above that: a mistyped number, or chapters no source has. The import's `waiting` sums up what still waits.

**How it stays correct while other things run**

- Placing locks the work's row (`FOR KEY SHARE`) before the item's. A rebuild of the chapters and deleting the work wait for
  it, so it sees all of a rebuild or none, and a rebuild that comes after it finds the item waiting. Whoever deletes or joins
  works should lock in the same order, work first.
- Placing (a list's or a backup's) and marking chapters read or unread in bulk take one lock per user and work, so the user's change comes fully before
  or after, never in between.
- After every rebuild of a work's chapters one query looks for items that can place something
  (`PlaceableImportItems`). For a list that is only when a chapter exists that it hasn't handled, so thousands of waiting
  works cost each check one index lookup and queue nothing. If chapters arrive in the moment `import.place` ends, the work's next
  chapter check places them.

**Lists applied before this existed** need no new upload: at the work's next chapter check their `read_through` is
applied, and chapters they had given up on after 24 hours wait again. One that had placed something then gets no
`last_read_at` any more, as that was its first placement. Undated reading they already placed keeps the import's
time, as dates are never moved back.

### Limits

| What | Limit |
|---|---|
| Items | 5,000 per import, 100 per call |
| Request body | 1 MiB per call; 64 MiB for a file, with 1 MiB per item |
| Chapters | 5,000 per item, 1,000,000 per import |
| Categories | 50 per item, 1,000 different ones per import |
| Text | name 100 characters; `title` and `alt_titles` (50) 500; `authors` (20), `ref`, `entry_id` and IDs (20) 200; categories 100 |
| Numbers | chapters 0 to 100,000 with at most 7 digits, as numbers are kept like a backup's; pages 0 to 10,000; years 1800 to 2200 |
| Dates | after 1970: other apps write 1970 for "unknown" |

A draft answers for each item: `accepted`, `replaced` or `invalid` with the field and the reason. One bad item doesn't
stop the others. A file is taken whole or not at all, and names up to 20 problems at once: with a file, the caller can
correct it and send it again, and a partly imported file would be hard to notice. It is read as strictly as a call:
names match with their letter case, and `null` is refused. A byte order mark at the start is accepted.

A chapter with `read_at` but no `read`, `page` or `bookmark` makes its item `invalid`, and so does a number listed twice
with different data among the chapters an item keeps: either would lose part of what was sent. A chapter listed twice with
exactly the same data counts once.

### Drafts

- **Where it came from.** Every import records how it was made, its `origin`: `file` (an uploaded backup or list),
  `api` (a draft opened with a call to the API) or `assistant` (a draft opened through [`/mcp`](mcp.md)). A draft
  keeps the origin it was opened with. Imports made before this was recorded have none.

- **Repeating is safe.** An item with a `ref` the draft has replaces that item in its place, and starting a draft with
  the open draft's name returns it. A `ref` used twice within one call is `invalid`, since one of the two would be lost.
- **One open draft per user**, enforced by a partial unique index. Calls that race to open one get the same draft.
- **Items and the preview don't overlap.** Adding a batch and starting the preview both lock the import's row. A preview
  started while a batch is being added starts after it, with the whole batch; a batch after that is refused.
- **An interrupted preview goes on.** A backup can be uploaded again; a draft's items can't. So the preview of a list
  that was cancelled or failed can be started again, and matches what is left. Until then no entry can be chosen for
  its items (`409`, `import_preview_unfinished`), since a choice after a cancel applies at once. Items that aren't matched
  yet can't be skipped either; the others can.

### Matching a list

A wrong automatic match puts somebody's reading on the wrong work, and nobody notices among a thousand titles. A needless
question costs one click, or one line of an assistant's answer. So an item is matched by itself only when nothing the list
says speaks against it. **Every doubt ends in `needs_choice`, never in the likeliest guess.** A backup is still matched
as [described above](#the-preview-internalimporter); these rules are for lists only.

**The order.** The first step that finds something decides; a doubt in it isn't settled by a later, weaker step.

| Step | The item is clear when |
|---|---|
| 1. The chosen `entry_id` | The entry exists and the user may see it. Nothing else is compared |
| 2. `external_ids` | Every ID that leads somewhere leads to the same entry, at least one of them to [no other](#an-id-that-several-works-carry), that entry's title fits, and nothing [speaks against it](#what-speaks-against-an-entry) |
| 3. Title and author | Exactly one entry has one of the item's titles and shares an author, as for backups, and nothing speaks against it. The year isn't compared here |
| 4. Title, year and type | Exactly one entry has one of the item's titles at all, its year is the same or one off, its type is the same, and nothing speaks against it |

Without any of these, the item is `needs_choice` with up to five candidates, or `not_found` without one. Step 4 counts every
entry with the title, also those with another year or type: with two works of one name, a person decides.

**What "the title fits" means.** One of the item's titles (`title` or `alt_titles`) equals one of the entry's titles in any
language. Letter case, accents, punctuation and spaces don't count. Words do: *Night Garden* doesn't fit
*Night Garden: Dawn* or *Night Garden 2*, since a sequel or a spin-off is what a wrong ID typically leads to. A misspelled title
therefore needs a choice, with the ID's entry as the first candidate. In steps 3 and 4 the spaces count too, as they do for
backups.

**When an ID is trusted.** Never by itself: assistants mix up IDs, and an ID of an animated series often is a valid ID of some
other manga. It needs a title that fits, and nothing else the item says about itself may contradict it. The metadata service answers for an ID: it follows entries that were merged, and asks
a provider that can look up other sites' IDs when it doesn't know one.

| The ID | What happens |
|---|---|
| Leads to an entry | See step 2 |
| Leads to several entries | See [below](#an-id-that-several-works-carry) |
| Is unknown to the catalogue | Counts neither for nor against: steps 3 and 4 go on. The message says so when they find nothing |
| Can't be checked: the metadata service says a provider that may know it can't be asked, no answer comes in time, or the item has more than five IDs to ask for | As unknown, but step 4 isn't enough then. The message says that matching again later may help, and names the sites that couldn't be asked |
| Leads to an entry the catalogue has marked as removed | As unknown |

#### An ID that several works carry

Two editions that a provider keeps apart can both name the same record at another site. The metadata service then lists
every entry that carries the ID (the first and up to four others, and whether there are more), and the ID alone doesn't say
which is meant: the item is `needs_choice` with "several works carry its ID", and they are all offered.

Another ID of the item decides when it leads to just one of them: that entry is then checked like any other. Its title, its
authors, its type and its year don't decide, since an ID in doubt isn't settled by weaker facts.

An item's IDs are looked up in a fixed order, so the order in the list changes nothing. An ID that an entry already found
lists isn't looked up, so it isn't checked for being shared, until one of the item's IDs turns out to be: then the rest
are all looked up.

#### What speaks against an entry

| Doubt | Steps |
|---|---|
| Two IDs lead to different entries, with none in common | 2 |
| An ID leads to several entries and no other ID to just one of them | 2 |
| The ID's entry has a title that doesn't fit | 2 |
| The entry has another ID at a site the item gives an ID for. This also catches a wrong ID that the catalogue doesn't know | 2, 3, 4 |
| The item's `type` and the entry's are different kinds of work: a novel and a comic, for example. They often share the title and the author. *Manga* against *manhwa* or *webtoon* is no doubt here, as lists use these loosely, but isn't "the same type" in step 4 | 2, 3, 4 |
| The item gives no `type` and the entry is a novel. Many titles exist as a novel and as a comic | 2, 3 |
| No author is shared, and the years aren't known to be at most one apart | 2 |
| The years are more than one apart, and no author is known to be shared | 2 |
| No author is shared, where both are known | 4 |

A fact counts only when both sides have it: a missing author, year or type contradicts nothing, and a placeholder
author such as *Unknown* or *Various* is a missing one. In step 2 one contradiction is enough, unless the other fact
confirms the entry: names are romanized in several ways, so another author passes when the year is at most one off;
sites count years differently, so another year passes when an author is shared. An ID that leads to a comic is not
asked about because a novel has the same name: the ID says which of the two is meant, and so many comics have such a
novel that nearly every item without a type would need a choice.

**What happens on each kind of doubt.** The item is `needs_choice`, its `message` names the doubt, and the candidates are the
entries of the IDs first, then those found by title. Candidates say their year, their type and whether the work is in the
user's library already.

- **Above the user's content rating limit.** A clear work is `not_allowed`, as for backups. In a doubt, such an entry is left
  out of the candidates and isn't mentioned: the message is the one an unknown ID would get. When no other candidate is
  left, the item is `not_found`. It still counts as an entry with the
  title or the ID: leaving it out would make the other one look like the only one. So an ID that a visible and a hidden
  entry carry leaves the visible one to be chosen, with the message an unknown ID would get.
- **Duplicate entries.** Two identical entries make steps 3 and 4 unclear, so a catalogue with many duplicates means many
  needless choices: merge them first. An ID leads to one of the two, which is enough for step 2.
- **A chosen entry that is gone**, or above the user's limit, is never replaced: the item gets the candidates found by title, and a message.
- **The instance's content limit** ([configuration](configuration.md#content-limit)) refuses a clear or chosen work above it unless it is in the user's library already. The item is `not_allowed` with a message saying so, at matching and again at apply. So is an item whose only candidates are above the limit, though none of them is clear: its message says that, and matching it again after raising the limit offers them.
- **The metadata service doesn't answer.** The preview stops at that item and is tried again; nothing is decided from half
  an answer.

**Matching again.** `POST /me/imports/{id}/rematch` matches a list's `not_found` items once more, or its `needs_choice` ones
(`{"outcomes": ["needs_choice"]}`), for example after duplicates were merged or a provider is back, or its `not_allowed` ones after
an admin raised the content limit (a backup can be matched again for `not_allowed` too, and for
[series its source didn't answer for](#a-source-that-doesnt-answer)). Chosen, skipped and applied
items stay as they are. The import goes back to `previewing`, then `preview`; applying it again goes on with what is new.

**Many choices at once.** `POST /me/imports/{id}/items/resolve` takes up to 100 choices and answers for each: `resolved`,
`skipped`, or `refused` with a code and a message. One bad choice doesn't stop the others. Sending the same choices again
answers the same and changes nothing.

An item names no source. When its work is clear it is therefore `ready`, never `source_missing`, and no package is
suggested. The catalogue is searched with the first 500 bytes of a title and compared with all of it.

#### What a preview asks of the metadata service

Items are matched one after another, so an import has one call in flight at any time, and at most four previews run at once
on a server: two of backups and two of lists. A list asks no source, so it doesn't wait for a place behind backups, which
may wait long for theirs. There is no pause between items: the next call waits for the last one's answer, so a slow service is asked less.

| Item | Calls |
|---|---|
| IDs that lead to one entry that fits | 1 lookup: the other IDs are compared with what the entry lists |
| Title and author, or title, year and type | 1 search (at most 3, when alternative titles are needed) and one read for each of the first hits, at most 5; at most 3 more reads for entries further down with the same title |
| IDs nobody knows | 1 lookup each, at most 5, then as above |

So an item costs 16 calls at the very most, and one with a good ID costs one. An ID the catalogue doesn't know may cost the
metadata service a request to a provider, at that provider's own rate limit: thousands of unknown IDs can take hours,
one at a time. After three lookups in a row for one site got no answer in time, the rest of that preview doesn't ask for
its IDs any more; the items this leaves unclear name the site, and matching them again asks it anew. An answer that the site
can't be asked, as when its plugin is down, costs no time and doesn't count: the metadata service still answers for the IDs
it knows.

**Measured** with the real metadata service and PostgreSQL on one busy 10-core machine, a made-up catalogue of 150,000 works
with 600,000 titles, and somebody else searching four times a second all the while:

| List | Preview | The other's searches, median / 95th percentile |
|---|---|---|
| 5,000 items, 60% with IDs, 40% with title and author | 2 min 39 s | 22 / 70 ms; before it 66 / 144 ms, when the machine was busier |
| 600 items with IDs | 14 s | 95 / 186 ms; before it 147 / 638 ms |
| 600 items with title and author | 1 min 37 s | 61 / 114 ms; before it 79 / 652 ms |
| 300 items with two alternative titles each | 1 min 32 s | 70 / 193 ms; before it 64 / 153 ms |

The searches varied more with what else the machine did than with the preview. IDs that a provider has to be asked for
weren't part of the measurement.
