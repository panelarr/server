-- Joining two works (docs/joining.md). "kept" stays, "joined" goes away.

-- name: ResolveWork :one
-- The work an old ID of a joined work now stands for.
SELECT work_id FROM work_aliases WHERE old_id = $1;

-- name: ResolveWorks :many
SELECT * FROM work_aliases WHERE old_id = ANY(@ids::uuid[]);

-- name: ResolveChapter :one
SELECT chapter_id FROM chapter_aliases WHERE old_id = $1;

-- name: ResolveChapters :many
SELECT * FROM chapter_aliases WHERE old_id = ANY(@ids::uuid[]);

-- name: ResolveCopies :many
SELECT * FROM copy_aliases WHERE old_id = ANY(@ids::uuid[]);

-- name: RepointCopyAliases :exec
UPDATE copy_aliases SET copy_id = m.new_id
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE copy_aliases.copy_id = m.old_id;

-- name: AddCopyAliases :exec
INSERT INTO copy_aliases (old_id, copy_id)
SELECT m.old_id, m.new_id FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m;

-- name: SetLockTimeout :exec
-- For the rest of the transaction. Below PostgreSQL's deadlock_timeout (1 s),
-- so that a join gives way before a reader is chosen to fail.
SELECT set_config('lock_timeout', @timeout::text, true);

-- name: LockJoinWorks :many
SELECT * FROM works WHERE id = ANY(@ids::uuid[]) ORDER BY id FOR UPDATE;

-- name: LockJoinTasks :many
-- The live tasks about either work, its series or its chapters. Locked, so
-- none starts: claiming skips locked tasks.
SELECT * FROM tasks
WHERE dedupe_key <> '' AND state IN ('queued', 'running') AND dedupe_key = ANY(ARRAY(
    SELECT 'match:' || w.id FROM works w WHERE w.id = ANY(@ids::uuid[])
    UNION ALL
    SELECT 'import.place.' || w.id FROM works w WHERE w.id = ANY(@ids::uuid[])
    UNION ALL
    SELECT 'match:' || w.id || ':' || s.id FROM works w CROSS JOIN sources s WHERE w.id = ANY(@ids::uuid[])
    UNION ALL
    SELECT 'update:' || s.id FROM source_series s WHERE s.work_id = ANY(@ids::uuid[])
    UNION ALL
    SELECT 'download:' || c.id FROM chapters c WHERE c.work_id = ANY(@ids::uuid[])))
ORDER BY id FOR UPDATE;

-- name: JoinBusy :one
-- What else must not run meanwhile: moving files while one of the works has
-- some, and an import with one of the works or their entries.
SELECT (EXISTS (
    SELECT 1 FROM tasks WHERE tasks.kind = 'storage.move' AND tasks.state = 'running'
      AND EXISTS (SELECT 1 FROM chapter_files JOIN chapters ON chapters.id = chapter_files.chapter_id
                  WHERE chapters.work_id = ANY(@ids::uuid[]))
) OR EXISTS (
    SELECT 1 FROM imports JOIN import_items ON import_items.import_id = imports.id
    WHERE imports.state IN ('previewing', 'applying')
      AND (import_items.work_id = ANY(@ids::uuid[]) OR import_items.entry_id = ANY(@entry_ids::text[]))
))::boolean AS busy;

-- name: LockJoinItems :many
SELECT import_id, idx FROM import_items WHERE work_id = ANY(@ids::uuid[]) ORDER BY import_id, idx FOR UPDATE;

-- name: JoinReaders :many
-- Everyone with something of their own on either work.
SELECT user_id FROM library_entries WHERE library_entries.work_id = ANY(@ids::uuid[])
UNION SELECT user_id FROM progress WHERE progress.work_id = ANY(@ids::uuid[])
UNION SELECT user_id FROM bookmarks WHERE bookmarks.work_id = ANY(@ids::uuid[])
ORDER BY user_id;

-- name: LockJoinChapters :many
-- After this, new progress and bookmarks on them wait, then fail on the
-- foreign key, and the caller looks the chapter up again.
SELECT * FROM chapters WHERE work_id = ANY(@ids::uuid[]) ORDER BY id FOR UPDATE;

-- name: LockJoinProgress :many
SELECT * FROM progress WHERE work_id = ANY(@ids::uuid[]) ORDER BY user_id, chapter_id FOR UPDATE;

-- name: LockJoinBookmarks :many
SELECT * FROM bookmarks WHERE work_id = ANY(@ids::uuid[]) ORDER BY user_id, chapter_id FOR UPDATE;

-- name: LockJoinHidden :many
-- Hiding a series again waits, then fails and is retried.
SELECT * FROM history_hidden WHERE work_id = ANY(@ids::uuid[]) ORDER BY user_id, work_id FOR UPDATE;

-- name: JoinKnownChapters :many
-- What earlier joins marked as no news on these works.
SELECT k.* FROM join_known_chapters k JOIN chapters c ON c.id = k.chapter_id WHERE c.work_id = ANY(@ids::uuid[]);

-- name: DropJoinKnownChapters :exec
DELETE FROM join_known_chapters k USING chapters c WHERE c.id = k.chapter_id AND c.work_id = @work_id;

