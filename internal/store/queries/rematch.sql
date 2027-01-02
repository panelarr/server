-- name: DatabaseNow :one
SELECT now()::timestamptz;

-- name: FailedMatches :many
-- Works whose matching failed at one of the sources: none with a series
-- attached there, and none that a match task already waits or runs for.
-- Longest ago first.
SELECT m.work_id, m.source_id FROM work_source_matches m
WHERE m.status = 'failed' AND m.source_id = ANY(@source_ids::text[])
    AND NOT EXISTS (SELECT 1 FROM source_series s
        WHERE s.work_id = m.work_id AND s.source_id = m.source_id AND s.state = 'attached')
    AND NOT EXISTS (SELECT 1 FROM tasks t
        WHERE t.dedupe_key <> '' AND t.state IN ('queued', 'running')
            AND t.dedupe_key = 'match:' || m.work_id || ':' || m.source_id)
ORDER BY m.checked_at, m.work_id, m.source_id;

-- name: CountFailedMatches :many
-- The works of FailedMatches, counted per source.
SELECT m.source_id, count(*) AS n FROM work_source_matches m
WHERE m.status = 'failed' AND m.source_id = ANY(@source_ids::text[])
    AND NOT EXISTS (SELECT 1 FROM source_series s
        WHERE s.work_id = m.work_id AND s.source_id = m.source_id AND s.state = 'attached')
    AND NOT EXISTS (SELECT 1 FROM tasks t
        WHERE t.dedupe_key <> '' AND t.state IN ('queued', 'running')
            AND t.dedupe_key = 'match:' || m.work_id || ':' || m.source_id)
GROUP BY m.source_id ORDER BY m.source_id;

-- name: CountWaitingMatches :one
-- Failed works at the sources whose match task waits or runs already, other
-- than for the run named @retry.
SELECT count(*) FROM work_source_matches m
WHERE m.status = 'failed' AND m.source_id = ANY(@source_ids::text[])
    AND EXISTS (SELECT 1 FROM tasks t
        WHERE t.dedupe_key <> '' AND t.state IN ('queued', 'running')
            AND t.dedupe_key = 'match:' || m.work_id || ':' || m.source_id
            AND t.payload->>'retry' IS DISTINCT FROM @retry::text);

-- name: RetryState :one
-- How a work stands on a source, for a task that asks it again.
SELECT m.status, EXISTS (SELECT 1 FROM source_series s
        WHERE s.work_id = m.work_id AND s.source_id = m.source_id AND s.state = 'attached') AS attached
FROM work_source_matches m WHERE m.work_id = @work_id AND m.source_id = @source_id;

-- name: FailRetriedMatch :exec
-- A failure of asking again, unless the work was matched meanwhile.
UPDATE work_source_matches SET status = 'failed', message = @message, queries = @queries, checked_at = now()
WHERE work_id = @work_id AND source_id = @source_id AND status IN ('failed', 'pending');

-- name: RetriedTasks :many
-- The match tasks a run of asking again queued, counted by how they stand.
SELECT (payload->>'source_id')::text AS source_id, state,
    coalesce(result->>'status', '')::text AS outcome, count(*) AS n
FROM tasks WHERE kind = 'match.source' AND payload->>'retry' = @retry::text
GROUP BY 1, 2, 3;

-- name: AdoptRetriedTasks :many
-- The searches that earlier runs left queued or running at the sources, which
-- the run named @retry takes over. Locked in the order a join locks tasks.
UPDATE tasks SET payload = payload || jsonb_build_object('retry', @retry::text)
WHERE id IN (
    SELECT t.id FROM tasks t
    WHERE t.kind = 'match.source' AND t.state IN ('queued', 'running') AND t.payload ? 'retry'
        AND t.payload->>'source_id' = ANY(@source_ids::text[])
    ORDER BY t.id FOR NO KEY UPDATE)
RETURNING (payload->>'source_id')::text AS source_id;

-- name: LockRetriedTasks :many
-- A run's queued tasks, locked before CancelRetriedTasks looks at their works,
-- in the order a join locks tasks.
SELECT id FROM tasks
WHERE kind = 'match.source' AND state = 'queued' AND payload->>'retry' = @retry::text
ORDER BY id FOR NO KEY UPDATE;

-- name: CancelRetriedTasks :exec
-- Of the tasks LockRetriedTasks returned, not those of "pending" works:
-- somebody asked to match those again and joins the task, which is theirs too
-- now. It has to be a statement of its own, after the lock: a single UPDATE
-- would look at the works as they were when it began, and cancel a task that
-- was asked for while it worked its way there.
UPDATE tasks SET state = 'cancelled', finished_at = now(), updated_at = now()
WHERE id = ANY(@ids::uuid[])
    AND NOT EXISTS (SELECT 1 FROM work_source_matches m WHERE m.status = 'pending'
        AND m.work_id = (payload->>'work_id')::uuid AND m.source_id = payload->>'source_id');
