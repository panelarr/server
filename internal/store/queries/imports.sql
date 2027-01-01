-- name: CreateImport :one
INSERT INTO imports (user_id, format, file_sha256, state, summary, origin)
VALUES (@user_id, @format, @file_sha256, 'previewing', @summary, @origin)
RETURNING *;

-- name: GetImport :one
SELECT * FROM imports WHERE id = @id AND user_id = @user_id;

-- name: GetImportByID :one
-- For the import's own tasks, which act for its user.
SELECT * FROM imports WHERE id = $1;

-- name: FindImportByFile :one
-- The user's latest import of the same file that didn't fail or get
-- cancelled: a re-upload offers it instead of starting another.
SELECT * FROM imports
WHERE user_id = @user_id AND file_sha256 = @file_sha256 AND state NOT IN ('failed', 'cancelled')
ORDER BY created_at DESC LIMIT 1;

-- name: RunningImport :one
SELECT * FROM imports WHERE user_id = @user_id AND state IN ('previewing', 'applying') LIMIT 1;

-- name: ListImports :many
-- Newest first, after a (created_at, id) cursor.
SELECT * FROM imports WHERE user_id = @user_id
  AND (sqlc.narg(before_created)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(before_created)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY created_at DESC, id DESC LIMIT @lim;

-- name: CountImports :one
SELECT count(*)::int FROM imports WHERE user_id = $1;

-- name: SetImportSummaryKey :exec
UPDATE imports SET summary = jsonb_set(summary, ARRAY[@key::text], @value::jsonb) WHERE id = @id;

-- name: AddImportUnanswered :exec
-- Records a series its source was asked for in vain, once.
UPDATE imports SET summary = jsonb_set(summary, '{unanswered_series}',
    coalesce(summary->'unanswered_series', '[]'::jsonb) || to_jsonb(@idx::int))
WHERE id = @id AND NOT coalesce(summary->'unanswered_series', '[]'::jsonb) @> to_jsonb(@idx::int);

-- name: SetImportTask :exec
UPDATE imports SET task_id = @task_id WHERE id = @id;

-- name: FinishImportPreview :one
-- Ends a preview, unless the import was deleted or moved on meanwhile.
UPDATE imports SET state = @state, summary = summary || @summary::jsonb, message = @message,
    finished_at = CASE WHEN @state::text IN ('failed', 'cancelled') THEN now() ELSE finished_at END
WHERE id = @id AND state = 'previewing'
RETURNING *;

-- name: DeleteImport :one
DELETE FROM imports WHERE id = @id AND user_id = @user_id RETURNING *;

-- name: InsertImportItems :copyfrom
INSERT INTO import_items (import_id, idx, title, author, artist, source_compat_id, source_name, series_key, added_at, categories, chapters, chapters_read, bookmarks)
VALUES (@import_id, @idx, @title, @author, @artist, @source_compat_id, @source_name, @series_key, @added_at, @categories, @chapters, @chapters_read, @bookmarks);

-- name: PendingImportItems :many
-- The next series the preview hasn't matched yet: those in late, or those
-- not in it.
SELECT import_id, idx, title, author, artist, source_compat_id, source_name, series_key, list
FROM import_items WHERE import_id = @import_id AND outcome = 'pending' AND idx > @after
    AND (idx = ANY(@late::int[])) = @is_late::boolean
ORDER BY idx LIMIT @lim;

-- name: SetImportItemMatch :exec
UPDATE import_items SET outcome = @outcome, work_id = @work_id, entry_id = @entry_id, source_id = @source_id, source_state = @source_state,
    candidates = @candidates, message = @message
WHERE import_id = @import_id AND idx = @idx;

-- name: ImportOutcomeCounts :many
SELECT outcome, count(*)::int AS series, coalesce(sum(chapters_read), 0)::int AS chapters_read,
    coalesce(sum(bookmarks), 0)::int AS bookmarks, (count(*) FILTER (WHERE result = 'skipped'))::int AS skipped,
    -- Refused by the instance's content limit: their message says so.
    (count(*) FILTER (WHERE outcome = 'not_allowed' AND message = ANY(@limit_reasons::text[])))::int AS above_instance_limit
FROM import_items WHERE import_id = @import_id GROUP BY outcome ORDER BY outcome;

-- name: ImportRevision :one
-- A short name for what apply would go by: it changes with every item's
-- outcome, chosen entry (for a work without one: the work) and result.
SELECT left(md5(coalesce(string_agg(idx::text || ' ' || outcome || ' ' || result || ' ' ||
    CASE WHEN entry_id = '' THEN coalesce(work_id::text, '') ELSE entry_id END, E'\n' ORDER BY idx), '')), 12)::text
FROM import_items WHERE import_id = $1;

-- name: ImportResultCounts :many
-- Series per result of apply (those apply went through or skipped).
SELECT result, count(*)::int AS series FROM import_items
WHERE import_id = $1 AND result <> '' GROUP BY result ORDER BY result;

-- name: ImportWithoutSource :one
-- Series applied without their source because it didn't answer.
SELECT count(*)::int FROM import_items WHERE import_id = $1 AND attach <> '' AND work_id IS NOT NULL;

-- name: ImportSourceUnanswered :one
-- Series left to choose because their source didn't answer, by their
-- messages: those matching again takes (see ResetImportItems).
SELECT count(*)::int FROM import_items
WHERE import_id = @import_id AND result = '' AND outcome = 'needs_choice' AND message = ANY(@unanswered::text[]);

-- name: ImportMissingSources :many
-- Series per source the preview found missing in Panelarr, for package hints.
SELECT source_compat_id, count(*)::int AS series FROM import_items
WHERE import_id = $1 AND source_state = 'missing'
GROUP BY source_compat_id ORDER BY source_compat_id;

-- name: ListImportItems :many
SELECT import_id, idx, title, author, artist, source_compat_id, source_name, series_key, added_at, categories,
    outcome, work_id, entry_id, source_id, source_state, candidates, chapters_read, bookmarks, pending, message,
    result, applied_at, placed, unplaced, ref, list, added, attach, jsonb_array_length(chapters)::int AS chapters,
    coalesce((SELECT max(c.number) FROM chapters c WHERE c.work_id = import_items.work_id), -1)::float8 AS highest_chapter
FROM import_items
WHERE import_id = @import_id AND (sqlc.narg(outcome)::text IS NULL OR outcome = sqlc.narg(outcome))
  AND (sqlc.narg(result)::text IS NULL OR result = sqlc.narg(result)) AND idx > @after
ORDER BY idx LIMIT @lim;

-- name: AttachedSeriesByKey :many
-- The works that have the series (by key) attached on one of the sources:
-- preferring the sources in the order given, then a work in the user's
-- library, then one the catalogue knows.
SELECT s.work_id, s.source_id FROM source_series s
JOIN works w ON w.id = s.work_id
LEFT JOIN library_entries l ON l.work_id = s.work_id AND l.user_id = @user_id
WHERE s.source_id = ANY(@source_ids::text[]) AND s.key = @key AND s.state = 'attached'
ORDER BY array_position(@source_ids::text[], s.source_id), (l.user_id IS NULL), (w.meta_entry_id IS NULL), w.created_at, w.id;

-- name: SettleStaleImports :execrows
-- Imports whose task ended without finishing them (an admin cancelled it,
-- or it ran out of attempts) stop counting as running: they failed, except an
-- apply with nothing left to go through, of which only the end wasn't
-- recorded.
WITH stale AS (
    SELECT i.id, i.task_id, (i.state = 'applying' AND NOT EXISTS (
        -- As in ImportItemsToApply.
        SELECT 1 FROM import_items WHERE import_id = i.id AND (attach = 'queued'
            OR (applied_at IS NULL AND result = '' AND outcome IN ('ready', 'in_library', 'source_missing')))))::boolean AS applied
    FROM imports i
    WHERE i.user_id = @user_id AND i.state IN ('previewing', 'applying')
      AND NOT EXISTS (SELECT 1 FROM tasks t WHERE t.id = i.task_id AND t.state IN ('queued', 'running'))
)
UPDATE imports SET state = CASE WHEN stale.applied THEN 'done' ELSE 'failed' END,
    message = CASE WHEN stale.applied THEN '' ELSE @message::text END, finished_at = now()
FROM stale
WHERE imports.id = stale.id AND imports.state IN ('previewing', 'applying') AND imports.task_id IS NOT DISTINCT FROM stale.task_id;

-- name: StartImportApply :one
-- From preview, or again after a cancel or a failure (it resumes): once
-- every series was matched.
UPDATE imports SET state = 'applying', message = '', finished_at = NULL, summary = summary - 'source_streaks'
WHERE id = @id AND user_id = @user_id AND state IN ('preview', 'cancelled', 'failed')
  AND NOT EXISTS (SELECT 1 FROM import_items WHERE import_id = imports.id AND outcome = 'pending')
RETURNING *;

-- name: StartImportAttach :one
-- Another run over an applied import, to ask sources again: only once apply
-- has nothing left to go through.
UPDATE imports SET state = 'applying', message = '', finished_at = NULL, summary = summary - 'source_streaks'
WHERE id = @id AND user_id = @user_id AND state IN ('done', 'cancelled', 'failed')
  AND NOT EXISTS (SELECT 1 FROM import_items WHERE import_id = imports.id AND (outcome = 'pending'
      OR (applied_at IS NULL AND result = '' AND outcome IN ('ready', 'in_library', 'source_missing'))))
RETURNING *;

-- name: QueueImportAttach :execrows
UPDATE import_items SET attach = 'queued' WHERE import_id = @import_id AND attach <> '';

-- name: UnqueueImportAttach :exec
-- An apply isn't asked to try again: what a stopped run left queued waits.
UPDATE import_items SET attach = 'wanted' WHERE import_id = @import_id AND attach = 'queued';

-- name: SetImportItemAttach :exec
-- What asking a series' source again came to.
UPDATE import_items SET attach = @attach, result = @result, work_id = @work_id, source_id = @source_id, message = @message,
    unplaced = @unplaced, pending = @pending, pending_chapters = @pending_chapters, pending_until = @pending_until
WHERE import_id = @import_id AND idx = @idx;

-- name: AddImportClampedTimes :exec
-- Counts read times from the future that apply capped, for the report.
UPDATE imports SET summary = jsonb_set(summary, '{clamped_times}',
    to_jsonb(coalesce((summary->>'clamped_times')::int, 0) + @clamped::int))
WHERE id = @id;

-- name: AddImportDroppedDates :exec
-- Counts a list's exact dates that were left out, for the report.
UPDATE imports SET summary = jsonb_set(summary, '{dropped_dates}',
    to_jsonb(coalesce((summary->>'dropped_dates')::int, 0) + @dropped::int))
WHERE id = @id;

-- name: FinishImportApply :one
-- Ends an apply, unless the import was cancelled or deleted meanwhile.
UPDATE imports SET state = @state, message = @message, finished_at = now()
WHERE id = @id AND state = 'applying'
RETURNING *;

-- name: ImportHasItemsToApply :one
-- Whether an apply has anything left to go through (see ImportItemsToApply).
SELECT EXISTS (SELECT 1 FROM import_items WHERE import_id = $1 AND (attach = 'queued'
    OR (applied_at IS NULL AND result = '' AND outcome IN ('ready', 'in_library', 'source_missing'))));

-- name: CancelImport :one
UPDATE imports SET state = 'cancelled', message = 'cancelled', finished_at = now()
WHERE id = @id AND user_id = @user_id AND state IN ('previewing', 'applying')
RETURNING *;

-- name: ImportItemsToApply :many
-- The next series apply hasn't gone through yet, or whose source is to be
-- asked again, in file order: those in late, or those not in it.
SELECT * FROM import_items
WHERE import_id = @import_id AND (attach = 'queued'
        OR (applied_at IS NULL AND result = '' AND outcome IN ('ready', 'in_library', 'source_missing')))
    AND idx > @after AND (idx = ANY(@late::int[])) = @is_late::boolean
ORDER BY idx LIMIT @lim;

-- name: ImportApplyProgress :one
SELECT count(*) FILTER (WHERE applied_at IS NOT NULL AND attach <> 'queued')::int AS done,
    count(*) FILTER (WHERE applied_at IS NOT NULL OR (result = '' AND outcome IN ('ready', 'in_library', 'source_missing')))::int AS total
FROM import_items WHERE import_id = $1;

-- name: ImportHasPendingItems :one
-- Whether a preview still has items to match.
SELECT EXISTS (SELECT 1 FROM import_items WHERE import_id = $1 AND outcome = 'pending');

-- name: GetImportItem :one
SELECT * FROM import_items WHERE import_id = @import_id AND idx = @idx;

-- name: LockImportItem :one
-- An import's series with whose it is, locked while its chapters are placed.
SELECT sqlc.embed(import_items), imports.user_id, imports.created_at AS import_created_at
FROM import_items JOIN imports ON imports.id = import_items.import_id
WHERE import_items.import_id = @import_id AND import_items.idx = @idx
FOR UPDATE OF import_items;

-- name: FinishImportItem :exec
UPDATE import_items SET outcome = @outcome, result = @result, work_id = @work_id, entry_id = @entry_id, source_id = @source_id,
    message = @message, placed = @placed, unplaced = @unplaced, pending = @pending,
    pending_chapters = @pending_chapters, pending_until = @pending_until, added = @added,
    read_numbers = @read_numbers, read_marked = @read_marked, attach = @attach, applied_at = now(), chosen_at = NULL
WHERE import_id = @import_id AND idx = @idx;

-- name: SetImportItemPending :exec
UPDATE import_items SET placed = @placed, unplaced = @unplaced, pending = @pending,
    pending_chapters = @pending_chapters, pending_until = @pending_until, message = @message,
    read_numbers = @read_numbers, read_marked = @read_marked
WHERE import_id = @import_id AND idx = @idx;

-- name: SetImportItemAdded :exec
-- Written before the work is added, so an apply that is interrupted right
-- after still knows that it was the one.
UPDATE import_items SET added = true WHERE import_id = @import_id AND idx = @idx;

-- name: SetImportItemChoice :execrows
-- A series resolved by hand, or skipped: not once it was applied, nor
-- while its import runs. Nor when things aren't as they were when the choice
-- was checked: the series was chosen for otherwise, or the import was in
-- preview and a whole apply went by (or the other way round), so that nothing
-- would apply the entry chosen. Skipping needs no apply. An entry chosen
-- after the apply is marked until it is applied or refused (chosen_at).
UPDATE import_items SET outcome = @outcome, result = @result, work_id = @work_id, entry_id = @entry_id, source_id = @source_id,
    source_state = @source_state, message = @message,
    chosen_at = CASE WHEN @result = '' AND NOT @was_preview::boolean THEN now() END
WHERE import_id = @import_id AND idx = @idx AND result NOT IN ('applied', 'already_imported')
  AND import_items.outcome = @was_outcome AND import_items.result = @was_result AND import_items.entry_id = @was_entry_id
  -- Locked, so that a choice and the start of an apply go one after the
  -- other: the apply sees the choice, or the choice sees the apply.
  AND EXISTS (SELECT 1 FROM imports WHERE imports.id = import_items.import_id AND imports.state NOT IN ('previewing', 'applying')
      AND (@result = 'skipped' OR (imports.state = 'preview') = @was_preview::boolean) FOR SHARE);

-- name: RestoreImportItem :exec
-- Takes back a choice that couldn't be applied: the series is as before,
-- unless it was applied or chosen otherwise meanwhile, or an apply has it.
UPDATE import_items SET outcome = @outcome, result = @result, work_id = @work_id, entry_id = @entry_id, source_id = @source_id,
    source_state = @source_state, message = @message, added = @added, applied_at = @applied_at, chosen_at = NULL
WHERE import_id = @import_id AND idx = @idx AND result = '' AND entry_id = @chosen
  AND EXISTS (SELECT 1 FROM imports WHERE imports.id = import_items.import_id AND imports.state NOT IN ('previewing', 'applying') FOR SHARE);

-- name: SkipStoppedChoices :execrows
-- Skips the series whose choice was recorded and not applied (see chosen_at;
-- its index holds just these). Not one a server is applying: it holds the
-- series' lock (HoldImportChoice), and gives it up by stopping. Nor one of an
-- import that applies, whose run takes it. A row that another transaction
-- changes meanwhile is looked at again, and is left if no longer matching.
UPDATE import_items SET result = 'skipped', message = @message, chosen_at = NULL
WHERE chosen_at IS NOT NULL AND result = ''
  AND NOT EXISTS (SELECT 1 FROM imports WHERE imports.id = import_items.import_id AND imports.state = 'applying')
  AND pg_try_advisory_xact_lock(hashtextextended('panelarr.import_choice:' || import_id::text || ':' || idx::text, 0));

-- name: HoldImportChoice :exec
SELECT pg_advisory_lock_shared(hashtextextended(
    'panelarr.import_choice:' || CAST(sqlc.arg(import_id)::uuid AS text) || ':' || CAST(sqlc.arg(idx)::int AS text), 0));

-- name: ReleaseImportChoice :exec
SELECT pg_advisory_unlock_shared(hashtextextended(
    'panelarr.import_choice:' || CAST(sqlc.arg(import_id)::uuid AS text) || ':' || CAST(sqlc.arg(idx)::int AS text), 0));

-- name: PlaceableImportItems :many
-- The applied items with reading for this work's chapters. Runs after every
-- chapter check, and items of lists wait without a deadline, so those count
-- only when there is a chapter to place something on: one they list, or one
-- up to read_through they haven't marked yet (or, applied before
-- read_numbers existed, any).
SELECT i.import_id, i.idx, false AS stale FROM import_items i
WHERE i.work_id = @work_id::uuid AND i.pending > 0 AND i.list IS NULL
UNION ALL
SELECT i.import_id, i.idx, false FROM import_items i
WHERE i.work_id = @work_id::uuid AND i.list IS NOT NULL AND i.result IN ('applied', 'already_imported')
  AND ((i.read_numbers IS NULL AND EXISTS (SELECT 1 FROM chapters c WHERE c.work_id = i.work_id AND c.number IS NOT NULL))
    OR (i.pending > 0 AND EXISTS (
        SELECT 1 FROM jsonb_array_elements(i.pending_chapters) p
        JOIN chapters c ON c.work_id = i.work_id AND c.number = (p ->> 'number')::float8))
    OR EXISTS (
        SELECT c.number FROM chapters c WHERE c.work_id = i.work_id AND c.number <= (i.list ->> 'read_through')::float8
        EXCEPT SELECT unnest(i.read_numbers)))
