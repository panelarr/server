-- name: InsertUpdateRun :one
-- No row while another run for the same library is going on.
INSERT INTO update_runs (kind, user_id, trigger, started_by, conditions)
VALUES (@kind, @user_id, @trigger, @started_by, @conditions)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: RecordSkippedUpdateRun :exec
INSERT INTO update_runs (kind, trigger, state, finished_at, conditions) VALUES (@kind, 'schedule', 'skipped', now(), @conditions);

-- name: SelectUpdateItems :execrows
-- The attached series of the works a run covers. The conditions are looked at
-- for each person who has a work; one is enough. Without a user that is
-- everyone, else the user. With only_works it takes none but these works: those
-- the user may see, or those that conditions with an expression chose.
INSERT INTO update_run_items (run_id, series_id)
SELECT @run_id, s.id FROM source_series s
WHERE s.state = 'attached' AND EXISTS (
    SELECT 1 FROM library_entries e JOIN works w ON w.id = e.work_id
    CROSS JOIN LATERAL (SELECT
        @started::boolean AND EXISTS (SELECT 1 FROM progress p WHERE p.user_id = e.user_id AND p.work_id = e.work_id) AS started,
        @not_completed::boolean AND w.status NOT IN ('completed', 'cancelled') AS going_on) AS c
    WHERE e.work_id = s.work_id
      AND (sqlc.narg(user_id)::uuid IS NULL OR e.user_id = sqlc.narg(user_id)::uuid)
      AND (NOT @only_works::boolean OR e.work_id IN (SELECT unnest(@work_ids::uuid[])))
      AND (NOT @reading::boolean
        OR (@auto_download::boolean AND e.auto_download)
        OR (CASE WHEN @match_any::boolean OR NOT @started::boolean OR NOT @not_completed::boolean
            THEN c.started OR c.going_on ELSE c.started AND c.going_on END)));

-- name: QueueUpdateItems :exec
-- Queues the checks of a run's items that have none yet, due over the next
-- spread seconds. A series with a queued or running check gets no second one.
INSERT INTO tasks (kind, payload, dedupe_key, limit_key, priority, max_attempts, run_after, run_id)
SELECT 'update.series', jsonb_build_object('series_id', s.id, 'source_id', s.source_id), 'update:' || s.id, 'source:' || s.source_id,
    @priority, @max_attempts, now() + random() * make_interval(secs => @spread::float8), @run_id::uuid
FROM update_run_items i JOIN source_series s ON s.id = i.series_id
WHERE i.run_id = @run_id::uuid AND i.task_id IS NULL
ORDER BY s.id
ON CONFLICT (dedupe_key) WHERE dedupe_key <> '' AND state IN ('queued', 'running') DO NOTHING;

-- name: LinkUpdateItems :execrows
-- Gives a run's items the live checks of their series. A check that was there
-- already is brought forward as in HurryTask. It becomes this run's only if it
-- belonged to a run that is over: one a person asked for, and the first check
-- of a series, belong to none and stay so; another active run keeps its own.
--
-- Every lookup is by a full unique key: PostgreSQL has no statistics about a
-- run that is just being made, expects one item, and would otherwise read
-- every live check for each. For the same reason the state is ruled out, not
-- picked, which keeps the index of live keys out of the second lookup.
WITH found AS MATERIALIZED (
    SELECT i.run_id, i.series_id, (SELECT x.id FROM tasks x
        WHERE x.dedupe_key = 'update:' || i.series_id AND x.dedupe_key <> '' AND x.state IN ('queued', 'running')) AS task_id
    FROM update_run_items i
    WHERE i.run_id = @run_id::uuid AND i.task_id IS NULL
), live AS (
    SELECT t.id, i.run_id, i.series_id,
        t.run_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM update_runs r WHERE r.id = t.run_id AND r.state = 'running') AS take
    FROM found i
    JOIN tasks t ON t.id = i.task_id AND t.state NOT IN ('succeeded', 'failed', 'cancelled')
    ORDER BY t.id
    FOR UPDATE OF t
), hurried AS (
    UPDATE tasks t SET
        run_after = CASE WHEN t.state = 'queued' THEN least(t.run_after, now() + random() * make_interval(secs => @spread::float8)) ELSE t.run_after END,
        priority = CASE WHEN @priority::integer = 0 THEN t.priority ELSE greatest(t.priority, @priority::integer) END,
        updated_at = CASE WHEN @priority::integer > 0 THEN now() ELSE t.updated_at END,
        run_id = CASE WHEN live.take THEN @run_id::uuid ELSE t.run_id END,
        payload = CASE WHEN live.take THEN t.payload - 'no_retry' ELSE t.payload END
    FROM live WHERE t.id = live.id AND t.run_id IS DISTINCT FROM @run_id::uuid
)
UPDATE update_run_items i SET task_id = live.id FROM live WHERE i.run_id = live.run_id AND i.series_id = live.series_id;
