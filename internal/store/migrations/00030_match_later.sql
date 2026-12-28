-- +goose Up
-- Matching a work that was added without a metadata entry later
-- (docs/matching.md). Only new tables and columns: no existing row changes.

-- Works that got their entry later, for as long as that can be taken back.
CREATE TABLE work_entry_matches (
    work_id     uuid PRIMARY KEY REFERENCES works (id) ON DELETE CASCADE,
    -- The entry as it was matched; the work follows it when it is merged.
    entry_id    text NOT NULL,
    -- Matched by the server itself, not by a person.
    automatic   boolean NOT NULL,
    matched_by  uuid REFERENCES users (id) ON DELETE SET NULL,
    matched_at  timestamptz NOT NULL DEFAULT now(),
    -- The series attached at that time: those that matching attached since
    -- are there because of the entry.
    attached    uuid[] NOT NULL DEFAULT '{}',
    -- Who had the work in their library at that time: adding it again doesn't
    -- count as adding it since.
    had         uuid[] NOT NULL DEFAULT '{}',
    -- Somebody else put the work into their library since.
    added_since boolean NOT NULL DEFAULT false
);

-- Entries that may be the work, and those a person said it isn't.
CREATE TABLE work_entry_suggestions (
    work_id        uuid NOT NULL REFERENCES works (id) ON DELETE CASCADE,
    entry_id       text NOT NULL,
    rejected       boolean NOT NULL DEFAULT false,
    -- What the catalogue said about the entry (a summary), to show it
    -- without asking again; the rating decides who may see it.
    entry          jsonb NOT NULL DEFAULT '{}',
    content_rating text NOT NULL DEFAULT 'unknown',
    score          real NOT NULL DEFAULT 0,
    matched_title  text NOT NULL DEFAULT '',
    authors_match  boolean,
    found_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (work_id, entry_id)
);

-- Matches somebody asked for that aren't done: only an admin may decide, or the
-- two works are about to be joined.
CREATE TABLE work_entry_requests (
    work_id        uuid PRIMARY KEY REFERENCES works (id) ON DELETE CASCADE,
    entry_id       text NOT NULL,
    entry          jsonb NOT NULL DEFAULT '{}',
    content_rating text NOT NULL DEFAULT 'unknown',
    asked_by       uuid REFERENCES users (id) ON DELETE SET NULL,
    asked_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX work_entry_requests_asked_idx ON work_entry_requests (asked_at, work_id);

-- When the catalogue was last asked about the work, how often without a
-- match, and when it may be asked again.
ALTER TABLE work_source_details
    ADD COLUMN asked_at  timestamptz,
    ADD COLUMN ask_after timestamptz NOT NULL DEFAULT now(),
    ADD COLUMN asks      integer NOT NULL DEFAULT 0;

-- +goose Down
-- Works that got an entry keep it. What was suggested, rejected or waits for
-- an admin is lost, and so is taking a match back. The older version doesn't
-- list pairs with a work that has no entry, so the open ones go.
DELETE FROM work_joins WHERE state IN ('found', 'asked') AND joined_entry_id = '';
ALTER TABLE work_source_details DROP COLUMN asked_at, DROP COLUMN ask_after, DROP COLUMN asks;
DROP TABLE work_entry_requests;
DROP TABLE work_entry_suggestions;
DROP TABLE work_entry_matches;
