-- name: EndCancelledUpdateRun :one
UPDATE update_runs SET state = 'cancelled', finished_at = now() WHERE id = @id AND state = 'running'
RETURNING *;

-- name: DropRunChecks :execrows
-- The checks of a cancelled run: those another active run counts on pass to
-- that run, queued ones are cancelled, and a running one isn't tried again
-- when it fails (RetryTaskLater, WaitTask).
UPDATE tasks t SET
    run_id = coalesce(o.heir, t.run_id),
    priority = CASE WHEN o.heir IS NOT NULL AND o.for_everyone THEN least(t.priority, 0) ELSE t.priority END,
    state = CASE WHEN o.heir IS NULL AND t.state = 'queued' THEN 'cancelled' ELSE t.state END,
    finished_at = CASE WHEN o.heir IS NULL AND t.state = 'queued' THEN now() ELSE t.finished_at END,
    payload = CASE WHEN o.heir IS NULL AND t.state = 'running' THEN t.payload || '{"no_retry": true}' ELSE t.payload END,
    updated_at = now()
FROM (
    SELECT own.id, heir.id AS heir, heir.for_everyone
    FROM tasks own LEFT JOIN LATERAL (
        SELECT r.id, r.user_id IS NULL AS for_everyone FROM update_run_items i JOIN update_runs r ON r.id = i.run_id
        WHERE i.task_id = own.id AND r.state = 'running' AND r.id <> @run_id::uuid AND NOT i.checked
        ORDER BY r.started_at LIMIT 1) heir ON true
    WHERE own.run_id = @run_id::uuid AND own.state IN ('queued', 'running')) o
WHERE t.id = o.id AND t.run_id = @run_id::uuid AND t.state IN ('queued', 'running');
