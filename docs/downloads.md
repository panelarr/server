# Downloads and storage

Downloaded chapters live in the **shared library**: each chapter is stored once, whoever asked for it, and every user's reader uses that file.

## Storage

Admins configure where files go (`/api/v1/storages`):

- **local**: a directory (which may be a mounted network share). On first start the server creates one at `<PANELARR_DATA>/library` as the default.
- **s3**: any S3-compatible service (endpoint, bucket, optional prefix and region, path-style addressing for most self-hosted services, access key and secret key; the secret is stored encrypted and never shown).

A storage is checked (write, read back, delete a probe) before it is saved. One storage is the default for new downloads. Files are addressed by storage and key, and the reader reads archives with ranged reads, so object storage works without downloading whole files. A storage with files can't be removed; move its files to another storage first (a task with progress; asking for the same move while it runs makes it run once more, for files that arrived meanwhile). The default storage can't be removed either.

## Downloading

Users with the `may_download` grant (and admins) download chapters of a work: chosen chapters, all, or all unread. A chapter already downloaded or queued by anyone isn't queued again; one whose file was deleted can be asked for at once. Each download is a task: it fetches the pages of the chapter's chosen copy through the source's plugin, within the source's limits across all users and [after people](matching.md#who-goes-first-at-a-source). It holds one of the source's slots only while it reads the chapter's list of pages, so people and imports reach the source while the images are fetched, which keep the source's image limits. At most 4 chapters are downloaded at once, and of one source no more than it has slots. The source's other tasks (chapter checks, matching) count with its downloads until those end, so where a source has one slot they wait for the whole chapter that is being downloaded, but not for those asked for after them. A check that comes due after the source's downloads were asked for can wait for them, while other sources have downloads as well. Sources [take turns](#whose-download-is-next). A download writes a CBZ:

- pages stored uncompressed as `0001.jpg`, `0002.png`, …;
- `ComicInfo.xml` with series, number, volume, title, writer, artist, summary, genres, language, link, reading direction (`YesAndRightToLeft` for manga), age rating and Panelarr's IDs in `Notes`;
- built in a temporary file (`<PANELARR_DATA>/.tmp`), checksummed (SHA-256), then stored atomically: a page image that fails is first tried again like the reader's (see [the reader](reader.md)); a page that still fails fails the download and leaves nothing behind, and the task retries with growing waits (after the source's retry-after when it asked for one). A definite answer (chapter not found, unsupported, a rejected plugin key, a permission refused or a request reported as invalid with no further reason) fails the download at once; retry it once the cause is fixed. A login wall or a refused request is tried again like other failures.

### Whose download is next

Each time one of the 4 places is free, it goes to the source whose last download started longest ago, and there to the chapter that was asked for first. So a source with little to do gets its turn soon, even when a few slow sources have long backlogs: it waits for a place, and for about one chapter of each other source that has downloads queued. (It can be two of one source, when the server was already handing out a place as the download came in.) A source that had no download since the server started goes before those that had one.

- **The order within a source stays** the one in which its chapters were asked for. A download that failed comes back when its wait is over.
- **A source's older tasks go first.** A download doesn't pass a chapter check or another task of its own source that has been due for longer and is as urgent. So the checks of an update of the library don't wait for chapters asked for later, and a source with many older checks downloads once those have started. One that can't run holds nothing up: its kind is paused or has all its places taken, or the source rests from it. The other way round, a younger check can start while an older download waits for its source's turn or for a place.
- **More urgent ones go first.** A download that somebody retries by hand goes before all others, whichever source it is from.
- **No place stays empty** while a source with downloads queued may run one more. When only slow sources have work, they use all 4 places.
- **A turn is a chapter, however long it takes.** A source with quick chapters gets as many turns as a slow one, not as much time. While slow sources fill the places, a quick one with a long backlog of its own therefore advances one chapter per round.
- **Long backlogs finish later** when other sources have downloads too, by about the time those take.

The server keeps the turns in memory: after a restart, the source with the oldest download begins.

### The file

Files are named by the template in the instance setting `downloads.naming_template` (default `{work} [{work_id}]/{volume} {chapter} - {title} [{group}].cbz`; placeholders `{work}`, `{work_id}`, `{volume}`, `{chapter}`, `{title}`, `{group}`, `{lang}`). Names are made safe for SMB/NTFS shares; a name taken by another chapter gets the chapter's ID added.

**Download new chapters**: a user may turn this on per library entry; new chapters found by update checks are then queued.

`GET /api/v1/downloads` lists downloads with their state and progress (users see their own; admins everyone's with `all=true`), and the event stream reports progress and `chapter.downloaded`. Admins pause (the `download.chapter` task kind), cancel and retry downloads through the task endpoints, and delete a chapter's file. Removing a work from a library never deletes files.

Downloaded chapters are read from their file; the reader falls back to the source when the file's storage can't be reached.
