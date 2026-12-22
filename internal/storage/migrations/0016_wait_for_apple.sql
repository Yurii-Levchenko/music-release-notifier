-- 0016 — D22: a release only ListenBrainz has seen waits for Apple Music before
-- anybody is told, for at most a day.

-- Until when the notification is held back. Moved to now() when Apple gets the
-- release; NULL when it was never held. A column of its own rather than a late
-- next_attempt_at, so that a held row can be told from one that is overdue: the
-- queue-age alert must not fire on rows waiting on purpose. After sending,
-- held_until - created_at is how long the wait really was.
ALTER TABLE notifications
    ADD COLUMN held_until TIMESTAMPTZ;

-- The same release under its other title: Apple's US store calls Ado's 患者A
-- "Patient A", its Japanese store and MusicBrainz use the original.
ALTER TABLE releases
    ADD COLUMN alt_match_key TEXT;

CREATE INDEX releases_alt_match_key_idx ON releases (alt_match_key)
    WHERE alt_match_key IS NOT NULL;
