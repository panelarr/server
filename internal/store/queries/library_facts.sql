-- What an expression can ask about each work of a user's library, with the
-- numbers of GET /library (reader.LibraryStats, NewChaptersForUser,
-- CountBookmarks): a change there belongs here too. library.Matches puts them
-- together, in one snapshot, and asks only for what the expression names.
--
-- Each query reads a table once for the whole library. They take the user and
-- no list of works on purpose: with a list, a cached plan expects ten works and
-- looks each up, which takes minutes for 10,000. One query for everything
-- joins a million chapters with all else and takes seconds, as its hash tables
-- don't fit in work_mem; raising that fails where /dev/shm is small.

-- name: LibraryFacts :many
-- By title, as GET /library. Content filters run in Go.
SELECT sqlc.embed(works), e.added_at, e.auto_download, coalesce(m.bookmarks, 0)::bigint AS bookmarks
FROM library_entries e
JOIN works ON works.id = e.work_id
LEFT JOIN (SELECT work_id, count(*) AS bookmarks FROM bookmarks b WHERE b.user_id = @user_id GROUP BY work_id) m ON m.work_id = e.work_id
WHERE e.user_id = @user_id
ORDER BY works.sort_title, works.id;

-- name: LibraryReading :many
-- The works the user has started. A time that isn't known is the epoch, here
-- and below.
SELECT work_id, max(updated_at)::timestamptz AS last_read_at
FROM progress WHERE user_id = @user_id GROUP BY work_id;

-- name: LibraryAvailable :many
-- The available chapters of each work.
SELECT c.work_id, count(*) AS chapters,
    count(*) FILTER (WHERE c.created_at > e.seen_at AND k.chapter_id IS NULL) AS new_chapters,
    coalesce(max(c.appeared_at), 'epoch')::timestamptz AS last_updated_at
FROM library_entries e
JOIN chapters c ON c.work_id = e.work_id
LEFT JOIN join_known_chapters k ON k.user_id = @user_id AND k.chapter_id = c.id AND k.not_new
WHERE e.user_id = @user_id AND c.available
GROUP BY c.work_id;

-- name: LibraryReadingGone :many
-- LibraryReading, and how many of the finished chapters no source lists any
-- more. Those are few, so taking them off is much faster than looking up every
-- finished chapter.
SELECT p.work_id, max(p.updated_at)::timestamptz AS last_read_at, count(*) FILTER (WHERE p.completed) AS finished,
    count(c.id) FILTER (WHERE p.completed) AS gone,
    coalesce(max(c.appeared_at) FILTER (WHERE p.completed), 'epoch')::timestamptz AS last_updated_at
FROM progress p LEFT JOIN chapters c ON c.id = p.chapter_id AND NOT c.available
WHERE p.user_id = @user_id
GROUP BY p.work_id;

-- name: LibraryReleased :many
-- When the newest available chapter of each work came out.
SELECT c.work_id, max(coalesce(v.uploaded_at, c.created_at))::timestamptz AS latest_chapter_at
FROM library_entries e
JOIN chapters c ON c.work_id = e.work_id
LEFT JOIN source_chapters v ON v.id = c.preferred_variant_id
WHERE e.user_id = @user_id AND c.available
GROUP BY c.work_id;

-- name: LibraryDownloaded :many
SELECT c.work_id, count(*) AS downloaded
FROM library_entries e
JOIN chapters c ON c.work_id = e.work_id
JOIN chapter_files f ON f.chapter_id = c.id AND NOT f.spare
WHERE e.user_id = @user_id
GROUP BY c.work_id;

-- name: LibraryUsers :many
SELECT DISTINCT user_id FROM library_entries;