UNION ALL
-- Given up (their deadline is kept, with nothing pending; the chapters stay
-- for good), and either the work has one of those chapters after all, by
-- number or by the key of the series' own source (as ChaptersBySourceKey),
-- or its message is out of date (stale): it blames a resting source
-- (rested_note) though every attached series was listed without an error, or
-- says that nothing is listed (unlisted_note) though the work has chapters.
SELECT g.import_id, g.idx, g.stale FROM (
    SELECT i.import_id, i.idx,
        ((position(@rested_note::text IN i.message) > 0 AND NOT EXISTS (
                SELECT 1 FROM source_series ss
                WHERE ss.work_id = @work_id::uuid AND ss.state = 'attached' AND (ss.listed_at IS NULL OR ss.check_error <> '')))
            OR (position(@unlisted_note::text IN i.message) > 0 AND EXISTS (
                SELECT 1 FROM chapters c WHERE c.work_id = @work_id::uuid)))::boolean AS stale,
        EXISTS (
            SELECT 1 FROM jsonb_array_elements(i.pending_chapters) p
            WHERE (p ->> 'number')::float8 IN (
                    SELECT c.number FROM chapters c WHERE c.work_id = @work_id::uuid AND c.number IS NOT NULL)
                OR (i.source_id, i.series_key, p ->> 'key') IN (
                    SELECT ss.source_id, ss.key, sc.key FROM source_series ss
                    JOIN source_chapters sc ON sc.source_series_id = ss.id
                    WHERE ss.work_id = @work_id::uuid AND ss.state = 'attached' AND sc.chapter_id IS NOT NULL)) AS found
    FROM import_items i
    WHERE i.work_id = @work_id::uuid AND i.pending = 0 AND i.pending_until IS NOT NULL AND i.list IS NULL
) g
WHERE g.found OR g.stale
ORDER BY import_id, idx;

