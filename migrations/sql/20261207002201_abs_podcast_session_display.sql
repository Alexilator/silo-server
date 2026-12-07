-- +goose Up
ALTER TABLE abs_playback_sessions ADD COLUMN podcast_display jsonb;

-- +goose Down
ALTER TABLE abs_playback_sessions DROP COLUMN podcast_display;
