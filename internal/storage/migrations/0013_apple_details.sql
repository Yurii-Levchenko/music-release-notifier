-- 0013 — what Apple knows about a release beyond its identity (SPEC D19).
--
-- apple_cover_url is Apple's artwork at 1200 px. Kept apart from cover_url
-- (Cover Art Archive) rather than overwriting it: whichever is shown is a
-- choice made when sending, and the other stays as a fallback.
-- explicit is NULL when only ListenBrainz knows the release: MusicBrainz has
-- no such flag, and "unknown" must not read as "clean".
-- track_count is NULL for the same reason.
ALTER TABLE releases ADD COLUMN apple_cover_url TEXT;
ALTER TABLE releases ADD COLUMN explicit BOOLEAN;
ALTER TABLE releases ADD COLUMN track_count INT;