-- name: AddJoinKnownChapters :exec
INSERT INTO join_known_chapters (user_id, chapter_id, not_new, not_update)
SELECT unnest(@user_ids::uuid[]), unnest(@chapter_ids::uuid[]), unnest(@not_new::boolean[]), unnest(@not_update::boolean[]);

-- name: JoinEntries :many
SELECT * FROM library_entries WHERE work_id = ANY(@ids::uuid[]) ORDER BY user_id, work_id;

-- name: LockJoinEntries :many
SELECT * FROM library_entries WHERE work_id = ANY(@ids::uuid[]) ORDER BY user_id, work_id FOR UPDATE;

-- name: LockJoinSeries :many
SELECT * FROM source_series WHERE work_id = ANY(@ids::uuid[]) ORDER BY id FOR UPDATE;

-- name: JoinContinuePoints :many
SELECT * FROM continue_points WHERE work_id = ANY(@ids::uuid[]) ORDER BY user_id, work_id FOR UPDATE;

-- name: JoinCopies :many
-- The copies both have of the same series, by their key at the source.
SELECT k.id AS kept_id, j.id AS joined_id, k.chapter_id AS kept_chapter, j.chapter_id AS joined_chapter
FROM source_chapters j JOIN source_chapters k ON k.key = j.key
WHERE j.source_series_id = @joined_series AND k.source_series_id = @kept_series
ORDER BY k.position, k.id;

-- name: UsersByID :many
SELECT * FROM users WHERE id = ANY(@ids::uuid[]);

-- name: RecordJoinWork :exec
INSERT INTO work_join_rows (join_id, table_name, side, data)
SELECT @join_id, 'works', CASE WHEN w.id = @kept THEN 'kept' ELSE 'joined' END, to_jsonb(w)
FROM works w WHERE w.id = ANY(ARRAY[@kept::uuid, @joined::uuid]);

-- name: RecordJoinUsers :exec
-- Rows that belong to a user: those of the joined work, and those of the
-- kept one that they are combined with.
INSERT INTO work_join_rows (join_id, user_id, table_name, side, data)
SELECT @join_id::uuid, x.user_id, x.table_name, x.side, x.data FROM (
    SELECT l.user_id, 'library_entries' AS table_name, CASE WHEN l.work_id = @kept THEN 'kept' ELSE 'joined' END AS side, to_jsonb(l) AS data
    FROM library_entries l WHERE l.work_id = ANY(ARRAY[@kept::uuid, @joined::uuid])
    UNION ALL
    SELECT h.user_id, 'history_hidden', CASE WHEN h.work_id = @kept THEN 'kept' ELSE 'joined' END, to_jsonb(h)
    FROM history_hidden h WHERE h.work_id = ANY(ARRAY[@kept::uuid, @joined::uuid])
    UNION ALL
    SELECT k.user_id, 'join_known_chapters', CASE WHEN ch.work_id = @kept THEN 'kept' ELSE 'joined' END, to_jsonb(k)
    FROM join_known_chapters k JOIN chapters ch ON ch.id = k.chapter_id WHERE ch.work_id = ANY(ARRAY[@kept::uuid, @joined::uuid])
    UNION ALL
    SELECT c.user_id, 'continue_points', CASE WHEN c.work_id = @kept THEN 'kept' ELSE 'joined' END, to_jsonb(c)
    FROM continue_points c WHERE c.work_id = ANY(ARRAY[@kept::uuid, @joined::uuid])
    UNION ALL
    SELECT r.user_id, 'reader_settings', CASE WHEN r.scope = 'work:' || @kept::uuid THEN 'kept' ELSE 'joined' END, to_jsonb(r)
    FROM reader_settings r WHERE r.scope = ANY(ARRAY['work:' || @kept::uuid, 'work:' || @joined::uuid])
    UNION ALL
    SELECT p.user_id, 'progress', 'joined', to_jsonb(p) FROM progress p WHERE p.work_id = @joined
    UNION ALL
    SELECT p.user_id, 'progress', 'kept', to_jsonb(p) FROM progress p WHERE p.work_id = @kept AND p.chapter_id = ANY(@twins::uuid[])
    UNION ALL
    SELECT b.user_id, 'bookmarks', 'joined', to_jsonb(b) FROM bookmarks b WHERE b.work_id = @joined
    UNION ALL
    SELECT b.user_id, 'bookmarks', 'kept', to_jsonb(b) FROM bookmarks b WHERE b.work_id = @kept AND b.chapter_id = ANY(@twins::uuid[])
) x;

