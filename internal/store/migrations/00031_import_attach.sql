-- +goose Up
-- Series an import applied without their source because it didn't answer, so
-- that it can be asked again: 'wanted' until it was, 'queued' while a run is
-- still to get to them.
ALTER TABLE import_items
    ADD COLUMN attach text NOT NULL DEFAULT '' CHECK (attach IN ('', 'wanted', 'queued'));

-- Those applied before say so in their message.
UPDATE import_items SET attach = 'wanted'
WHERE result IN ('applied', 'already_imported') AND source_id = ''
    AND (position('the source didn''t answer, so the series isn''t attached' IN message) > 0
        OR position('the source had stopped answering, so it wasn''t asked and the series isn''t attached' IN message) > 0);

-- +goose Down
ALTER TABLE import_items DROP COLUMN attach;