-- name: WorkHasChapters :one
SELECT EXISTS (SELECT 1 FROM chapters WHERE work_id = $1);

-- name: PendingImportItemsOfImport :many
-- Series of a backup with waiting chapters: as long as there is one, a live
-- import.pending exists (see LockImportLook). Lists have no deadline: a
-- chapter check places what they wait for. Nothing comes for a deleted work.
SELECT idx, work_id, pending_until FROM import_items
WHERE import_id = $1 AND pending > 0 AND list IS NULL AND work_id IS NOT NULL ORDER BY idx;

-- name: ImportsWithoutLook :many
-- The imports with such a series and no live import.pending.
SELECT i.id, i.user_id FROM imports i
WHERE i.id IN (SELECT import_id FROM import_items WHERE pending > 0 AND list IS NULL AND work_id IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM tasks t WHERE t.dedupe_key = 'import.pending.' || i.id::text AND t.state IN ('queued', 'running'))
ORDER BY i.created_at, i.id;

-- name: LockImportLook :exec
-- Taken by whoever makes a series of the import wait, before queueing
-- import.pending, and by an import.pending that ends, before it looks a last
-- time: one of them sees the other. The last lock of its transaction but for
-- the task.
SELECT pg_advisory_xact_lock(hashtextextended('panelarr.import_look:' || CAST(sqlc.arg(import_id)::uuid AS text), 0));