-- name: RecordJoinShared :exec
-- Rows everyone shares. Of chapters and copies that only move, the ID is
-- enough: they don't change.
INSERT INTO work_join_rows (join_id, table_name, side, data)
SELECT @join_id::uuid, x.table_name, x.side, x.data FROM (
    SELECT 'source_series' AS table_name, CASE WHEN s.work_id = @kept THEN 'kept' ELSE 'joined' END AS side, to_jsonb(s) AS data
    FROM source_series s WHERE s.work_id = ANY(ARRAY[@kept::uuid, @joined::uuid])
    UNION ALL
    SELECT 'work_source_matches', CASE WHEN m.work_id = @kept THEN 'kept' ELSE 'joined' END, to_jsonb(m)
    FROM work_source_matches m WHERE m.work_id = ANY(ARRAY[@kept::uuid, @joined::uuid])
    UNION ALL
    SELECT 'work_source_details', 'joined', to_jsonb(d) FROM work_source_details d WHERE d.work_id = @joined
    UNION ALL
    SELECT 'chapters', CASE WHEN c.work_id = @kept THEN 'kept' ELSE 'joined' END, to_jsonb(c)
    FROM chapters c WHERE c.id = ANY(@merged_chapters::uuid[])
    UNION ALL
    SELECT 'chapters_moved', 'joined', jsonb_agg(c.id)
    FROM chapters c WHERE c.work_id = @joined AND c.id <> ALL(@merged_chapters::uuid[]) HAVING count(*) > 0
    UNION ALL
    SELECT 'source_chapters', 'joined', to_jsonb(sc) FROM source_chapters sc WHERE sc.id = ANY(@merged_copies::uuid[])
    UNION ALL
    SELECT 'chapter_files', 'joined', to_jsonb(f)
    FROM chapter_files f WHERE f.chapter_id = ANY(@merged_chapters::uuid[])
      AND f.chapter_id IN (SELECT c.id FROM chapters c WHERE c.work_id = @joined)
    UNION ALL
    SELECT 'import_items', 'joined', jsonb_build_object('import_id', i.import_id, 'idx', i.idx, 'entry_id', i.entry_id)
    FROM import_items i WHERE i.work_id = @joined
) x;

-- name: SetJoinedSeries :exec
-- A series both had: how it stands after the join.
UPDATE source_series k SET state = @state, origin = @origin, priority = @priority,
    checked_at = GREATEST(k.checked_at, j.checked_at), listed_at = GREATEST(k.listed_at, j.listed_at),
    check_error = CASE WHEN j.checked_at > k.checked_at THEN j.check_error ELSE k.check_error END, updated_at = now()
FROM source_series j WHERE k.id = @kept_id AND j.id = @joined_id;

-- name: RepointChapterCopies :exec
-- Chapters and files that name a copy which becomes another one.
UPDATE chapters SET
    preferred_variant_id = COALESCE((SELECT x.new_id FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS x WHERE x.old_id = preferred_variant_id), preferred_variant_id),
    pinned_variant_id = COALESCE((SELECT x.new_id FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS x WHERE x.old_id = pinned_variant_id), pinned_variant_id)
WHERE chapters.work_id = @joined AND (preferred_variant_id = ANY(@old_ids::uuid[]) OR pinned_variant_id = ANY(@old_ids::uuid[]));

-- name: RepointFileCopies :exec
UPDATE chapter_files SET from_variant_id = m.new_id
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE chapter_files.from_variant_id = m.old_id
  AND chapter_files.chapter_id IN (SELECT chapters.id FROM chapters WHERE chapters.work_id = @joined);

-- name: CombineCopies :exec
-- The same copy on both sides: whether it is still listed as the later check
-- found it.
UPDATE source_chapters k SET
    present = CASE WHEN j.last_seen_at > k.last_seen_at THEN j.present ELSE k.present END,
    first_seen_at = LEAST(k.first_seen_at, j.first_seen_at), last_seen_at = GREATEST(k.last_seen_at, j.last_seen_at),
    announce = k.announce AND j.announce, chapter_id = COALESCE(k.chapter_id, j.chapter_id)
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
JOIN source_chapters j ON j.id = m.old_id
WHERE k.id = m.new_id;

-- name: DeleteCopies :exec
DELETE FROM source_chapters WHERE id = ANY(@ids::uuid[]);

-- name: MoveCopies :exec
UPDATE source_chapters SET source_series_id = @kept_series WHERE source_series_id = @joined_series;

-- name: DeleteSeries :exec
DELETE FROM source_series WHERE id = $1;

-- name: MoveSeries :exec
UPDATE source_series SET work_id = @kept, state = @state, updated_at = now() WHERE id = @id;

-- name: SetExtraKeys :exec
UPDATE chapters SET extra_key = 'v:' || m.new_id
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE chapters.work_id = @joined AND chapters.number IS NULL AND chapters.extra_key = 'v:' || m.old_id;

-- name: CombineChapters :exec
UPDATE chapters k SET
    available = k.available OR j.available,
    preferred_variant_id = CASE WHEN k.available THEN k.preferred_variant_id ELSE COALESCE(j.preferred_variant_id, k.preferred_variant_id) END,
    reason = CASE WHEN k.available THEN k.reason ELSE j.reason END,
    pinned_variant_id = COALESCE(k.pinned_variant_id, j.pinned_variant_id),
    created_at = LEAST(k.created_at, j.created_at), appeared_at = LEAST(k.appeared_at, j.appeared_at), updated_at = now()
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
JOIN chapters j ON j.id = m.old_id
WHERE k.id = m.new_id;

-- name: RepointCopiesOfChapters :exec
UPDATE source_chapters SET chapter_id = m.new_id
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE source_chapters.chapter_id = m.old_id;

