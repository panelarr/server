-- name: InsertTask :one
-- Returns no row when a live task with the same dedupe key exists.
INSERT INTO tasks (kind, payload, dedupe_key, limit_key, priority, max_attempts, run_after, created_by)
VALUES (@kind, @payload, @dedupe_key, @limit_key, @priority, @max_attempts, @run_after, @created_by)
ON CONFLICT (dedupe_key) WHERE dedupe_key <> '' AND state IN ('queued', 'running') DO NOTHING
RETURNING *;

-- name: GetLiveTaskByDedupeKey :one
SELECT * FROM tasks WHERE dedupe_key = $1 AND state IN ('queued', 'running');

-- name: ReleaseTaskKey :exec
-- Frees a task's dedupe key for the next request, before the task has ended.
UPDATE tasks SET dedupe_key = '' WHERE id = @id;

-- name: GetTask :one
SELECT * FROM tasks WHERE id = $1;

-- name: ClaimCandidates :many
-- Due tasks of the given kinds, best first, locked for this transaction;
-- the caller picks the ones its limits allow and marks them running. Keys
-- at their limit are left out here: their waiting tasks, however many,
-- must not fill the batch and hide everyone else's. So are the tasks of
-- work that rests (a kind at a key), except what a person asked for after
-- the failure that is known.
SELECT * FROM tasks
WHERE state = 'queued' AND run_after <= now() AND kind = ANY(@kinds::text[])
    AND limit_key <> ALL(coalesce(@full_keys::text[], '{}'))
    AND NOT EXISTS (
        SELECT 1 FROM (SELECT unnest(@rest_kinds::text[]) AS kind, unnest(@rest_keys::text[]) AS limit_key,
                              unnest(@rest_asked::timestamptz[]) AS asked) AS rests
        WHERE rests.kind = tasks.kind AND rests.limit_key = tasks.limit_key
            AND (tasks.priority <= 0 OR tasks.updated_at <= rests.asked))
ORDER BY priority DESC, run_after, created_at
LIMIT @lim
FOR UPDATE SKIP LOCKED;

-- name: FirstOfEachSource :many
-- The first few due tasks of a kind at each limit key and priority, in the
-- order of ClaimCandidates and with the same ones left out, for the keys to
-- take turns. Left out as well is a task behind an older one of its key and
-- priority that is of another of the claim's kinds and not among the candidates
-- the caller has (seen): it would pass that one. It reads and sorts every due
-- task of the kind once, by the bytes of the key, as comparing by a language's
-- rules takes longer. Like the other queries of a claim it waits for no lock,
-- so it may lock in any order: a task that is locked or taken meanwhile is
-- missing from the answer.
WITH others AS MATERIALIZED (
    SELECT o.priority, o.limit_key, min(ARRAY[o.run_after, o.created_at]) AS oldest
    FROM tasks o
    WHERE o.state = 'queued' AND o.run_after <= now() AND o.kind = ANY(@other_kinds::text[]) AND o.priority = ANY(@priorities::integer[])
        AND o.limit_key <> '' AND o.id <> ALL(@seen::uuid[])
        AND NOT EXISTS (
            SELECT 1 FROM (SELECT unnest(@rest_kinds::text[]) AS kind, unnest(@rest_keys::text[]) AS limit_key,
                                  unnest(@rest_asked::timestamptz[]) AS asked) AS rests
            WHERE rests.kind = o.kind AND rests.limit_key = o.limit_key
                AND (o.priority <= 0 OR o.updated_at <= rests.asked))
    GROUP BY o.priority, o.limit_key)
SELECT * FROM tasks
WHERE id = ANY(ARRAY(
        SELECT ranked.id FROM (
            SELECT t.id, row_number() OVER (PARTITION BY t.priority, t.limit_key COLLATE "C" ORDER BY t.run_after, t.created_at) AS place
            FROM tasks t
            WHERE t.state = 'queued' AND t.run_after <= now() AND t.kind = @kind AND t.priority = ANY(@priorities::integer[])
                AND t.limit_key <> ALL(coalesce(@full_keys::text[], '{}'))
                AND NOT EXISTS (
                    SELECT 1 FROM (SELECT unnest(@rest_kinds::text[]) AS kind, unnest(@rest_keys::text[]) AS limit_key,
                                          unnest(@rest_asked::timestamptz[]) AS asked) AS rests
                    WHERE rests.kind = t.kind AND rests.limit_key = t.limit_key
                        AND (t.priority <= 0 OR t.updated_at <= rests.asked))
                AND NOT EXISTS (
                    SELECT 1 FROM others
                    WHERE others.priority = t.priority AND others.limit_key = t.limit_key
                        AND others.oldest < ARRAY[t.run_after, t.created_at])) AS ranked
        WHERE ranked.place <= @each::bigint))
    AND state = 'queued' AND run_after <= now()
