-- 0010 — which followed artist a notification is about.
--
-- A release is filed under one artist (releases.artist_mbid), but a
-- collaboration belongs to everybody credited on it. The fan-out used to reach
-- only the followers of that one artist, so somebody following just the other
-- name on a joint single never heard about it. Now every credited artist's
-- followers get a row, and the row remembers whom *this* person follows: the
-- message names that artist and links to their pages, not to a stranger's.
--
-- Nullable, and NULL means releases.artist_mbid. That keeps the rows already
-- here correct without a backfill, and lets the previous version of the app
-- keep writing to this table if a deploy has to be rolled back.
ALTER TABLE notifications
    ADD COLUMN artist_mbid UUID REFERENCES artists (mbid);
