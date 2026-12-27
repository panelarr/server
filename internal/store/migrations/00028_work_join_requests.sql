-- +goose Up
-- Asking for joins and keeping works apart (docs/joining.md). This changes only
-- work_joins, which nothing has written to before.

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
    ADD COLUMN problem      text NOT NULL DEFAULT '',
    -- The pair as it was last looked at, and since when it is so: asking for
    -- all pairs of a list leaves out those that changed after it was read.
    ADD COLUMN revision     text NOT NULL DEFAULT '',
    ADD COLUMN changed_at   timestamptz NOT NULL DEFAULT now();

-- An "apart" row is what an admin decided about two works, whichever way round
-- they are. It doesn't stand in the way of finding that either of them is one
-- with a third.
DROP INDEX work_joins_joined_key;
CREATE UNIQUE INDEX work_joins_joined_key ON work_joins (joined_work_id) WHERE state <> 'apart';
CREATE UNIQUE INDEX work_joins_apart_key ON work_joins (least(kept_work_id, joined_work_id), greatest(kept_work_id, joined_work_id))
    WHERE state = 'apart';

-- +goose Down
-- The older version knows one row per joined work. Where a work was kept apart
-- from one and is also open with another, the open row goes: the pass finds
-- that pair again and holds it, as before. Where a work is kept apart from
-- several, or from one and joined with another, only one row stays.
DELETE FROM work_joins o WHERE o.state IN ('found', 'asked') AND EXISTS (
    SELECT 1 FROM work_joins a WHERE a.state = 'apart' AND a.joined_work_id = o.joined_work_id);
DELETE FROM work_joins a WHERE a.state = 'apart' AND EXISTS (
    SELECT 1 FROM work_joins o WHERE o.joined_work_id = a.joined_work_id AND o.id <> a.id AND (o.state <> 'apart' OR o.id < a.id));
DROP INDEX work_joins_apart_key;
DROP INDEX work_joins_joined_key;
CREATE UNIQUE INDEX work_joins_joined_key ON work_joins (joined_work_id);
ALTER TABLE work_joins
    DROP COLUMN task_id,
    DROP COLUMN ask_force,
    DROP COLUMN ask_revision,
    DROP COLUMN automatic,
    DROP COLUMN problem,
    DROP COLUMN revision,
    DROP COLUMN changed_at;
-- The older version doesn't know the setting. Without it, automatic joining is
-- off after the way back up.
DELETE FROM settings WHERE key = 'joins.automatic';
