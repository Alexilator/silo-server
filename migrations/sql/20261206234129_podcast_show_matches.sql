-- +goose Up
-- Two local show folders may describe the same Apple collection without sharing
-- files, progress, or library permissions. Only the local show ID is unique.
CREATE TABLE podcast_show_matches (
    content_id text PRIMARY KEY REFERENCES media_items(content_id) ON DELETE CASCADE,
    itunes_id bigint NOT NULL CHECK (itunes_id > 0),
    revision bigint NOT NULL DEFAULT 1,
    details jsonb NOT NULL
);

-- +goose Down
DROP TABLE podcast_show_matches;
