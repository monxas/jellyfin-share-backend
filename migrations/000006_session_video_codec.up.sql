-- Pin the primary video codec to the session at play time so the stream proxy can
-- request fMP4 segments for HEVC playlists without trusting viewer query params.
ALTER TABLE share_sessions ADD COLUMN video_codec VARCHAR(32);
