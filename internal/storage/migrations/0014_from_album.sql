-- 0014 — a track out ahead of its album (SPEC D20).
--
-- "Orange juice" came out on 16.12 as the first track of "Smile Week", due on
-- 27.01. Announced as a single, which is what it is to a listener, with the
-- album it belongs to and when that is due. Both NULL for every other release.
ALTER TABLE releases ADD COLUMN from_album TEXT;
ALTER TABLE releases ADD COLUMN from_album_date DATE;