ORDER BY priority DESC, run_after, created_at
FOR UPDATE SKIP LOCKED;

-- name: TryCandidate :one
-- The task that tries whether a source at rest answers again: any waiting one
-- that hasn't failed, or any of those that have when all did. Not the first
-- in the queue: that may be one of a few that always fail at a source that is
-- fine, and they would take every try. What a person asked for since the
-- latest failure is ClaimCandidates' to take.
SELECT * FROM tasks
WHERE state = 'queued' AND run_after <= now() AND kind = @kind AND limit_key = @limit_key
    AND (priority <= 0 OR updated_at <= @asked)
ORDER BY last_error <> '', random()
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- name: AnyTryCandidate :one
-- TryCandidate for a source with no slot free: nothing can start, so the
-- first one found stands in line for a slot and the rest aren't read.
SELECT * FROM tasks
WHERE state = 'queued' AND run_after <= now() AND kind = @kind AND limit_key = @limit_key
    AND (priority <= 0 OR updated_at <= @asked)
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- name: StartTask :one
-- Leases are written and compared by the database's clock, so that of the
-- machine running the task doesn't matter.
UPDATE tasks SET state = 'running', attempts = attempts + 1,
    lease_until = now() + make_interval(secs => @lease_seconds::float8), started_at = now(), updated_at = now(),
    -- This run starts after whatever asked for one more (RunTaskAgain).
    payload = payload - 'again'
WHERE id = @id
RETURNING *;

-- name: ExtendTaskLease :exec
UPDATE tasks SET lease_until = now() + make_interval(secs => @lease_seconds::float8)
WHERE id = @id AND state = 'running';

-- name: SetTaskProgress :exec
UPDATE tasks SET progress = @progress, updated_at = now() WHERE id = @id AND state = 'running';

-- name: FinishTask :one
-- A task asked to run again meanwhile (RunTaskAgain) goes back to the
-- queue instead, due now with fresh attempts, unless it was cancelled. It
-- is one statement, so a request can't fall between the two.
UPDATE tasks SET
    state = CASE WHEN payload ? 'again' AND @state::text <> 'cancelled' THEN 'queued' ELSE @state::text END,
    attempts = CASE WHEN payload ? 'again' AND @state::text <> 'cancelled' THEN 0 ELSE attempts END,
    run_after = CASE WHEN payload ? 'again' AND @state::text <> 'cancelled' THEN now() ELSE run_after END,
    finished_at = CASE WHEN payload ? 'again' AND @state::text <> 'cancelled' THEN NULL ELSE now() END,
    -- Also kept by one that goes back, for the next run to add to.
    result = sqlc.narg(result)::jsonb,
    progress = CASE WHEN payload ? 'again' AND @state::text <> 'cancelled' THEN NULL ELSE progress END,
    payload = payload - 'again', last_error = @last_error, lease_until = NULL, updated_at = now()
WHERE id = @id
RETURNING *;

-- name: RetryTaskLater :one
-- Except a check whose run was cancelled while it ran ('no_retry'): it fails.
UPDATE tasks SET state = CASE WHEN payload ? 'no_retry' THEN 'failed' ELSE 'queued' END,
    finished_at = CASE WHEN payload ? 'no_retry' THEN now() END, last_error = @last_error, lease_until = NULL, progress = NULL, updated_at = now(),
    -- Asked for again while it ran: don't sit out the back-off.
    run_after = CASE WHEN payload ? 'again' THEN now() ELSE @run_after::timestamptz END,
    payload = payload - 'again'
WHERE id = @id
RETURNING *;