-- name: ImportWaiting :one
-- The reading of an import that still waits for chapters: listed ones, and
-- items read up to a chapter above the highest known one. works_gone counts
-- the items of these whose work was deleted.
SELECT count(*)::int AS series, coalesce(sum(i.pending), 0)::int AS chapters,
    (count(*) FILTER (WHERE i.short))::int AS read_through, (count(*) FILTER (WHERE i.work_id IS NULL))::int AS works_gone
FROM (
    SELECT work_id, pending, coalesce((list ->> 'read_through')::float8
        > coalesce((SELECT max(number) FROM chapters WHERE chapters.work_id = import_items.work_id), -1), false) AS short
    FROM import_items WHERE import_id = $1 AND result IN ('applied', 'already_imported')
) i
WHERE i.pending > 0 OR i.short;

-- name: ShareWork :one
-- Keeps a work and its list of chapters as they are until the transaction
-- ends: rebuilding the chapters (LockWork) and deleting the work wait.
-- Taken before the import's item, as deleting a work locks them in that
-- order.
SELECT id FROM works WHERE id = $1 FOR KEY SHARE;

-- name: LockReading :exec
-- Serialises changes to many of a user's chapters of one work (marking
-- them, placing imported reading), which would otherwise lock the same
-- rows in different orders.
SELECT pg_advisory_xact_lock(hashtextextended('panelarr.reading:' || CAST(sqlc.arg(user_id)::uuid AS text)
    || ':' || CAST(sqlc.arg(work_id)::uuid AS text), 0));

