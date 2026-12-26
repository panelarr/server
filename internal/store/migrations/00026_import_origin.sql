-- +goose Up
-- How an import was made: 'file' (an uploaded backup or list), 'api' (built
-- with calls to the API) or 'assistant' (built through /mcp). Empty for
-- imports made before it was recorded.
--
-- Locks: ACCESS EXCLUSIVE on imports until the migration commits; the column
-- is added without rewriting the table.
ALTER TABLE imports ADD COLUMN origin text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE imports DROP COLUMN origin;
