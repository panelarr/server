-- +goose Up
-- A work may have no metadata entry: somebody added it from a source that has
-- a series the catalogue doesn't know (docs/matching.md). No existing row
-- changes: it only stops requiring the entry. The entry stays unique.
--
-- Locks: ACCESS EXCLUSIVE on works and SHARE on source_series, until the
-- migration commits. The column changes without rewriting the table; what
-- takes time is building the index.

ALTER TABLE works ALTER COLUMN meta_entry_id DROP NOT NULL;

-- Which works have a series of a source.
CREATE INDEX source_series_key_idx ON source_series (source_id, key);

-- What the source said about a work that has no entry: what its page shows
-- and what the other sources are searched with. source_id has no foreign key: the work stays
-- when its source goes.
CREATE TABLE work_source_details (
    work_id     uuid PRIMARY KEY REFERENCES works (id) ON DELETE CASCADE,
    source_id   text NOT NULL,
    key         text NOT NULL,
    title       text NOT NULL,
    alt_titles  text[] NOT NULL DEFAULT '{}',
    authors     text[] NOT NULL DEFAULT '{}',
    artists     text[] NOT NULL DEFAULT '{}',
    genres      text[] NOT NULL DEFAULT '{}',
    description text NOT NULL DEFAULT '',
    status      text NOT NULL DEFAULT '',
    cover_ref   text NOT NULL DEFAULT '',
    fetched_at  timestamptz NOT NULL DEFAULT now()
);

-- Works that a way back (below) gave a stand-in for an entry lose it again.
INSERT INTO work_source_details (work_id, source_id, key, title, status, cover_ref)
SELECT DISTINCT ON (w.id) w.id, s.source_id, s.key, s.title, w.status, s.cover_ref
FROM works w JOIN source_series s ON s.work_id = w.id AND s.state = 'attached'
WHERE w.meta_entry_id LIKE 'unmatched:%' ORDER BY w.id, s.created_at, s.id;
UPDATE works w SET meta_entry_id = NULL,
    cover_url = coalesce((SELECT d.cover_ref FROM work_source_details d WHERE d.work_id = w.id), '')
WHERE w.meta_entry_id LIKE 'unmatched:%';

-- +goose Down
-- The older version can't read a work without an entry. Those get a stand-in
-- the catalogue doesn't know, which the older version treats like an entry
-- that is gone: the work stays readable, with its chapters, reading and files.
-- Its cover goes, since the older version would ask the source's site for it
-- directly, and so do the source's description, people and genres.
UPDATE works SET meta_entry_id = 'unmatched:' || id, cover_url = '' WHERE meta_entry_id IS NULL;
DROP TABLE work_source_details;
DROP INDEX source_series_key_idx;
ALTER TABLE works ALTER COLUMN meta_entry_id SET NOT NULL;
