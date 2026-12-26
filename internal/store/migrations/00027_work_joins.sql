-- +goose Up
-- Joining two works that became one (docs/joining.md). This only adds: no
-- existing row changes its meaning.
--
-- Locks: ACCESS EXCLUSIVE on chapter_files, SHARE on import_items, chapters,
-- progress and bookmarks, until the migration commits. The column is added
-- without rewriting the table; what takes time is building the indexes.

-- What was found to be one, what an admin decided and what was joined. The
-- work IDs have no foreign key: the joined work is deleted, and its row here
-- is the record of it.
CREATE TABLE work_joins (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kept_work_id    uuid NOT NULL,
    joined_work_id  uuid NOT NULL,
    kept_entry_id   text NOT NULL,
    joined_entry_id text NOT NULL,
    kept_title      text NOT NULL,
    joined_title    text NOT NULL,
    -- found: both works are there. asked: an admin (or the setting) wants
    -- them joined. apart: an admin wants to keep both. joined: done.
    state           text NOT NULL DEFAULT 'found' CHECK (state IN ('found', 'asked', 'apart', 'joined')),
    -- Why it isn't joined without an admin saying so; empty when it is safe.
    reasons         text[] NOT NULL DEFAULT '{}',
    -- Joined in spite of the reasons.
    forced          boolean NOT NULL DEFAULT false,
    decided_by      uuid REFERENCES users (id) ON DELETE SET NULL,
    found_at        timestamptz NOT NULL DEFAULT now(),
    checked_at      timestamptz NOT NULL DEFAULT now(),
    joined_at       timestamptz,
    -- When what follows a join (rebuilding the chapters) was done; until
    -- then it is done again after a restart.
    settled_at      timestamptz,
    CHECK (kept_work_id <> joined_work_id),
    CHECK ((state = 'joined') = (joined_at IS NOT NULL))
);
CREATE UNIQUE INDEX work_joins_joined_key ON work_joins (joined_work_id);
CREATE INDEX work_joins_kept_idx ON work_joins (kept_work_id);
CREATE INDEX work_joins_unsettled_idx ON work_joins (joined_at) WHERE state = 'joined' AND settled_at IS NULL;

-- The rows a join combined, replaced or took off, as they were: for repair by
-- whoever runs the server. It holds what people read, so it is never sent to
-- clients or logged, and a user's rows go with the user.
CREATE TABLE work_join_rows (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    join_id    uuid NOT NULL REFERENCES work_joins (id) ON DELETE CASCADE,
    user_id    uuid REFERENCES users (id) ON DELETE CASCADE,
    table_name text NOT NULL,
    side       text NOT NULL CHECK (side IN ('kept', 'joined')),
    data       jsonb NOT NULL
);
CREATE INDEX work_join_rows_join_idx ON work_join_rows (join_id);
CREATE INDEX work_join_rows_user_idx ON work_join_rows (user_id);

-- IDs of joined works and chapters keep resolving, for good.
CREATE TABLE work_aliases (
    old_id  uuid PRIMARY KEY,
    work_id uuid NOT NULL REFERENCES works (id) ON DELETE CASCADE
);
CREATE INDEX work_aliases_work_idx ON work_aliases (work_id);
CREATE TABLE chapter_aliases (
    old_id     uuid PRIMARY KEY,
    chapter_id uuid NOT NULL REFERENCES chapters (id) ON DELETE CASCADE
);
CREATE INDEX chapter_aliases_chapter_idx ON chapter_aliases (chapter_id);
-- And those of a copy both had, which an open reader may have chosen.
CREATE TABLE copy_aliases (
    old_id  uuid PRIMARY KEY,
    copy_id uuid NOT NULL REFERENCES source_chapters (id) ON DELETE CASCADE
);
CREATE INDEX copy_aliases_copy_idx ON copy_aliases (copy_id);

