-- 0012 — Apple becomes a second release source (SPEC D18).
--
-- A release can now be known from ListenBrainz (a MusicBrainz release group),
-- from Apple (a collectionId), or both. Neither id alone identifies it any
-- more, so:
--
-- 1. release_group_mbid may be empty: a release only Apple knows has none.
--    Still UNIQUE — Postgres lets any number of NULLs through.
-- 2. apple_collection_id is the Apple identity, UNIQUE for the same reason.
-- 3. match_key is what makes the two sources one row: the title reduced to
--    letters and digits, without Apple's " - Single" / " - EP" suffix and
--    without a "(feat. …)" credit. Two sightings are one release when the key
--    matches, an artist they credit is shared, and the dates are within a
--    week. That is not something a UNIQUE index can say, so Record serializes
--    every writer of one key with a transaction-scoped advisory lock: the
--    look-then-insert happens with nobody else able to insert the same key in
--    between, which keeps the decision in the database (CLAUDE.md) rather than
--    in a race between the poller and the Apple worker. The release group and
--    the Apple collection stay hard UNIQUE constraints.
--
-- Existing rows get their match_key from Go at startup (BackfillMatchKeys):
-- the normalization handles every script, and a regex here would not match it.
ALTER TABLE releases ALTER COLUMN release_group_mbid DROP NOT NULL;
ALTER TABLE releases ADD COLUMN apple_collection_id BIGINT UNIQUE;
ALTER TABLE releases ADD COLUMN apple_url TEXT;
ALTER TABLE releases ADD COLUMN match_key TEXT;
ALTER TABLE releases ADD CONSTRAINT releases_has_identity
    CHECK (release_group_mbid IS NOT NULL OR apple_collection_id IS NOT NULL);
CREATE INDEX releases_match_key_idx ON releases (match_key, release_date);