-- name: ReadingOrder :many
-- A work's chapters in reading order, as the chapter list has them.
SELECT id, number, available, created_at FROM chapters WHERE work_id = $1 ORDER BY number NULLS LAST, created_at, id;

-- name: NumbersReadByOtherItems :many
-- The chapter numbers the user's other items of lists marked read on this
-- work: one of them without progress now was marked unread by the user.
SELECT DISTINCT unnest(import_items.read_numbers)::float8 AS number
FROM import_items JOIN imports ON imports.id = import_items.import_id
WHERE import_items.work_id = @work_id::uuid AND import_items.list IS NOT NULL AND imports.user_id = @user_id
  AND (import_items.import_id, import_items.idx) <> (@import_id::uuid, @idx::int);

-- name: ImportListProgress :execrows
-- A list's reading. Undated reading has the time 'epoch', which is older
-- than any other: it never moves a page or time. As with a backup, a read
-- chapter stays read and a newer page or time is kept. A chapter the user
-- opened after they made the import (since) isn't marked read.
INSERT INTO progress (user_id, chapter_id, work_id, page, completed, updated_at)
SELECT @user_id, c.id, c.work_id, x.page, x.completed, x.read_at
FROM (SELECT unnest(@chapter_ids::uuid[]) AS chapter_id, unnest(@pages::int[]) AS page,
             unnest(@completed::boolean[]) AS completed, unnest(@read_at::timestamptz[]) AS read_at) AS x
