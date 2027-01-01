-- +goose Up
-- A series chosen for after an import was applied is applied at once. The mark
-- says that such a choice is recorded and was neither applied nor refused, so
-- that a start after a stop can ask for it again. Nothing else sets it: rows
-- that older versions left can look the same and stay untouched.
--
-- Locks until the migration commits: ACCESS EXCLUSIVE on import_items (the
-- column is added without a rewrite; the index is built with one scan).
ALTER TABLE import_items ADD COLUMN chosen_at timestamptz;
CREATE INDEX import_items_chosen_idx ON import_items (chosen_at) WHERE chosen_at IS NOT NULL;
-- So that it is known from the start that hardly any row has the mark.
ANALYZE import_items;

-- +goose Down
DROP INDEX import_items_chosen_idx;
ALTER TABLE import_items DROP COLUMN chosen_at;
