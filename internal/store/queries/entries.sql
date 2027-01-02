-- Matching a work without a metadata entry later (docs/matching.md). Whoever
-- changes a work's entry, or what is open for it, holds the work's lock.

-- name: LockWorkRow :one
SELECT * FROM works WHERE id = $1 FOR UPDATE;

-- name: ShareWorkRow :one
-- The work, which can't get or lose an entry until the transaction ends.
SELECT * FROM works WHERE id = $1 FOR KEY SHARE;

-- name: EnsureSourceDetails :exec
-- What a work goes back to when its match is taken back. Works without an
-- entry have it already, except after some ways back to an older version.
-- FOR KEY SHARE locks the work before the row is written (see
-- UpsertWorkSourceMatch): matching to an entry holds the work and then
-- writes this row.
INSERT INTO work_source_details (work_id, source_id, key, title, status, cover_ref)
SELECT w.id, coalesce(s.source_id, ''), coalesce(s.key, ''), w.title, w.status, w.cover_url
FROM works w LEFT JOIN source_series s ON s.id = (
    SELECT x.id FROM source_series x WHERE x.work_id = w.id AND x.state = 'attached' ORDER BY x.created_at, x.id LIMIT 1)
WHERE w.id = @work_id AND w.meta_entry_id IS NULL
FOR KEY SHARE OF w
ON CONFLICT (work_id) DO NOTHING;

-- name: ReleaseEntry :exec
-- The work as its source described it.
UPDATE works SET meta_entry_id = NULL, title = @title, sort_title = @sort_title, type = '', status = @status,
    content_rating = 'unknown', year = NULL, original_language = '', cover_url = @cover_url, updated_at = now()
WHERE id = @id;

-- name: PutEntryMatch :exec
INSERT INTO work_entry_matches (work_id, entry_id, automatic, matched_by, attached, had)
VALUES (@work_id, @entry_id, @automatic, sqlc.narg('matched_by'), @attached,
    ARRAY(SELECT l.user_id FROM library_entries l WHERE l.work_id = @work_id))
ON CONFLICT (work_id) DO UPDATE SET entry_id = EXCLUDED.entry_id, automatic = EXCLUDED.automatic,
    matched_by = EXCLUDED.matched_by, matched_at = now(), attached = EXCLUDED.attached, had = EXCLUDED.had, added_since = false;

-- name: GetEntryMatch :one
-- A work that was matched later, and whether another work was joined into it
-- since.
SELECT sqlc.embed(m), EXISTS (SELECT 1 FROM work_joins j
    WHERE j.state = 'joined' AND j.kept_work_id = m.work_id AND j.joined_at >= m.matched_at) AS joined_since
FROM work_entry_matches m WHERE m.work_id = @work_id;

-- name: DropEntryMatch :exec
DELETE FROM work_entry_matches WHERE work_id = $1;

-- name: MarkAddedSince :exec
-- Somebody else added the work: not who matched it, nor anybody who had it
-- then and adds it again.
UPDATE work_entry_matches SET added_since = true
WHERE work_id = @work_id AND NOT added_since AND matched_by IS DISTINCT FROM @user_id::uuid
  AND NOT @user_id::uuid = ANY(had);

-- name: ListSuggestions :many
SELECT * FROM work_entry_suggestions WHERE work_id = $1 ORDER BY rejected, score DESC, entry_id;

-- name: PutSuggestion :exec
-- A rejected entry stays rejected.
INSERT INTO work_entry_suggestions (work_id, entry_id, entry, content_rating, score, matched_title, authors_match)
VALUES (@work_id, @entry_id, @entry, @content_rating, @score, @matched_title, sqlc.narg('authors_match'))
ON CONFLICT (work_id, entry_id) DO UPDATE SET entry = EXCLUDED.entry, content_rating = EXCLUDED.content_rating,
    score = EXCLUDED.score, matched_title = EXCLUDED.matched_title, authors_match = EXCLUDED.authors_match;

-- name: DropSuggestions :exec
-- Those that weren't found again. What a person rejected stays.
DELETE FROM work_entry_suggestions WHERE work_id = @work_id AND NOT rejected AND entry_id <> ALL(@keep::text[]);

-- name: RejectEntry :exec
INSERT INTO work_entry_suggestions (work_id, entry_id, rejected, entry, content_rating)
VALUES (@work_id, @entry_id, true, @entry, @content_rating)
ON CONFLICT (work_id, entry_id) DO UPDATE SET rejected = true;

-- name: AllowEntry :execrows
DELETE FROM work_entry_suggestions WHERE work_id = @work_id AND entry_id = @entry_id AND rejected;

-- name: PutEntryRequest :exec
INSERT INTO work_entry_requests (work_id, entry_id, entry, content_rating, asked_by)
VALUES (@work_id, @entry_id, @entry, @content_rating, sqlc.narg('asked_by'))
ON CONFLICT (work_id) DO UPDATE SET entry_id = EXCLUDED.entry_id, entry = EXCLUDED.entry,
    content_rating = EXCLUDED.content_rating, asked_by = EXCLUDED.asked_by, asked_at = now();