-- name: CombineFiles :exec
-- The kept chapter's file is read, the other becomes a spare.
UPDATE chapter_files f SET chapter_id = m.new_id,
    spare = f.spare OR EXISTS (SELECT 1 FROM chapter_files k WHERE k.chapter_id = m.new_id AND NOT k.spare)
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE f.chapter_id = m.old_id;

-- name: CombineProgress :exec
-- Read on either side is read, the later time counts. The page is the newer
-- reading's, or while neither finished the chapter the further one's (as a
-- share of the pages when both counts are known: copies differ).
INSERT INTO progress AS k (user_id, chapter_id, work_id, page, pages, completed, updated_at)
SELECT j.user_id, m.new_id, @kept, j.page, j.pages, j.completed, j.updated_at
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
JOIN progress j ON j.chapter_id = m.old_id
ON CONFLICT (user_id, chapter_id) DO UPDATE SET
    (page, pages) = (SELECT CASE WHEN t.other THEN EXCLUDED.page ELSE k.page END, CASE WHEN t.other THEN EXCLUDED.pages ELSE k.pages END
        FROM (SELECT CASE
            WHEN k.completed OR EXCLUDED.completed THEN EXCLUDED.updated_at > k.updated_at
            WHEN k.pages IS NOT NULL AND EXCLUDED.pages IS NOT NULL
                THEN EXCLUDED.page::float8 / EXCLUDED.pages > k.page::float8 / k.pages
            ELSE EXCLUDED.page > k.page END AS other) t),
    completed = k.completed OR EXCLUDED.completed,
    updated_at = GREATEST(k.updated_at, EXCLUDED.updated_at);

-- name: CombineBookmarks :exec
INSERT INTO bookmarks AS k (user_id, chapter_id, work_id, created_at)
SELECT j.user_id, m.new_id, @kept, j.created_at
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
JOIN bookmarks j ON j.chapter_id = m.old_id
ON CONFLICT (user_id, chapter_id) DO UPDATE SET created_at = LEAST(k.created_at, EXCLUDED.created_at);

-- name: RepointChapterAliases :exec
UPDATE chapter_aliases SET chapter_id = m.new_id
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE chapter_aliases.chapter_id = m.old_id;

-- name: AddChapterAliases :exec
INSERT INTO chapter_aliases (old_id, chapter_id)
SELECT m.old_id, m.new_id FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m;

-- name: DropCombinedProgress :exec
-- What CombineProgress copied.
DELETE FROM progress WHERE work_id = @joined AND chapter_id = ANY(@ids::uuid[]);

-- name: DropCombinedBookmarks :exec
DELETE FROM bookmarks WHERE work_id = @joined AND chapter_id = ANY(@ids::uuid[]);

-- name: DropJoinedContinuePoints :exec
DELETE FROM continue_points WHERE work_id = @joined;

-- name: DeleteCombinedChapters :execrows
DELETE FROM chapters WHERE work_id = @joined AND id = ANY(@ids::uuid[]);

-- name: MoveChapters :exec
UPDATE chapters SET work_id = @kept WHERE work_id = @joined;

-- name: MoveProgress :exec
UPDATE progress SET work_id = @kept WHERE work_id = @joined;

-- name: MoveBookmarks :exec
UPDATE bookmarks SET work_id = @kept WHERE work_id = @joined;

-- name: PutJoinedEntry :exec
INSERT INTO library_entries (user_id, work_id, added_at, seen_at, auto_download)
VALUES (@user_id, @work_id, @added_at, @seen_at, @auto_download)
ON CONFLICT (user_id, work_id) DO UPDATE SET added_at = EXCLUDED.added_at, seen_at = EXCLUDED.seen_at,
    auto_download = EXCLUDED.auto_download;

-- name: DropJoinedEntries :exec
DELETE FROM library_entries WHERE work_id = @joined;

-- name: CombineHidden :exec
INSERT INTO history_hidden AS k (user_id, work_id, before)
SELECT j.user_id, @kept, j.before FROM history_hidden j WHERE j.work_id = @joined
ON CONFLICT (user_id, work_id) DO UPDATE SET before = GREATEST(k.before, EXCLUDED.before);

-- name: DropJoinedHidden :exec
DELETE FROM history_hidden WHERE work_id = @joined;

-- name: CombineReaderSettings :exec
INSERT INTO reader_settings AS k (user_id, scope, settings, updated_at)
SELECT j.user_id, 'work:' || @kept::uuid, j.settings, j.updated_at FROM reader_settings j WHERE j.scope = 'work:' || @joined::uuid
ON CONFLICT (user_id, scope) DO UPDATE SET settings = EXCLUDED.settings, updated_at = EXCLUDED.updated_at
WHERE EXCLUDED.updated_at > k.updated_at;

-- name: DropJoinedReaderSettings :exec
DELETE FROM reader_settings WHERE scope = 'work:' || @joined::uuid;

-- name: CombineMatches :exec
INSERT INTO work_source_matches (work_id, source_id, status, message, queries, checked_at)
SELECT @kept, j.source_id, j.status, j.message, j.queries, j.checked_at FROM work_source_matches j WHERE j.work_id = @joined
ON CONFLICT (work_id, source_id) DO NOTHING;

