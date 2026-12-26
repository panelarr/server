-- +goose Up
-- A list of titles as a second import format beside backups, collected in
-- a draft or uploaded whole. This only adds: existing imports and items
-- keep every value and satisfy the wider checks.
--
-- Locks: ACCESS EXCLUSIVE on imports and import_items until the migration
-- commits, so reading them waits, too; no other table is locked. The new
-- columns don't rewrite the tables and the checks scan imports (at most 20
-- rows per user). What takes time is the ref index: it scans import_items
-- once, indexing none of the existing rows (8.5 s for 500,000 series with
-- 20 chapters each on a development machine).
ALTER TABLE imports DROP CONSTRAINT imports_format_check;
ALTER TABLE imports ADD CONSTRAINT imports_format_check CHECK (format IN ('mihon_backup', 'list'));
-- draft: a list still being filled; nothing runs yet.
ALTER TABLE imports DROP CONSTRAINT imports_state_check;
ALTER TABLE imports ADD CONSTRAINT imports_state_check
    CHECK (state IN ('draft', 'previewing', 'preview', 'applying', 'done', 'failed', 'cancelled'));
-- What the user calls a list; empty for backups.
ALTER TABLE imports ADD COLUMN name text NOT NULL DEFAULT '';
-- One open draft per user.
CREATE UNIQUE INDEX imports_draft_key ON imports (user_id) WHERE state = 'draft';

ALTER TABLE import_items
    -- The caller's own ID for an item of a list; empty for backups.
    ADD COLUMN ref  text NOT NULL DEFAULT '',
    -- What only lists have (other titles, authors, year, type, IDs at other
    -- sites, the chosen entry, ...) with counts of the item's chapters;
    -- null for backups. An item of a list has no source: source_compat_id
    -- and series_key are empty.
    ADD COLUMN list jsonb;
CREATE UNIQUE INDEX import_items_ref_key ON import_items (import_id, ref) WHERE ref <> '';

-- +goose Down
-- The previous version knows no lists. What they imported stays in the
-- users' libraries, but every list import is deleted with its items: open
-- drafts too, and reading that still waits for its chapters.
DELETE FROM imports WHERE format = 'list';
DROP INDEX import_items_ref_key;
ALTER TABLE import_items DROP COLUMN list, DROP COLUMN ref;
DROP INDEX imports_draft_key;
ALTER TABLE imports DROP COLUMN name;
ALTER TABLE imports DROP CONSTRAINT imports_state_check;
ALTER TABLE imports ADD CONSTRAINT imports_state_check
    CHECK (state IN ('previewing', 'preview', 'applying', 'done', 'failed', 'cancelled'));
ALTER TABLE imports DROP CONSTRAINT imports_format_check;
ALTER TABLE imports ADD CONSTRAINT imports_format_check CHECK (format IN ('mihon_backup'));
