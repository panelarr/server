-- +goose Up
-- Asking for joins (docs/joining.md). This only adds columns to work_joins.

ALTER TABLE work_joins
    -- The task that joins an "asked" pair. When it has ended without doing
    -- so, the pair counts as found again.
    ADD COLUMN task_id      uuid,
    -- What was asked: join in spite of the reasons, and the revision of the
    -- pair the admin saw (empty: any).
    ADD COLUMN ask_force    boolean NOT NULL DEFAULT false,
    ADD COLUMN ask_revision text NOT NULL DEFAULT '',
    -- Asked for by the setting, not by an admin.
    ADD COLUMN automatic    boolean NOT NULL DEFAULT false,
    -- Why the last attempt didn't join it: '', 'changed', 'held' or
    -- 'failed'.
    ADD COLUMN problem      text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE work_joins
    DROP COLUMN task_id,
    DROP COLUMN ask_force,
    DROP COLUMN ask_revision,
    DROP COLUMN automatic,
    DROP COLUMN problem;