JOIN chapters c ON c.id = x.chapter_id
ORDER BY c.id
ON CONFLICT (user_id, chapter_id) DO UPDATE SET
    completed  = progress.completed OR EXCLUDED.completed,
    page       = CASE WHEN EXCLUDED.updated_at > progress.updated_at AND NOT progress.completed
                      THEN EXCLUDED.page ELSE progress.page END,
    updated_at = GREATEST(progress.updated_at, EXCLUDED.updated_at)
WHERE (EXCLUDED.completed AND NOT progress.completed AND progress.updated_at <= @since)
   OR EXCLUDED.updated_at > progress.updated_at;

-- name: ImportListProgressAgain :execrows
-- The same for chapters an earlier list marked read. It never marks one
-- read again: without progress, or unread, the user marked it so since.
-- Only a newer page or time is taken.
UPDATE progress SET
    page       = CASE WHEN NOT progress.completed THEN x.page ELSE progress.page END,
    updated_at = x.read_at
FROM (SELECT unnest(@chapter_ids::uuid[]) AS chapter_id, unnest(@pages::int[]) AS page,
             unnest(@read_at::timestamptz[]) AS read_at) AS x
WHERE progress.user_id = @user_id AND progress.chapter_id = x.chapter_id AND x.read_at > progress.updated_at;

