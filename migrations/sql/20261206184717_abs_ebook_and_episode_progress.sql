-- +goose Up
-- Keep the show as the library item. The episode remains the progress key
-- even after a rescan removes its file. Existing sessions are audiobooks.
ALTER TABLE abs_playback_sessions ADD COLUMN episode_id text, ADD COLUMN episode_title text;
ALTER TABLE ebook_reader_progress ADD COLUMN abs_hide_from_continue boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE abs_playback_sessions DROP COLUMN episode_id, DROP COLUMN episode_title;
ALTER TABLE ebook_reader_progress DROP COLUMN abs_hide_from_continue;