-- name: DropJoinedMatches :exec
DELETE FROM work_source_matches WHERE work_id = @joined;

-- name: MatchAttached :exec
-- A source with an attached series is matched, whatever a match said.
UPDATE work_source_matches m SET status = 'matched', message = 'attached ' || s.title
FROM source_series s
WHERE m.work_id = @kept AND s.work_id = m.work_id AND s.source_id = m.source_id AND s.state = 'attached' AND m.status <> 'matched';

-- name: MoveImportItems :exec
UPDATE import_items SET work_id = @kept::uuid, entry_id = @kept_entry WHERE work_id = @joined::uuid;

-- name: RepointTask :execrows
-- A live task about what was joined, now about what stayed. Nothing when
-- the same task is live there already.
UPDATE tasks SET dedupe_key = @dedupe_key, payload = tasks.payload || @payload::jsonb, updated_at = now()
WHERE tasks.id = @id AND NOT EXISTS (
    SELECT 1 FROM tasks o WHERE o.dedupe_key = @dedupe_key AND o.state IN ('queued', 'running') AND o.id <> tasks.id);

-- name: LockOldDownloads :exec
-- What RepointOldDownloads changes, locked first in ID order, as by
-- everything that locks several tasks: finished ones may be pruned meanwhile.
SELECT id FROM tasks
WHERE kind = 'download.chapter' AND (state NOT IN ('queued', 'running') OR dedupe_key = '')
    AND payload->>'chapter_id' = ANY((@old_ids::uuid[])::text[])
ORDER BY id FOR UPDATE;

-- name: RepointOldDownloads :exec
-- Finished and failed downloads, so they stay listed and can be retried. Also
-- those that have freed their key and are about to end; they stay without one.
UPDATE tasks SET payload = tasks.payload || jsonb_build_object('chapter_id', m.new_id),
    dedupe_key = CASE WHEN tasks.dedupe_key = '' THEN '' ELSE 'download:' || m.new_id END, updated_at = tasks.updated_at
FROM (SELECT unnest(@old_ids::uuid[]) AS old_id, unnest(@new_ids::uuid[]) AS new_id) AS m
WHERE tasks.kind = 'download.chapter' AND (tasks.state NOT IN ('queued', 'running') OR tasks.dedupe_key = '')
    AND tasks.payload->>'chapter_id' = m.old_id::text;

-- name: SetContinuePoint :exec
INSERT INTO continue_points (user_id, work_id, chapter_id, set_at) VALUES (@user_id, @work_id, @chapter_id, now())
ON CONFLICT (user_id, work_id) DO UPDATE SET chapter_id = EXCLUDED.chapter_id, set_at = EXCLUDED.set_at;

-- name: DropContinuePoint :exec
DELETE FROM continue_points WHERE user_id = @user_id AND work_id = @work_id;

-- name: ContinuePoints :many
SELECT * FROM continue_points WHERE user_id = @user_id AND work_id = ANY(@work_ids::uuid[]);

-- name: RepointWorkAliases :exec
UPDATE work_aliases SET work_id = @kept WHERE work_id = @joined;

-- name: AddWorkAlias :exec
INSERT INTO work_aliases (old_id, work_id) VALUES (@old_id, @work_id);

-- name: JoinLeftovers :one
-- What still points at the joined work: it isn't deleted then, as the rows
-- would go with it.
SELECT (SELECT count(*) FROM library_entries WHERE library_entries.work_id = @joined)
     + (SELECT count(*) FROM source_series WHERE source_series.work_id = @joined)
     + (SELECT count(*) FROM work_source_matches WHERE work_source_matches.work_id = @joined)
     + (SELECT count(*) FROM chapters WHERE chapters.work_id = @joined)
     + (SELECT count(*) FROM progress WHERE progress.work_id = @joined)
     + (SELECT count(*) FROM bookmarks WHERE bookmarks.work_id = @joined)
     + (SELECT count(*) FROM history_hidden WHERE history_hidden.work_id = @joined)
     + (SELECT count(*) FROM continue_points WHERE continue_points.work_id = @joined)
     + (SELECT count(*) FROM work_aliases WHERE work_aliases.work_id = @joined)
     + (SELECT count(*) FROM work_joins WHERE state = 'apart' AND @joined IN (kept_work_id, joined_work_id))
     + (SELECT count(*) FROM import_items WHERE import_items.work_id = @joined) AS rows;

-- name: DeleteWork :execrows
DELETE FROM works WHERE id = $1;

-- name: FoundJoin :one
-- Records that two works became one; again, it only refreshes the pair.
INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title)
VALUES (@kept_work_id, @joined_work_id, @kept_entry_id, @joined_entry_id, @kept_title, @joined_title)
ON CONFLICT (joined_work_id) WHERE state <> 'apart' DO UPDATE SET kept_work_id = EXCLUDED.kept_work_id, kept_entry_id = EXCLUDED.kept_entry_id,
    joined_entry_id = EXCLUDED.joined_entry_id, kept_title = EXCLUDED.kept_title, joined_title = EXCLUDED.joined_title, checked_at = now()