-- name: WaitTask :one
-- Back to the queue to wait until the source answers again, behind what waits
-- there already and without counting the attempt: a task whose attempt just
-- failed, or one that failed for good shortly before. It waits as background
-- work, unless it was asked for again while it ran. With 'no_retry' it fails
-- (as in RetryTaskLater), or stays failed.
UPDATE tasks SET state = CASE WHEN payload ? 'no_retry' THEN 'failed' ELSE 'queued' END, attempts = greatest(attempts - 1, 0), run_after = now(),
    priority = CASE WHEN payload ? 'again' THEN priority ELSE least(priority, 0) END, payload = payload - 'again',
    last_error = coalesce(sqlc.narg(last_error)::text, last_error),
    lease_until = NULL, progress = NULL, result = NULL, finished_at = CASE WHEN payload ? 'no_retry' THEN now() END, updated_at = now()
WHERE id = @id AND (state = 'running' OR (state = 'failed' AND NOT payload ? 'no_retry'))
RETURNING *;

-- name: CountAtRest :one
-- The due tasks that wait for a source to answer again.
SELECT count(*) FROM tasks
WHERE state = 'queued' AND run_after <= now() AND kind = @kind AND limit_key = @limit_key
    AND (priority <= 0 OR updated_at <= @asked);

-- name: RequeueExpiredTasks :many
-- Running tasks whose lease ran out (the server stopped) go back to the
-- queue, or fail when that was their last attempt: a task that takes the
-- server down must not come back for ever. Never those the caller holds,
-- however late its lease renewals are.
-- They are locked in ID order first, as by everything that locks several tasks.
UPDATE tasks SET state = CASE WHEN attempts >= max_attempts THEN 'failed' ELSE 'queued' END,
    last_error = CASE WHEN attempts >= max_attempts THEN @gave_up::text ELSE @interrupted::text END,
    finished_at = CASE WHEN attempts >= max_attempts THEN now() END,
    lease_until = NULL, progress = NULL, updated_at = now()
WHERE id = ANY(ARRAY(
    SELECT t.id FROM tasks t
    WHERE t.state = 'running' AND (t.lease_until IS NULL OR t.lease_until < now())
        AND t.id <> ALL(coalesce(@held::uuid[], '{}'))
    ORDER BY t.id FOR NO KEY UPDATE))
RETURNING *;

-- name: RequeueTask :one
-- Retry by hand: a failed or cancelled task runs again with fresh attempts,
-- as something a person asked for, and not as a check of a run or a search of
-- one that asks failed matches again ('retry'), which a later run would take
-- over and cancel.
UPDATE tasks SET state = 'queued', run_id = NULL, payload = payload - 'no_retry' - 'retry', attempts = 0, priority = greatest(priority, 1), run_after = now(), last_error = '', progress = NULL,
    result = NULL, finished_at = NULL, updated_at = now()
WHERE id = @id AND state IN ('failed', 'cancelled')
RETURNING *;

-- name: CancelQueuedTask :one
UPDATE tasks SET state = 'cancelled', finished_at = now(), updated_at = now()
WHERE id = @id AND state = 'queued'
RETURNING *;

