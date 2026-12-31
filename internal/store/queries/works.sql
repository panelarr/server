-- name: UpsertWork :one
INSERT INTO works (meta_entry_id, title, sort_title, type, status, content_rating, year, original_language, cover_url)
VALUES (@meta_entry_id::text, @title, @sort_title, @type, @status, @content_rating, @year, @original_language, @cover_url)
ON CONFLICT (meta_entry_id) DO UPDATE SET
    title = EXCLUDED.title, sort_title = EXCLUDED.sort_title, type = EXCLUDED.type, status = EXCLUDED.status,
    content_rating = EXCLUDED.content_rating, year = EXCLUDED.year, original_language = EXCLUDED.original_language,
    cover_url = EXCLUDED.cover_url, meta_synced_at = now(), updated_at = now()
RETURNING *, (xmax = 0) AS inserted;

-- name: GetWork :one
SELECT * FROM works WHERE id = $1;

-- name: GetWorkByEntry :one
SELECT * FROM works WHERE meta_entry_id = @meta_entry_id::text;

-- name: LockSeriesAdd :exec
-- Whoever adds a series of a source as a work of its own holds this, so that
-- two people adding it at once share one work.
SELECT pg_advisory_xact_lock(hashtextextended('panelarr.series_add:' || @source_id::text || E'\n' || @key::text, 0));

-- name: WorksOfSeries :many
-- The works a series is attached to: those in the user's library first, then
-- those the catalogue knows, then the oldest.
SELECT works.* FROM source_series
JOIN works ON works.id = source_series.work_id
LEFT JOIN library_entries ON library_entries.work_id = works.id AND library_entries.user_id = @user_id
WHERE source_series.source_id = @source_id AND source_series.key = @key AND source_series.state = 'attached'
ORDER BY (library_entries.user_id IS NULL), (works.meta_entry_id IS NULL), works.created_at, works.id;

-- name: WorksOfSeriesKeys :many
-- WorksOfSeries for many series of one source, with whether each work is in
-- the user's library. Content filters run in Go.
SELECT source_series.key, sqlc.embed(works), (library_entries.user_id IS NOT NULL)::boolean AS in_library
FROM source_series
JOIN works ON works.id = source_series.work_id
LEFT JOIN library_entries ON library_entries.work_id = works.id AND library_entries.user_id = @user_id
WHERE source_series.source_id = @source_id AND source_series.key = ANY(@keys::text[]) AND source_series.state = 'attached'
ORDER BY source_series.key, (library_entries.user_id IS NULL), (works.meta_entry_id IS NULL), works.created_at, works.id;

-- name: StrandedWorkOfSeries :one
-- The work without an entry that was added as this series and lost it: its
-- source was removed, and may be back. It may have got a series on another
-- source meanwhile. Then a series that was detached by hand stays off it: the
-- other one took its place.
SELECT works.* FROM work_source_details d
JOIN works ON works.id = d.work_id
WHERE d.source_id = @source_id AND d.key = @key AND works.meta_entry_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM source_series s WHERE s.work_id = works.id AND s.state = 'attached'
      AND (s.source_id = @source_id OR EXISTS (SELECT 1 FROM source_series r
          WHERE r.work_id = works.id AND r.source_id = @source_id AND r.key = @key AND r.state = 'rejected')))
ORDER BY works.created_at, works.id LIMIT 1 FOR UPDATE OF works;

-- name: InsertUnmatchedWork :one
-- A work without an entry, and so without a content rating.
INSERT INTO works (title, sort_title, status, cover_url)
VALUES (@title, @sort_title, @status, @cover_url)
RETURNING *;

-- name: InsertWorkSourceDetails :exec
INSERT INTO work_source_details (work_id, source_id, key, title, alt_titles, authors, artists, genres, description, status, cover_ref)
VALUES (@work_id, @source_id, @key, @title, @alt_titles, @authors, @artists, @genres, @description, @status, @cover_ref);

-- name: GetWorkSourceDetails :one
SELECT * FROM work_source_details WHERE work_id = $1;

-- name: AddLibraryEntry :one
-- added_at defaults to now (an import passes the date from its backup).
INSERT INTO library_entries (user_id, work_id, added_at)
VALUES (@user_id, @work_id, coalesce(sqlc.narg(added_at)::timestamptz, now()))
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetLibraryEntry :one
SELECT * FROM library_entries WHERE user_id = @user_id AND work_id = @work_id;

-- name: RemoveLibraryEntry :execrows
DELETE FROM library_entries WHERE user_id = @user_id AND work_id = @work_id;

-- name: LibraryUserIDs :many
SELECT user_id FROM library_entries WHERE work_id = $1;