WHERE work_joins.state <> 'joined'
RETURNING *;

-- name: DropOtherJoins :exec
-- Open pairs that the pair found now takes the place of: the joined work with
-- another one, and the same two the other way round. What was asked for them
-- wasn't asked for this one.
DELETE FROM work_joins WHERE state IN ('found', 'asked')
  AND (joined_work_id = @joined AND kept_work_id <> @kept OR joined_work_id = @kept AND kept_work_id = @joined);

-- name: LockJoin :one
SELECT * FROM work_joins WHERE id = $1 FOR UPDATE;

-- name: GetJoin :one
SELECT * FROM work_joins WHERE id = $1;

-- name: SetJoinReasons :exec
-- Listing looks at pairs again, mostly to find nothing new: then nothing is
-- written.
-- The revision covers the reasons.
UPDATE work_joins SET reasons = @reasons, revision = @revision, changed_at = coalesce(sqlc.narg('changed_at')::timestamptz, now()), checked_at = now()
WHERE id = @id AND state <> 'joined' AND revision <> @revision;

-- name: FinishJoin :exec
UPDATE work_joins SET state = 'joined', reasons = @reasons, forced = @forced, joined_at = now() WHERE id = @id;

-- name: FollowJoin :exec
-- Pairs that were waiting to be joined into the work that is gone now.
UPDATE work_joins SET kept_work_id = @kept, kept_entry_id = @kept_entry, kept_title = @kept_title, revision = '', changed_at = now()
WHERE state IN ('found', 'asked') AND kept_work_id = @joined AND joined_work_id <> @kept;

-- name: ExpectJoin :exec
-- Pairs of the same "join all" with one of the two works: this join, asked for
-- along with them, doesn't count as a change of them.
UPDATE work_joins SET ask_revision = ''
WHERE state = 'asked' AND task_id = @task_id AND id <> @id AND NOT ask_force AND ask_revision = revision
  AND (kept_work_id IN (@kept, @joined) OR joined_work_id IN (@kept, @joined));

-- name: DropDoubleApart :exec
-- Works that are kept apart from both sides: one decision is enough.
DELETE FROM work_joins j WHERE j.state = 'apart' AND @joined::uuid IN (j.kept_work_id, j.joined_work_id) AND EXISTS (
    SELECT 1 FROM work_joins k WHERE k.state = 'apart' AND @kept::uuid IN (k.kept_work_id, k.joined_work_id)
      AND (CASE WHEN k.kept_work_id = @kept THEN k.joined_work_id ELSE k.kept_work_id END)
        = (CASE WHEN j.kept_work_id = @joined THEN j.joined_work_id ELSE j.kept_work_id END));

-- name: FollowApart :exec
-- What was kept apart from the work that is gone now is kept apart from the
-- one that has its things.
UPDATE work_joins SET revision = '', changed_at = now(),
    kept_work_id = CASE WHEN kept_work_id = @joined THEN @kept ELSE kept_work_id END,
    kept_entry_id = CASE WHEN kept_work_id = @joined THEN @kept_entry ELSE kept_entry_id END,
    kept_title = CASE WHEN kept_work_id = @joined THEN @kept_title ELSE kept_title END,
    joined_work_id = CASE WHEN joined_work_id = @joined THEN @kept ELSE joined_work_id END,
    joined_entry_id = CASE WHEN joined_work_id = @joined THEN @kept_entry ELSE joined_entry_id END,
    joined_title = CASE WHEN joined_work_id = @joined THEN @kept_title ELSE joined_title END
WHERE state = 'apart' AND @joined::uuid IN (kept_work_id, joined_work_id);

-- name: DropApartJoins :exec
-- Open pairs of a work that are kept apart by now.
DELETE FROM work_joins j WHERE j.state IN ('found', 'asked') AND @work_id::uuid IN (j.kept_work_id, j.joined_work_id) AND EXISTS (
    SELECT 1 FROM work_joins a WHERE a.state = 'apart'
      AND least(a.kept_work_id, a.joined_work_id) = least(j.kept_work_id, j.joined_work_id)
      AND greatest(a.kept_work_id, a.joined_work_id) = greatest(j.kept_work_id, j.joined_work_id));

-- name: DropReversedJoin :exec
-- The same pair found the other way round.
DELETE FROM work_joins WHERE state IN ('found', 'asked') AND kept_work_id = @joined AND joined_work_id = @kept;

-- name: DropJoin :exec
DELETE FROM work_joins WHERE id = @id AND state <> 'joined';

-- name: UnsettledJoins :many
SELECT * FROM work_joins WHERE state = 'joined' AND settled_at IS NULL ORDER BY joined_at;

-- name: SettleJoin :exec
UPDATE work_joins SET settled_at = now() WHERE id = $1;

-- Finding pairs and asking for joins. A pair is "current" while both works
-- are there with the entries it was found with; a work without an entry, which
-- a person matched to the other one's, has '' there. An "asked" pair whose task
-- has ended counts as found. Whoever adds, repoints or decides about a pair
-- holds the locks of its works, as a join does: so there is never an open pair
-- of two works that are kept apart.

