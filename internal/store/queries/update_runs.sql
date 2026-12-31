-- name: LockUpdateRuns :exec
-- Whoever starts, cancels or settles runs holds this to the end of the
-- transaction, so none of them sees another's half.
SELECT pg_advisory_xact_lock(hashtextextended('panelarr.update_runs', 0));

-- name: SettleUpdateItems :many
-- Brings the items in line with their checks, and returns the runs of those
-- that changed. rest_keys and rest_asked are the sources whose checks rest
-- (as in ClaimCandidates). An item of a cancelled run is over once its check
-- isn't running, whoever else still waits for that check; only one that was
-- cut off while it ran ('no_retry') goes on. A failed item is looked at too:
-- its task may be queued again. A run for everyone doesn't show that a person
-- counts on the same check: a line that waits stays so when they ask for it,
-- and none started before the run. In a finished run a queued check waits: the
-- run would have stayed open for any other, but a restart forgets the rests.
-- Only the items that change are locked, so that a look at runs that stand
-- still writes nothing. Items that a check is writing to at this moment are
-- left for the next time.
WITH now AS (
    SELECT i.run_id, i.series_id, t.finished_at,
        CASE WHEN t.started_at IS NOT NULL THEN greatest(t.started_at, r.started_at) END AS started_at,
        n.state, n.error,
        CASE WHEN i.checked THEN i.new_chapters
             WHEN t.state = 'succeeded' THEN coalesce((t.result ->> 'new_chapters')::integer, 0) ELSE 0 END AS new_chapters
    FROM update_run_items i JOIN update_runs r ON r.id = i.run_id LEFT JOIN tasks t ON t.id = i.task_id
    CROSS JOIN LATERAL (SELECT
        CASE WHEN i.checked THEN 'done'
             WHEN t.id IS NULL THEN CASE WHEN i.state = 'failed' THEN 'failed' ELSE 'skipped' END
             WHEN t.state = 'running' THEN 'checking'
             WHEN t.state = 'succeeded' THEN CASE WHEN t.result ? 'new_chapters' THEN 'done' ELSE 'skipped' END
             WHEN t.state <> 'queued' THEN t.state
             WHEN r.state = 'cancelled' AND t.payload ? 'no_retry' THEN 'checking'
             WHEN r.state = 'cancelled' THEN CASE WHEN i.state IN ('checking', 'failed') THEN 'failed' ELSE 'cancelled' END
             WHEN r.state = 'finished' THEN 'waiting'
             WHEN EXISTS (
                SELECT 1 FROM (SELECT unnest(@rest_keys::text[]) AS limit_key, unnest(@rest_asked::timestamptz[]) AS asked) AS rests
                WHERE rests.limit_key = t.limit_key AND (r.user_id IS NULL OR t.priority <= 0 OR t.updated_at <= rests.asked)) THEN 'waiting'
             ELSE 'queued' END AS state,
        CASE WHEN i.checked OR t.state IN ('running', 'cancelled') THEN ''
             WHEN t.state = 'succeeded' THEN coalesce(t.result ->> 'skipped', '')
             WHEN t.id IS NULL THEN i.error ELSE t.last_error END AS error) AS n
    WHERE i.state IN ('queued', 'checking', 'waiting', 'failed') AND (n.state <> i.state OR n.error <> i.error)
    FOR UPDATE OF i SKIP LOCKED
)
UPDATE update_run_items i SET state = now.state, new_chapters = now.new_chapters, error = now.error,
    started_at = CASE WHEN now.state IN ('checking', 'done', 'failed') THEN coalesce(now.started_at, i.started_at) ELSE i.started_at END,
    finished_at = CASE WHEN now.state IN ('done', 'failed', 'skipped', 'cancelled') THEN coalesce(now.finished_at, clock_timestamp()) END
FROM now WHERE i.run_id = now.run_id AND i.series_id = now.series_id
RETURNING i.run_id;

-- name: CountUpdateRuns :many
-- Counts the items of these runs again and ends the runs with nothing left to
-- do. What waits for a source that keeps failing doesn't hold a run open.
-- Going runs without an open item are included: those items may have gone with
-- their work.
UPDATE update_runs r SET queued = c.queued, checking = c.checking, waiting = c.waiting, done = c.done, failed = c.failed,
    skipped = c.skipped, cancelled = c.cancelled, new_chapters = c.new_chapters,
    state = CASE WHEN r.state = 'running' AND c.queued + c.checking = 0 THEN 'finished' ELSE r.state END,
    finished_at = CASE WHEN r.state = 'running' AND c.queued + c.checking = 0 THEN clock_timestamp() ELSE r.finished_at END