-- name: ListTasks :many
SELECT * FROM tasks
WHERE (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind))
  AND (sqlc.narg(state)::text IS NULL OR state = sqlc.narg(state))
  AND (sqlc.narg(before_created)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(before_created)::timestamptz, sqlc.narg(before_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT @lim;

-- name: TaskStats :many
SELECT kind, state, count(*) AS n FROM tasks GROUP BY kind, state;

-- name: PruneFinishedTasks :execrows
-- Locked in ID order as they are deleted, as by everything that locks
-- several tasks: a join rewrites finished downloads meanwhile.
DELETE FROM tasks WHERE id IN (
    SELECT t.id FROM tasks t
    WHERE t.state IN ('succeeded', 'cancelled') AND t.finished_at < @before
    ORDER BY t.id FOR UPDATE);

-- name: UnclaimTask :one
-- Back to the queue without counting the attempt (the server stopped).
UPDATE tasks SET state = 'queued', attempts = greatest(attempts - 1, 0), run_after = now(),
    lease_until = NULL, progress = NULL, last_error = 'interrupted', updated_at = now()
WHERE id = $1
RETURNING *;

-- name: HurryTask :one
-- Asking again for queued work brings it forward (e.g. a refresh while a
-- retry waits out its back-off). Asking at the normal priority (0), as
-- the schedule does, leaves a background task's negative priority. Only a
-- request above that counts as asking now (updated_at), which lets a task
-- through at a source that rests. The payload is laid over the task's own
-- ('{}' keeps it). With a payload somebody asks for this work itself (Again),
-- so cancelling a run no longer cancels it. Whoever asks, a check of a
-- cancelled run that was cut off gets its tries back ('no_retry').
UPDATE tasks SET run_id = CASE WHEN @payload::jsonb = '{}' THEN run_id END, payload = (payload - 'no_retry') || @payload::jsonb, run_after = least(run_after, @run_after),
    priority = CASE WHEN @priority::integer = 0 THEN priority ELSE greatest(priority, @priority::integer) END,
    updated_at = CASE WHEN @priority::integer > 0 THEN now() ELSE updated_at END
WHERE dedupe_key = @dedupe_key AND state = 'queued'
RETURNING *;

-- name: RunTaskAgain :one
-- Asked for while it runs, and it may be past reading what changed: it
-- runs once more when it ends (FinishTask, RetryTaskLater), however often
-- this is asked, with this payload laid over its own. The priority rises
-- as in HurryTask, and it no longer belongs to a run.
UPDATE tasks SET run_id = NULL, payload = (payload - 'no_retry') || @payload::jsonb || '{"again": true}',
    priority = CASE WHEN @priority::integer = 0 THEN priority ELSE greatest(priority, @priority::integer) END,
    updated_at = now()
WHERE dedupe_key = @dedupe_key AND state = 'running'
RETURNING *;

-- name: ActiveTasksOf :many
-- Queued and running tasks of a kind whose payload has field = value.
SELECT * FROM tasks
WHERE kind = @kind AND state IN ('queued', 'running') AND payload ->> @field::text = @value::text
ORDER BY created_at;

-- name: HurryWorkStart :many
-- A person asked for this work: raises what still has to happen before it
-- has chapters (matching it, and the first check of a series) to the
-- priority of a person's own request, 10 and 15, and ends the wait of one
-- that sits out a retry. It queues nothing and returns the kinds of the
-- live tasks. A running match passes
-- the new priority on to what it queues. A check is a first one when the
-- attach that queued it said so: a later, scheduled check of a series that
-- was never listed isn't.
-- The tasks are locked in ID order first, as by everything that locks
-- several of them: a join or a cancel must not deadlock with this.
UPDATE tasks SET priority = greatest(priority, CASE WHEN kind = 'update.series' THEN 15 ELSE 10 END),
    run_after = CASE WHEN state = 'queued' THEN least(run_after, now()) ELSE run_after END, updated_at = now()
WHERE id = ANY(ARRAY(
    SELECT t.id FROM tasks t
    WHERE t.dedupe_key <> '' AND t.state IN ('queued', 'running') AND t.dedupe_key = ANY(ARRAY(
            SELECT 'match:' || sqlc.arg(work_id)::uuid
            UNION ALL
            SELECT 'match:' || m.work_id || ':' || m.source_id FROM work_source_matches m WHERE m.work_id = sqlc.arg(work_id)::uuid
            UNION ALL
            SELECT 'update:' || s.id FROM source_series s WHERE s.work_id = sqlc.arg(work_id)::uuid))
        AND (t.kind <> 'update.series' OR t.payload ->> 'first' = 'true')
    ORDER BY t.id FOR NO KEY UPDATE))
RETURNING kind;

-- name: WorkStartTasks :many
-- A work's matching and first checks that are queued or running (the same
-- tasks as HurryWorkStart): until they end it may have no chapters only
-- because its turn hasn't come.
SELECT * FROM tasks
WHERE dedupe_key <> '' AND state IN ('queued', 'running') AND dedupe_key = ANY(ARRAY(
        SELECT 'match:' || sqlc.arg(work_id)::uuid
        UNION ALL
        SELECT 'match:' || m.work_id || ':' || m.source_id FROM work_source_matches m WHERE m.work_id = sqlc.arg(work_id)::uuid
        UNION ALL
        SELECT 'update:' || s.id FROM source_series s WHERE s.work_id = sqlc.arg(work_id)::uuid))
    AND (kind <> 'update.series' OR payload ->> 'first' = 'true');
