-- +goose Up
-- Reading of lists: "read up to N" stays with its item, so chapters a
-- source adds later are marked too, and the report says which works an
-- import added. This only adds: no row is rewritten, and an item applied
-- before is recognised by read_numbers being null.
--
-- Locks: ACCESS EXCLUSIVE on import_items until the migration commits, so
-- reading it waits, too; no other table is locked. The columns are added
-- without rewriting the table. What takes time is the index, which scans
-- import_items once and holds only items of lists.
ALTER TABLE import_items
    -- Whether apply added the work to the user's library.
    ADD COLUMN added        boolean NOT NULL DEFAULT false,
    -- Items of lists: the chapter numbers this item marked read, each only
    -- once, so one the user marks unread stays unread. Numbers, not chapter
    -- IDs: a chapter can be deleted and made again when sources change.
    -- Null until its reading was placed for the first time.
    ADD COLUMN read_numbers double precision[],
    -- Items of lists: a placement marked something read or started, so
    -- later ones date nothing with the item's last_read_at.
    ADD COLUMN read_marked  boolean NOT NULL DEFAULT false;
-- Items of lists by work: looked at whenever a work's chapters are rebuilt.
CREATE INDEX import_items_list_work_idx ON import_items (work_id) WHERE list IS NOT NULL;

-- +goose Down
-- Reading that was placed stays. The previous version gives what still
-- waits 24 hours, and ignores read_through.
DROP INDEX import_items_list_work_idx;
ALTER TABLE import_items DROP COLUMN read_marked, DROP COLUMN read_numbers, DROP COLUMN added;