-- name: ChaptersBySourceKey :many
-- A work's chapters by the keys of one attached series' chapters.
SELECT sc.key, sc.chapter_id::uuid AS chapter_id
FROM source_chapters sc JOIN source_series ss ON ss.id = sc.source_series_id
WHERE ss.work_id = @work_id AND ss.source_id = @source_id AND ss.key = @series_key AND ss.state = 'attached'
  AND sc.key = ANY(@keys::text[]) AND sc.chapter_id IS NOT NULL;

-- name: ChapterNumbers :many
SELECT id, number::float8 AS number FROM chapters WHERE work_id = $1 AND number IS NOT NULL;

-- name: ImportProgress :execrows
-- Imported reading never loses newer reading: a read chapter stays read,
-- a page or time newer in Panelarr is kept, and the original times are
-- kept (History shows them). A row it doesn't change isn't written.
INSERT INTO progress (user_id, chapter_id, work_id, page, completed, updated_at)
SELECT @user_id, c.id, c.work_id, x.page, x.completed, x.read_at
FROM (SELECT unnest(@chapter_ids::uuid[]) AS chapter_id, unnest(@pages::int[]) AS page,
             unnest(@completed::boolean[]) AS completed, unnest(@read_at::timestamptz[]) AS read_at) AS x
JOIN chapters c ON c.id = x.chapter_id
ON CONFLICT (user_id, chapter_id) DO UPDATE SET
    completed  = progress.completed OR EXCLUDED.completed,
    page       = CASE WHEN EXCLUDED.updated_at > progress.updated_at AND NOT progress.completed
                      THEN EXCLUDED.page ELSE progress.page END,
    updated_at = GREATEST(progress.updated_at, EXCLUDED.updated_at)
WHERE (EXCLUDED.completed AND NOT progress.completed) OR EXCLUDED.updated_at > progress.updated_at;

