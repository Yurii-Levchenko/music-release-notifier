-- 0015 — D21: a notification sent before Apple knew the release is updated in place
-- once Apple does, and Apple's 30-second preview goes with it.

-- The preview of a track on the release, and that track's title.
ALTER TABLE releases
    ADD COLUMN preview_url   TEXT,
    ADD COLUMN preview_title TEXT;

-- message_ref is the channel's handle on the delivered message, opaque here.
-- refresh_due is set when the release learned something the message lacks;
-- the notifier leases it like next_attempt_at and clears it when done.
ALTER TABLE notifications
    ADD COLUMN message_ref      TEXT,
    ADD COLUMN preview_sent     BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN refresh_due      TIMESTAMPTZ,
    ADD COLUMN refresh_attempts INT NOT NULL DEFAULT 0;

CREATE INDEX notifications_refresh_idx ON notifications (refresh_due)
    WHERE refresh_due IS NOT NULL;
