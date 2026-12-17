-- 0011 — what each release source showed us, and when. Measurement only.
--
-- Apple's catalog is being considered as the main source (SPEC D17). Before it
-- decides what anybody is told, it runs in the shadow: both sources are read on
-- the same schedule and every release is written down with the moment it first
-- appeared. Nothing reads these tables to send a message, and they are separate
-- from `releases` on purpose — a row there would make the poller treat the
-- release as already announced and swallow the real notification.
CREATE TABLE source_sightings (
    source         TEXT        NOT NULL CHECK (source IN ('apple', 'listenbrainz')),
    -- Apple's collectionId, or a MusicBrainz release group.
    external_id    TEXT        NOT NULL,
    -- The followed artist whose lookup showed it. Part of the key because a
    -- collaboration shows up once for each of them.
    artist_mbid    UUID        NOT NULL REFERENCES artists (mbid) ON DELETE CASCADE,
    title          TEXT        NOT NULL,
    artist_credit  TEXT        NOT NULL,
    -- MusicBrainz primary/secondary type. Empty for Apple, which has none.
    release_type   TEXT        NOT NULL DEFAULT '',
    release_date   DATE        NOT NULL,
    first_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (source, external_id, artist_mbid)
);

-- One row per pass over one source: how the API behaved. In the database
-- because container logs do not survive the next deploy.
CREATE TABLE source_runs (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source      TEXT        NOT NULL CHECK (source IN ('apple', 'listenbrainz')),
    started_at  TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    requests    INT         NOT NULL,
    failed      INT         NOT NULL,
    throttled   INT         NOT NULL,
    sighted     INT         NOT NULL,
    last_error  TEXT
);