-- name: CountWorks :one
-- Those the pass asks the catalogue about: works without an entry have none
-- that could be merged.
SELECT count(*) FROM works WHERE meta_entry_id IS NOT NULL;

-- name: WorksAfter :many
SELECT * FROM works WHERE id > @after AND meta_entry_id IS NOT NULL ORDER BY id LIMIT @lim;

-- name: WorkOfEntry :one
SELECT * FROM works WHERE meta_entry_id = @meta_entry_id::text;

-- name: KeptApart :one
SELECT EXISTS (SELECT 1 FROM work_joins WHERE state = 'apart'
    AND least(kept_work_id, joined_work_id) = least(@a::uuid, @b::uuid) AND greatest(kept_work_id, joined_work_id) = greatest(@a::uuid, @b::uuid));

-- name: ApartFromThird :one
-- Whether one of two works is kept apart from a third and the other isn't.
SELECT EXISTS (
    SELECT 1 FROM work_joins WHERE state = 'apart' AND (kept_work_id = ANY(@ids::uuid[])) <> (joined_work_id = ANY(@ids::uuid[]))
    GROUP BY CASE WHEN kept_work_id = ANY(@ids::uuid[]) THEN joined_work_id ELSE kept_work_id END
    HAVING count(*) = 1);

-- name: RefreshApart :one
-- Two works that are kept apart were found to be one again: only which of them
-- would stay may have changed.
UPDATE work_joins SET kept_work_id = @kept, joined_work_id = @joined, kept_entry_id = @kept_entry_id, joined_entry_id = @joined_entry_id,
    kept_title = @kept_title, joined_title = @joined_title, checked_at = now()
WHERE state = 'apart' AND least(kept_work_id, joined_work_id) = least(@kept::uuid, @joined::uuid)
  AND greatest(kept_work_id, joined_work_id) = greatest(@kept::uuid, @joined::uuid)
RETURNING *;

-- name: DropResolvedJoin :exec
-- The work's entry isn't another work's any more. A pair that a person made
-- of a work without an entry has none to go by.
DELETE FROM work_joins WHERE joined_work_id = $1 AND joined_entry_id <> '' AND state NOT IN ('joined', 'apart');

-- name: RenameJoinEntry :exec
-- A work that stays has moved on to a newer entry, so what was merged into
-- the old one is merged into this one. Works kept apart stay so whichever of
-- them moves.
UPDATE work_joins SET
    kept_entry_id = CASE WHEN kept_work_id = @work_id THEN @entry_id ELSE kept_entry_id END,
    joined_entry_id = CASE WHEN joined_work_id = @work_id THEN @entry_id ELSE joined_entry_id END
WHERE state <> 'joined' AND kept_work_id = @work_id OR state = 'apart' AND joined_work_id = @work_id;

-- name: ListJoins :many
SELECT sqlc.embed(j),
       (CASE WHEN j.state = 'asked' AND t.id IS NULL THEN 'found' ELSE j.state END)::text AS effective,
       coalesce(k.title, j.kept_title) AS kept_now,
       coalesce(o.title, j.joined_title) AS joined_now,
       coalesce(j.joined_at, j.found_at)::timestamptz AS sorted_at
FROM work_joins j
LEFT JOIN tasks t ON t.id = j.task_id AND t.state IN ('queued', 'running')
LEFT JOIN works k ON k.id = j.kept_work_id AND (k.meta_entry_id = j.kept_entry_id OR j.state = 'apart')
LEFT JOIN works o ON o.id = j.joined_work_id AND (coalesce(o.meta_entry_id, '') = j.joined_entry_id OR j.state = 'apart')
WHERE (j.state = 'joined' OR (k.id IS NOT NULL AND o.id IS NOT NULL))
  AND CASE @filter::text
        WHEN 'joined' THEN j.state = 'joined'
        WHEN 'apart' THEN j.state = 'apart'
        WHEN 'queued' THEN j.state = 'asked' AND t.id IS NOT NULL
        WHEN 'safe' THEN (j.state = 'found' OR j.state = 'asked' AND t.id IS NULL) AND j.reasons = '{}'
        WHEN 'held' THEN (j.state = 'found' OR j.state = 'asked' AND t.id IS NULL) AND j.reasons <> '{}'
        ELSE j.state IN ('found', 'asked')
      END
  AND (sqlc.narg('before_at')::timestamptz IS NULL
       OR (coalesce(j.joined_at, j.found_at), j.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::uuid))
ORDER BY coalesce(j.joined_at, j.found_at) DESC, j.id DESC
LIMIT @lim;

-- name: CountJoins :one
SELECT count(*) FILTER (WHERE (j.state = 'found' OR j.state = 'asked' AND t.id IS NULL) AND j.reasons = '{}') AS safe,
       count(*) FILTER (WHERE (j.state = 'found' OR j.state = 'asked' AND t.id IS NULL) AND j.reasons <> '{}') AS held,
       count(*) FILTER (WHERE j.state = 'asked' AND t.id IS NOT NULL) AS queued,
       count(*) FILTER (WHERE j.state = 'apart') AS apart,
       count(*) FILTER (WHERE j.state = 'joined') AS joined