-- Where "Continue" starts from instead of the chapter read last, after a
-- join whose newest reading was behind. It counts until the user reads
-- something later than set_at.
CREATE TABLE continue_points (
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    work_id    uuid NOT NULL REFERENCES works (id) ON DELETE CASCADE,
    chapter_id uuid NOT NULL REFERENCES chapters (id) ON DELETE CASCADE,
    set_at     timestamptz NOT NULL,
    PRIMARY KEY (user_id, work_id)
);
CREATE INDEX continue_points_work_idx ON continue_points (work_id);
CREATE INDEX continue_points_chapter_idx ON continue_points (chapter_id);

-- Chapters that are no news to a follower, whatever their dates say: a join
-- brought them, and the user's own work had not announced them. not_new: no
-- "new" badge; not_update: not in the updates feed.
CREATE TABLE join_known_chapters (
    user_id    uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    chapter_id uuid NOT NULL REFERENCES chapters (id) ON DELETE CASCADE,
    not_new    boolean NOT NULL,
    not_update boolean NOT NULL,
    PRIMARY KEY (user_id, chapter_id)
);
CREATE INDEX join_known_chapters_chapter_idx ON join_known_chapters (chapter_id);

-- A chapter downloaded on both sides of a join keeps both files: one is
-- read, the other is a spare, so its name stays taken and it still moves
-- with its storage.
ALTER TABLE chapter_files ADD COLUMN spare boolean NOT NULL DEFAULT false;
ALTER TABLE chapter_files DROP CONSTRAINT chapter_files_chapter_id_key;
CREATE UNIQUE INDEX chapter_files_chapter_key ON chapter_files (chapter_id) WHERE NOT spare;
CREATE INDEX chapter_files_chapter_idx ON chapter_files (chapter_id);

-- A work's import items: for joins, and for deleting a work.
CREATE INDEX import_items_work_idx ON import_items (work_id);

-- Without these, finding a work's chapters, deleting a copy or a chapter, and
-- finding a work's readers each read a whole table: with 5,000 works, seconds
-- for one join.
CREATE INDEX chapters_work_idx ON chapters (work_id);
CREATE INDEX chapters_preferred_variant_idx ON chapters (preferred_variant_id) WHERE preferred_variant_id IS NOT NULL;
CREATE INDEX chapters_pinned_variant_idx ON chapters (pinned_variant_id) WHERE pinned_variant_id IS NOT NULL;
CREATE INDEX chapter_files_from_variant_idx ON chapter_files (from_variant_id) WHERE from_variant_id IS NOT NULL;
CREATE INDEX progress_chapter_idx ON progress (chapter_id);
CREATE INDEX progress_work_idx ON progress (work_id);
CREATE INDEX bookmarks_chapter_idx ON bookmarks (chapter_id);
CREATE INDEX bookmarks_work_idx ON bookmarks (work_id);

-- +goose Down
DROP INDEX bookmarks_work_idx;
DROP INDEX bookmarks_chapter_idx;
DROP INDEX progress_work_idx;
DROP INDEX progress_chapter_idx;
DROP INDEX chapter_files_from_variant_idx;
DROP INDEX chapters_pinned_variant_idx;
DROP INDEX chapters_preferred_variant_idx;
DROP INDEX chapters_work_idx;
-- Joined works stay joined; their old IDs stop resolving, and "Continue"
-- opens after the chapter read last. Spare files stay on disk but are no
-- longer known.
DROP INDEX import_items_work_idx;
DELETE FROM chapter_files WHERE spare;
DROP INDEX chapter_files_chapter_idx;
DROP INDEX chapter_files_chapter_key;
ALTER TABLE chapter_files ADD CONSTRAINT chapter_files_chapter_id_key UNIQUE (chapter_id);
ALTER TABLE chapter_files DROP COLUMN spare;
DROP TABLE join_known_chapters;
DROP TABLE continue_points;
DROP TABLE copy_aliases;
DROP TABLE chapter_aliases;
DROP TABLE work_aliases;
DROP TABLE work_join_rows;
DROP TABLE work_joins;
