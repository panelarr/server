-- name: EndCancelledUpdateRun :one
UPDATE update_runs SET state = 'cancelled', finished_at = now() WHERE id = @id AND state = 'running'
RETURNING *;

-- name: LockRunChecks :exec
-- The live checks of a run, locked before DropRunChecks changes them, in ID
-- order, as by everything that locks several tasks.
SELECT id FROM tasks
WHERE run_id = @run_id::uuid AND state IN ('queued', 'running')
ORDER BY id FOR NO KEY UPDATE;

-- name: DropRunChecks :execrows
-- The checks of a cancelled run: those another run counts on pass to that run,
-- queued ones are cancelled, and a running one isn't tried again when it
-- fails (RetryTaskLater, WaitTask). A run that has finished counts on a check
-- too while its line is open: it waits for a source that keeps failing. A
-- run that is going on takes it first. Passing a check on isn't asking for it
-- (updated_at), which would let it through at a source that rests.
UPDATE tasks t SET
    run_id = coalesce(o.heir, t.run_id),
    priority = CASE WHEN o.heir IS NOT NULL AND o.for_everyone THEN least(t.priority, 0) ELSE t.priority END,
    state = CASE WHEN o.heir IS NULL AND t.state = 'queued' THEN 'cancelled' ELSE t.state END,
    finished_at = CASE WHEN o.heir IS NULL AND t.state = 'queued' THEN now() ELSE t.finished_at END,
    payload = CASE WHEN o.heir IS NULL AND t.state = 'running' THEN t.payload || '{"no_retry": true}' ELSE t.payload END,
    updated_at = CASE WHEN o.heir IS NULL THEN now() ELSE t.updated_at END
FROM (
    SELECT own.id, heir.id AS heir, heir.for_everyone
    FROM tasks own LEFT JOIN LATERAL (
        SELECT r.id, r.user_id IS NULL AS for_everyone FROM update_run_items i JOIN update_runs r ON r.id = i.run_id
        WHERE i.task_id = own.id AND r.id <> @run_id::uuid AND NOT i.checked
            AND (r.state = 'running' OR (r.state = 'finished' AND i.state IN ('queued', 'checking', 'waiting')))
        ORDER BY r.state <> 'running', r.started_at LIMIT 1) heir ON true
    WHERE own.run_id = @run_id::uuid AND own.state IN ('queued', 'running')) o
-- The check is looked at again in case it changed meanwhile, in words no
-- index serves: both sides would be read by run, and joined line by line.
WHERE t.id = o.id AND t.run_id IS NOT DISTINCT FROM @run_id::uuid AND t.state NOT IN ('succeeded', 'failed', 'cancelled');