FROM work_joins j
LEFT JOIN tasks t ON t.id = j.task_id AND t.state IN ('queued', 'running')
LEFT JOIN works k ON k.id = j.kept_work_id AND (k.meta_entry_id = j.kept_entry_id OR j.state = 'apart')
LEFT JOIN works o ON o.id = j.joined_work_id AND (coalesce(o.meta_entry_id, '') = j.joined_entry_id OR j.state = 'apart')
WHERE j.state = 'joined' OR (k.id IS NOT NULL AND o.id IS NOT NULL);

-- name: JoinSides :many
-- What each work has, as numbers: never who.
SELECT w.id, (w.meta_entry_id IS NULL)::boolean AS unmatched,
       (SELECT count(*) FROM library_entries e WHERE e.work_id = w.id) AS followers,
       (SELECT count(*) FROM chapters c WHERE c.work_id = w.id) AS chapters,
       (SELECT count(*) FROM chapters c JOIN chapter_files f ON f.chapter_id = c.id WHERE c.work_id = w.id) AS files,
       (SELECT count(*) FROM source_series s WHERE s.work_id = w.id AND s.state = 'attached') AS sources
FROM works w WHERE w.id = ANY(@ids::uuid[]);

-- name: AskJoin :exec
UPDATE work_joins SET state = 'asked', task_id = @task_id, ask_force = @force, ask_revision = @revision,
    automatic = false, problem = '', decided_by = sqlc.narg('decided_by')
WHERE id = @id AND state IN ('found', 'asked');

-- name: AskSafeJoins :execrows
-- Every current pair nothing speaks against and no admin has asked for yet:
-- an admin takes over what the setting queued. Asked for from a list, a pair
-- counts as it was then (found_before, and its revision). The setting leaves
-- out those that failed before, works without an entry (that these are one is a
-- person's word only) and works that the server matched by itself (nobody
-- said what they are). GiveTaskJoins then names their task, in the same
-- transaction.
UPDATE work_joins j SET state = 'asked', task_id = NULL, ask_force = false,
    ask_revision = CASE WHEN sqlc.narg('found_before')::timestamptz IS NULL THEN '' ELSE j.revision END,
    automatic = @automatic, problem = '', decided_by = sqlc.narg('decided_by')
WHERE (j.state = 'found' OR j.state = 'asked' AND (j.automatic AND NOT @automatic
           OR NOT EXISTS (SELECT 1 FROM tasks t WHERE t.id = j.task_id AND t.state IN ('queued', 'running'))))
  AND j.reasons = '{}'
  AND (NOT @automatic::boolean OR j.problem <> 'failed' AND j.joined_entry_id <> ''
    AND NOT EXISTS (SELECT 1 FROM work_entry_matches m
        WHERE m.work_id IN (j.kept_work_id, j.joined_work_id) AND m.automatic))
  AND (sqlc.narg('found_before')::timestamptz IS NULL OR j.changed_at <= sqlc.narg('found_before')::timestamptz AND j.revision <> '')
  AND EXISTS (SELECT 1 FROM works k WHERE k.id = j.kept_work_id AND k.meta_entry_id = j.kept_entry_id)
  AND EXISTS (SELECT 1 FROM works o WHERE o.id = j.joined_work_id AND coalesce(o.meta_entry_id, '') = j.joined_entry_id);

-- name: GiveTaskJoins :exec
UPDATE work_joins SET task_id = @task_id WHERE state = 'asked' AND task_id IS NULL;

-- name: TaskJoins :many
SELECT * FROM work_joins WHERE task_id = @task_id AND state = 'asked' ORDER BY found_at, id;

-- name: TaskJoinCounts :one
SELECT count(*) AS total,
       count(*) FILTER (WHERE state <> 'asked') AS done,
       count(*) FILTER (WHERE state = 'joined') AS joined
FROM work_joins WHERE task_id = @task_id;

-- name: LeaveJoin :exec
-- An attempt that joined nothing and isn't tried again.
UPDATE work_joins SET state = 'found', problem = @problem WHERE id = @id AND state = 'asked' AND task_id = @task_id;

-- name: SetJoinApart :exec
UPDATE work_joins SET state = 'apart', task_id = NULL, problem = '', decided_by = sqlc.narg('decided_by')
WHERE id = @id AND state IN ('found', 'asked');

-- name: UnsetJoinApart :execrows
-- Open again, unless the joined work was found to be one with another since.
UPDATE work_joins a SET state = 'found', revision = '', changed_at = now(), decided_by = sqlc.narg('decided_by')
-- One whose first work has no entry any more isn't a pair.
WHERE a.id = @id AND a.state = 'apart' AND a.kept_entry_id <> '' AND NOT EXISTS (
    SELECT 1 FROM work_joins o WHERE o.joined_work_id = a.joined_work_id AND o.state <> 'apart');

-- name: DropApart :exec
DELETE FROM work_joins WHERE id = @id AND state = 'apart';

-- name: JoinClock :one
-- The time pairs are found and changed by.
SELECT clock_timestamp()::timestamptz;