-- name: GetEntryRequest :one
SELECT * FROM work_entry_requests WHERE work_id = $1;

-- name: DropEntryRequest :exec
DELETE FROM work_entry_requests WHERE work_id = $1;

-- name: ListEntryRequests :many
-- Without those that are listed as a pair of works.
SELECT sqlc.embed(r), sqlc.embed(w) FROM work_entry_requests r JOIN works w ON w.id = r.work_id
WHERE w.meta_entry_id IS NULL
  AND NOT EXISTS (SELECT 1 FROM work_joins j WHERE j.joined_work_id = w.id AND j.state IN ('found', 'asked'))
  AND (sqlc.narg('after_at')::timestamptz IS NULL
    OR (r.asked_at, r.work_id) > (sqlc.narg('after_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY r.asked_at, r.work_id LIMIT @lim;

-- name: OpenPairOf :one
-- The open pair a work waits in to be joined into another one, and whether
-- its task is still to come.
SELECT sqlc.embed(j), EXISTS (SELECT 1 FROM tasks t WHERE j.state = 'asked' AND t.id = j.task_id
    AND t.state IN ('queued', 'running')) AS queued
FROM work_joins j WHERE j.joined_work_id = @work_id AND j.state IN ('found', 'asked');

-- name: DropOpenPairs :many
-- A work got another entry, or lost it: what it was to be joined for is over.
DELETE FROM work_joins WHERE state IN ('found', 'asked') AND @work_id::uuid IN (kept_work_id, joined_work_id)
RETURNING kept_work_id, joined_work_id;

-- name: UnmatchedToAsk :many
-- Works without an entry that somebody follows and that are due, least
-- recently asked about first. Nothing is asked about one that waits already.
SELECT w.* FROM works w LEFT JOIN work_source_details d ON d.work_id = w.id
WHERE w.meta_entry_id IS NULL AND coalesce(d.ask_after <= now(), true)
  AND EXISTS (SELECT 1 FROM library_entries l WHERE l.work_id = w.id)
  AND NOT EXISTS (SELECT 1 FROM work_entry_requests r WHERE r.work_id = w.id)
  AND NOT EXISTS (SELECT 1 FROM work_joins j WHERE j.joined_work_id = w.id AND j.state IN ('found', 'asked'))
ORDER BY d.asked_at NULLS FIRST, w.created_at, w.id LIMIT @lim;

-- name: SetAsked :exec
UPDATE work_source_details SET asked_at = now(), asks = @asks, ask_after = now() + make_interval(hours => @wait_hours::int)
WHERE work_id = @work_id;

-- name: DemoteMatchedSince :many
-- Series that matching attached because of an entry the work no longer has.
UPDATE source_series SET state = 'candidate', updated_at = now()
WHERE work_id = @work_id AND state = 'attached' AND origin = 'auto' AND id <> ALL(@before::uuid[])
RETURNING source_id;

-- name: DropFoundSince :exec
-- Candidates found by that entry's titles. One that had been attached has
-- chapters somebody may have read or pinned, or a priority set by hand, and
-- stays.
DELETE FROM source_series s WHERE s.work_id = @work_id AND s.state = 'candidate' AND s.origin = 'auto' AND s.created_at >= @since AND s.priority = 0
  AND NOT EXISTS (SELECT 1 FROM source_chapters c WHERE c.source_series_id = s.id);

-- name: SettleMatchesSince :exec
-- How matching stands on each source after that.
UPDATE work_source_matches m SET status = 'candidates', message = '' WHERE m.work_id = @work_id AND m.checked_at >= @since
  AND NOT EXISTS (SELECT 1 FROM source_series s WHERE s.work_id = m.work_id AND s.source_id = m.source_id AND s.state = 'attached')
  AND EXISTS (SELECT 1 FROM source_series s WHERE s.work_id = m.work_id AND s.source_id = m.source_id AND s.state = 'candidate');

-- name: DropMatchesSince :exec
DELETE FROM work_source_matches m WHERE m.work_id = @work_id AND m.checked_at >= @since
  AND NOT EXISTS (SELECT 1 FROM source_series s WHERE s.work_id = m.work_id AND s.source_id = m.source_id);

-- name: CancelWorkMatching :exec
-- Locked in ID order first, as by everything that locks several tasks.
UPDATE tasks SET state = 'cancelled', finished_at = now(), updated_at = now()
WHERE id = ANY(ARRAY(
    SELECT t.id FROM tasks t
    WHERE t.state = 'queued' AND t.kind IN ('match.work', 'match.source')
      AND (t.dedupe_key = 'match:' || @work_id::uuid OR starts_with(t.dedupe_key, 'match:' || @work_id::uuid || ':'))
    ORDER BY t.id FOR NO KEY UPDATE));