FROM update_runs o CROSS JOIN LATERAL (
    SELECT count(*) FILTER (WHERE i.state = 'queued') AS queued, count(*) FILTER (WHERE i.state = 'checking') AS checking,
        count(*) FILTER (WHERE i.state = 'waiting') AS waiting, count(*) FILTER (WHERE i.state = 'done') AS done,
        count(*) FILTER (WHERE i.state = 'failed') AS failed, count(*) FILTER (WHERE i.state = 'skipped') AS skipped,
        count(*) FILTER (WHERE i.state = 'cancelled') AS cancelled, coalesce(sum(i.new_chapters), 0) AS new_chapters
    FROM update_run_items i WHERE i.run_id = o.id) c
WHERE r.id = o.id AND (o.id = ANY(@ids::uuid[]) OR (o.state = 'running' AND NOT EXISTS (
    SELECT 1 FROM update_run_items i WHERE i.run_id = o.id AND i.state IN ('queued', 'checking'))))
RETURNING r.*;

-- name: RecordUpdateResult :exec
-- What a check found, in the transaction that stores it.
UPDATE update_run_items SET checked = true, new_chapters = @new_chapters
WHERE task_id = @task_id AND NOT checked AND state IN ('queued', 'checking', 'waiting', 'failed');

-- name: GetUpdateRun :one
SELECT * FROM update_runs WHERE id = $1;

-- name: ActiveUpdateRun :one
-- The run going on for a user, or for everyone (null).
SELECT * FROM update_runs WHERE state = 'running' AND user_id IS NOT DISTINCT FROM sqlc.narg(user_id)::uuid;

-- name: LastUpdateRuns :many
-- The latest run for everyone of each kind, also one that was skipped or
-- cancelled: the schedule counts from it.
SELECT DISTINCT ON (kind) * FROM update_runs WHERE user_id IS NULL ORDER BY kind, started_at DESC, id DESC;

-- name: ListUpdateRuns :many
-- A user's own runs and, with everyone, those for everyone; newest first.
SELECT sqlc.embed(update_runs), coalesce(users.username, '')::text AS started_by_name
FROM update_runs LEFT JOIN users ON users.id = update_runs.started_by
WHERE ((@own::boolean AND update_runs.user_id = @user_id) OR (@everyone::boolean AND update_runs.user_id IS NULL))
  AND (sqlc.narg(before)::timestamptz IS NULL
       OR (update_runs.started_at, update_runs.id) < (sqlc.narg(before)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY update_runs.started_at DESC, update_runs.id DESC
LIMIT @lim;

-- name: ListUpdateRunItems :many
-- A run's items by title; with only_works, those of these works.
SELECT sqlc.embed(i), s.source_id, coalesce(sources.name, '')::text AS source_name, w.id AS work_id, w.title AS work_title,
    w.sort_title, w.cover_url
FROM update_run_items i
JOIN source_series s ON s.id = i.series_id
JOIN works w ON w.id = s.work_id
LEFT JOIN sources ON sources.id = s.source_id
WHERE i.run_id = @run_id
  AND (sqlc.narg(state)::text IS NULL OR i.state = sqlc.narg(state))
  AND (NOT @only_works::boolean OR w.id = ANY(@work_ids::uuid[]))
  AND (sqlc.narg(after_title)::text IS NULL OR (w.sort_title, i.series_id) > (sqlc.narg(after_title)::text, sqlc.narg(after_id)::uuid))
ORDER BY w.sort_title, i.series_id
LIMIT @lim;

-- name: PruneUpdateRunItems :execrows
-- The counts of their runs stay as they were last.
DELETE FROM update_run_items USING update_runs
WHERE update_runs.id = update_run_items.run_id AND update_runs.state <> 'running' AND update_runs.finished_at < @before::timestamptz;

-- name: PruneUpdateRuns :execrows
DELETE FROM update_runs WHERE state <> 'running' AND finished_at < @before::timestamptz;