-- name: ListLibrary :many
-- A user's library by title, after a (sort_title, id) cursor. Content
-- filters run in Go (they depend on the user's grants).
SELECT sqlc.embed(works), library_entries.added_at, library_entries.auto_download
FROM library_entries JOIN works ON works.id = library_entries.work_id
WHERE library_entries.user_id = @user_id
  AND (sqlc.narg(query)::text IS NULL OR works.title ILIKE '%' || sqlc.narg(query) || '%')
  AND (sqlc.narg(after_title)::text IS NULL OR (works.sort_title, works.id) > (sqlc.narg(after_title)::text, sqlc.narg(after_id)::uuid))
ORDER BY works.sort_title, works.id
LIMIT @lim;

-- name: UpsertSourceSeries :one
-- Records a series found for a work. An attached or rejected series keeps
-- its state when matching finds it again.
INSERT INTO source_series (work_id, source_id, key, title, url, cover_ref, state, origin, score, evidence)
VALUES (@work_id, @source_id, @key, @title, @url, @cover_ref, @state, @origin, @score, @evidence)
ON CONFLICT (work_id, source_id, key) DO UPDATE SET
    title = EXCLUDED.title, url = EXCLUDED.url, cover_ref = EXCLUDED.cover_ref,
    score = EXCLUDED.score, evidence = EXCLUDED.evidence, updated_at = now()
RETURNING *;

-- name: GetSourceSeries :one
SELECT * FROM source_series WHERE id = $1;

-- name: ListSourceSeries :many
SELECT * FROM source_series WHERE work_id = $1 ORDER BY source_id, state, score DESC, id;

-- name: AttachedSourceSeries :many
SELECT * FROM source_series WHERE work_id = $1 AND state = 'attached' ORDER BY priority DESC, source_id;

-- name: SetSourceSeriesState :one
UPDATE source_series SET state = @state, origin = @origin, updated_at = now() WHERE id = @id
RETURNING *;

-- name: DemoteAttached :exec
-- Before attaching another series of the same source.
UPDATE source_series SET state = 'candidate', updated_at = now()
WHERE work_id = @work_id AND source_id = @source_id AND state = 'attached';

-- name: DropCandidates :exec
-- Candidates of a source are replaced on every matching run. One that carries
-- a choice made by hand, its priority or a chapter pinned to its copy, stays.
DELETE FROM source_series s WHERE s.work_id = @work_id AND s.source_id = @source_id AND s.state = 'candidate' AND s.priority = 0
  AND NOT EXISTS (SELECT 1 FROM source_chapters c JOIN chapters h ON h.pinned_variant_id = c.id
      WHERE c.source_series_id = s.id);

-- name: SetSourcePriority :execrows
UPDATE source_series SET priority = @priority, updated_at = now() WHERE id = @id AND work_id = @work_id;

-- name: UpsertWorkSourceMatch :exec
-- The subquery locks the work before the row is written. The foreign key
-- would lock it only afterwards, and a writer outside a transaction would
-- then hold the row while waiting for whoever has the work (LockWork) and is
-- about to write the same row: a deadlock. Of a work that is gone the
-- subquery returns null, which the column refuses.
INSERT INTO work_source_matches (work_id, source_id, status, message, queries, checked_at)
VALUES ((SELECT id FROM works WHERE id = @work_id FOR KEY SHARE), @source_id, @status, @message, @queries, now())
ON CONFLICT (work_id, source_id) DO UPDATE SET
    status = EXCLUDED.status, message = EXCLUDED.message, queries = EXCLUDED.queries, checked_at = now();

-- name: ListWorkSourceMatches :many
SELECT * FROM work_source_matches WHERE work_id = $1 ORDER BY source_id;

-- name: CountAttachedByWork :many
SELECT work_id, count(*) AS attached FROM source_series
WHERE state = 'attached' AND work_id = ANY(@work_ids::uuid[]) GROUP BY work_id;

-- name: AttachedSourceIDsByWork :many
SELECT work_id, source_id FROM source_series
WHERE state = 'attached' AND work_id = ANY(@work_ids::uuid[]);

-- name: UpdateWorkDisplay :one
-- Only while the work has the entry the caller read it with (none: null): its
-- match may have been taken back since.
UPDATE works SET meta_entry_id = @meta_entry_id::text, title = @title, sort_title = @sort_title, type = @type,
    status = @status, content_rating = @content_rating, year = @year, original_language = @original_language,
    cover_url = @cover_url, meta_synced_at = now(), updated_at = now()
WHERE id = @id AND meta_entry_id IS NOT DISTINCT FROM sqlc.narg('was')::text
RETURNING *;

-- name: FollowedWorksBySync :many
-- Works someone follows, least recently refreshed first. Those without an
-- entry have nothing to refresh from.
SELECT * FROM works
WHERE meta_entry_id IS NOT NULL AND EXISTS (SELECT 1 FROM library_entries WHERE library_entries.work_id = works.id)
ORDER BY meta_synced_at
LIMIT @lim;

-- name: LibraryWorksByEntries :many
-- Which of these catalogue entries are in a user's library, as which work.
SELECT works.id, works.meta_entry_id::text AS meta_entry_id FROM works
JOIN library_entries ON library_entries.work_id = works.id
WHERE library_entries.user_id = @user_id AND works.meta_entry_id = ANY(@entry_ids::text[]);

-- name: LibraryWorks :many
-- Every work in a user's library (content filters run in Go).
SELECT works.* FROM library_entries JOIN works ON works.id = library_entries.work_id
WHERE library_entries.user_id = $1;

-- name: AttachedOnSource :one
SELECT * FROM source_series WHERE work_id = @work_id AND source_id = @source_id AND state = 'attached';

-- name: GetSourceSeriesByKey :one
SELECT * FROM source_series WHERE work_id = @work_id AND source_id = @source_id AND key = @key;
