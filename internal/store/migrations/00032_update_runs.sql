-- +goose Up
-- One update of a library as a record: which series it checks and how each
-- check went (docs/updates.md). Only new tables and a nullable column: what is
-- queued or running now stays as it is, as work no run started.
CREATE TABLE update_runs (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- 'reading' checks the works the conditions select, 'full' every work.
    kind         text NOT NULL CHECK (kind IN ('reading', 'full')),
    -- Whose library; null: everyone's.
    user_id      uuid REFERENCES users (id) ON DELETE CASCADE,
    trigger      text NOT NULL CHECK (trigger IN ('schedule', 'manual')),
    started_by   uuid REFERENCES users (id) ON DELETE SET NULL,
    -- The conditions a 'reading' run used.
    conditions   jsonb,
    -- 'skipped': it was due while another run for everyone was going on.
    state        text NOT NULL DEFAULT 'running' CHECK (state IN ('running', 'finished', 'cancelled', 'skipped')),
    started_at   timestamptz NOT NULL DEFAULT now(),
    finished_at  timestamptz,
    -- The items by state. They stay when the items are pruned.
    queued       integer NOT NULL DEFAULT 0,
    checking     integer NOT NULL DEFAULT 0,
    waiting      integer NOT NULL DEFAULT 0,
    done         integer NOT NULL DEFAULT 0,
    failed       integer NOT NULL DEFAULT 0,
    skipped      integer NOT NULL DEFAULT 0,
    cancelled    integer NOT NULL DEFAULT 0,
    new_chapters integer NOT NULL DEFAULT 0
);
-- At most one run for everyone at a time, and one per user.
CREATE UNIQUE INDEX update_runs_one_for_everyone ON update_runs ((true)) WHERE state = 'running' AND user_id IS NULL;
CREATE UNIQUE INDEX update_runs_one_per_user ON update_runs (user_id) WHERE state = 'running' AND user_id IS NOT NULL;
CREATE INDEX update_runs_user_idx ON update_runs (user_id, started_at DESC, id);

-- The run a check belongs to: cancelling the run cancels it. Null when a
-- person asked for the check itself, and for the first check of a series.
ALTER TABLE tasks ADD COLUMN run_id uuid REFERENCES update_runs (id) ON DELETE SET NULL;
CREATE INDEX tasks_run_idx ON tasks (run_id) WHERE run_id IS NOT NULL;

-- One line per series a run checks. The work is the series', so joining two
-- works needs nothing here.
CREATE TABLE update_run_items (
    run_id       uuid NOT NULL REFERENCES update_runs (id) ON DELETE CASCADE,
    series_id    uuid NOT NULL REFERENCES source_series (id) ON DELETE CASCADE,
    -- The check, which may be another run's or a person's.
    task_id      uuid REFERENCES tasks (id) ON DELETE SET NULL,
    state        text NOT NULL DEFAULT 'queued'
        CHECK (state IN ('queued', 'checking', 'waiting', 'done', 'failed', 'skipped', 'cancelled')),
    -- Set together with the chapters the check found, so that a stop between
    -- that and the task's end neither loses nor repeats the result.
    checked      boolean NOT NULL DEFAULT false,
    new_chapters integer NOT NULL DEFAULT 0,
    error        text NOT NULL DEFAULT '',
    started_at   timestamptz,
    finished_at  timestamptz,
    PRIMARY KEY (run_id, series_id)
);
CREATE INDEX update_run_items_series_idx ON update_run_items (series_id);
CREATE INDEX update_run_items_task_idx ON update_run_items (task_id);
-- Those whose task may still change them.
CREATE INDEX update_run_items_open_idx ON update_run_items (run_id) WHERE state IN ('queued', 'checking', 'waiting', 'failed');

-- +goose Down
DROP TABLE update_run_items;
ALTER TABLE tasks DROP COLUMN run_id;
DROP TABLE update_runs;