-- name: ImportUndatedProgress :execrows
-- Imported reading the backup has no time for (it gets the upload's): it
-- may add a missing row, and mark an existing one read, but never moves
-- the page or time of reading done in Panelarr.
INSERT INTO progress (user_id, chapter_id, work_id, page, completed, updated_at)
SELECT @user_id, c.id, c.work_id, x.page, x.completed, x.read_at
FROM (SELECT unnest(@chapter_ids::uuid[]) AS chapter_id, unnest(@pages::int[]) AS page,
             unnest(@completed::boolean[]) AS completed, unnest(@read_at::timestamptz[]) AS read_at) AS x
JOIN chapters c ON c.id = x.chapter_id
ON CONFLICT (user_id, chapter_id) DO UPDATE SET completed = true
WHERE EXCLUDED.completed AND NOT progress.completed;

-- name: ImportBookmarks :execrows
-- Bookmarks an import adds; existing ones (and their times) stay.
INSERT INTO bookmarks (user_id, chapter_id, work_id, created_at)
SELECT @user_id, c.id, c.work_id, x.created_at
FROM (SELECT unnest(@chapter_ids::uuid[]) AS chapter_id, unnest(@created_at::timestamptz[]) AS created_at) AS x
JOIN chapters c ON c.id = x.chapter_id
ON CONFLICT (user_id, chapter_id) DO NOTHING;

-- name: CreateListImport :one
-- A list, as an open draft or (uploaded whole) previewing. No row when the
-- user has an open draft already; a second running import still violates
-- imports_running_key.
INSERT INTO imports (user_id, format, name, file_sha256, state, summary, origin)
VALUES (@user_id, 'list', @name, @file_sha256, @state, @summary, @origin)
ON CONFLICT (user_id) WHERE state = 'draft' DO NOTHING
RETURNING *;

-- name: GetImportDraft :one
SELECT * FROM imports WHERE user_id = $1 AND state = 'draft';

-- name: LockImport :one
-- Adding to a draft and starting its preview take this lock, so items
-- never arrive once matching started.
SELECT * FROM imports WHERE id = @id AND user_id = @user_id FOR UPDATE;

-- name: StartListPreview :one
-- A new run: it counts a source's failed reads anew.
UPDATE imports SET state = 'previewing', message = '', finished_at = NULL, summary = summary - 'source_streaks'
WHERE id = @id
RETURNING *;

-- name: ResetImportItems :execrows
-- Items to match again: only those nothing was decided for. With
-- unanswered, needs_choice takes those with one of these messages only.
UPDATE import_items SET outcome = 'pending', message = '', candidates = '[]'
WHERE import_id = @import_id AND result = '' AND outcome = ANY(@outcomes::text[])
    AND (outcome <> 'needs_choice' OR sqlc.narg(unanswered)::text[] IS NULL OR message = ANY(sqlc.narg(unanswered)::text[]));

-- name: LibraryEntriesOf :many
-- Which of some catalogue entries have a work in the user's library. A work
-- that waits to be joined with an entry's work counts too: its own entry was
-- merged into that one. Works an admin keeps apart don't wait.
SELECT w.meta_entry_id::text AS meta_entry_id FROM library_entries l JOIN works w ON w.id = l.work_id
WHERE l.user_id = @user_id AND w.meta_entry_id = ANY(@entry_ids::text[])
UNION
SELECT o.meta_entry_id::text FROM work_joins j
JOIN works o ON o.id IN (j.kept_work_id, j.joined_work_id)
JOIN library_entries l ON l.work_id IN (j.kept_work_id, j.joined_work_id) AND l.work_id <> o.id
WHERE j.state IN ('found', 'asked') AND l.user_id = @user_id AND o.meta_entry_id = ANY(@entry_ids::text[]);

-- name: LibraryWorkWaitingToJoin :one
-- The work in the user's library that waits to be joined with a work.
SELECT l.work_id FROM work_joins j
JOIN library_entries l ON l.work_id IN (j.kept_work_id, j.joined_work_id) AND l.work_id <> @work_id::uuid
WHERE j.state IN ('found', 'asked') AND @work_id::uuid IN (j.kept_work_id, j.joined_work_id) AND l.user_id = @user_id
ORDER BY l.added_at, l.work_id LIMIT 1;

-- name: SetImportSummary :exec
UPDATE imports SET summary = @summary WHERE id = @id;

-- name: ImportListRefs :many
-- The items of a list that have one of the refs.
SELECT ref, idx, coalesce((list->'counts'->>'chapters')::int, 0)::int AS chapters
FROM import_items WHERE import_id = @import_id AND ref <> '' AND ref = ANY(@refs::text[]);

-- name: UpsertImportListItem :exec
-- An item of a draft: new at its idx, or replacing the one there.
INSERT INTO import_items (import_id, idx, ref, title, author, source_compat_id, series_key, added_at, categories, chapters, chapters_read, bookmarks, list)
VALUES (@import_id, @idx, @ref, @title, @author, '', '', @added_at, @categories, @chapters, @chapters_read, @bookmarks, @list)
ON CONFLICT (import_id, idx) DO UPDATE SET
    title = EXCLUDED.title, author = EXCLUDED.author, added_at = EXCLUDED.added_at, categories = EXCLUDED.categories,
    chapters = EXCLUDED.chapters, chapters_read = EXCLUDED.chapters_read, bookmarks = EXCLUDED.bookmarks, list = EXCLUDED.list;

-- name: ImportListTotals :one
-- What a list holds.
SELECT count(*)::int AS items, count(*) FILTER (WHERE outcome = 'pending')::int AS pending,
    coalesce(max(idx), -1)::int AS last_idx,
    coalesce(sum(chapters_read), 0)::int AS chapters_read, coalesce(sum(bookmarks), 0)::int AS bookmarks,
    coalesce(sum((list->'counts'->>'chapters')::int), 0)::int AS chapters,
    coalesce(sum((list->'counts'->>'in_progress')::int), 0)::int AS in_progress,
    coalesce(sum((list->'counts'->>'dated')::int), 0)::int AS dated,
    count(*) FILTER (WHERE list->'read_through' IS NOT NULL)::int AS with_read_through,
    count(*) FILTER (WHERE cardinality(categories) > 0)::int AS with_categories
FROM import_items WHERE import_id = $1;

-- name: ImportListCategories :many
-- The categories of a list's items with how many items each has.
SELECT c.name::text AS name, count(*)::int AS series
FROM import_items i, unnest(i.categories) AS c(name)
WHERE i.import_id = $1 GROUP BY c.name ORDER BY series DESC, c.name;
