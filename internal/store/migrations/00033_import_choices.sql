-- +goose Up
-- A series chosen for after an import was applied is applied at once. The mark
-- says that such a choice is recorded and was neither applied nor refused, so
-- that a start after a stop can finish it. Nothing else sets it: rows that
-- older versions left can look the same and stay untouched.
--
-- Locks until the migration commits: ACCESS EXCLUSIVE on import_items (the
-- column is added without a rewrite; the index is built with one scan) and
-- SHARE ROW EXCLUSIVE on progress, bookmarks and library_entries.
ALTER TABLE import_items ADD COLUMN chosen_at timestamptz;
CREATE INDEX import_items_chosen_idx ON import_items (chosen_at) WHERE chosen_at IS NOT NULL;
-- So that it is known from the start that hardly any row has the mark.
ANALYZE import_items;

-- A series that moves on otherwise loses its mark, also when a version that
-- doesn't know it does that.
-- +goose StatementBegin
CREATE FUNCTION import_items_drop_chosen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.chosen_at := NULL;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER import_items_chosen_moved BEFORE UPDATE OF outcome, result ON import_items
    FOR EACH ROW WHEN (OLD.chosen_at IS NOT NULL AND NEW.chosen_at IS NOT DISTINCT FROM OLD.chosen_at
        AND (OLD.outcome, OLD.result) IS DISTINCT FROM (NEW.outcome, NEW.result))
    EXECUTE FUNCTION import_items_drop_chosen();

-- What a person takes away of a work afterwards (the work from their library,
-- a read mark, a bookmark) wins over a choice still to apply. Only a trigger
-- sees that: nothing is left of the row. It runs at commit, so that what a join
-- or a rebuild of chapters takes away doesn't count: the work or the chapter
-- is gone by then.
-- +goose StatementBegin
CREATE FUNCTION import_items_chosen_overtaken() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM import_items WHERE chosen_at IS NOT NULL ORDER BY chosen_at) THEN
        RETURN NULL;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM works WHERE id = OLD.work_id) THEN
        RETURN NULL;
    END IF;
    IF TG_TABLE_NAME <> 'library_entries' THEN
        IF NOT EXISTS (SELECT 1 FROM chapters WHERE id = OLD.chapter_id) THEN
            RETURN NULL;
        END IF;
    END IF;
    UPDATE import_items SET chosen_at = NULL FROM imports
    WHERE import_items.chosen_at IS NOT NULL AND imports.id = import_items.import_id AND imports.user_id = OLD.user_id
        AND (import_items.work_id = OLD.work_id
            OR import_items.entry_id = (SELECT meta_entry_id FROM works WHERE id = OLD.work_id));
    RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE CONSTRAINT TRIGGER library_entries_overtake_choice AFTER DELETE ON library_entries
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION import_items_chosen_overtaken();
CREATE CONSTRAINT TRIGGER progress_overtake_choice AFTER DELETE ON progress
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION import_items_chosen_overtaken();
CREATE CONSTRAINT TRIGGER bookmarks_overtake_choice AFTER DELETE ON bookmarks
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION import_items_chosen_overtaken();

-- +goose Down
DROP TRIGGER bookmarks_overtake_choice ON bookmarks;
DROP TRIGGER progress_overtake_choice ON progress;
DROP TRIGGER library_entries_overtake_choice ON library_entries;
DROP FUNCTION import_items_chosen_overtaken();
DROP TRIGGER import_items_chosen_moved ON import_items;
DROP FUNCTION import_items_drop_chosen();
DROP INDEX import_items_chosen_idx;
ALTER TABLE import_items DROP COLUMN chosen_at;
