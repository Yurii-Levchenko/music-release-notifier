package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DB is the slice of *pgxpool.Pool the outbox uses.
//
// It takes an interface rather than the pool for one concrete reason: Claim is
// deliberately unscoped — it takes whatever is due, which is the whole point of
// a queue. A test running against the pool would therefore lease live rows and
// bump their attempt counters. A pgx.Tx satisfies this too, so the tests run
// inside a transaction that is rolled back and cannot reach real notifications.
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Notifications is the outbox: the queue the notifier drains.
type Notifications struct {
	db DB
	// lease is how long a claimed row is hidden from other workers. If the
	// process dies mid-send, the row becomes due again after this.
	lease time.Duration
	// maxAttempts bounds retries. Past it a notification is failed rather than
	// retried forever — a message nobody can receive should stop consuming
	// rate-limit budget that live messages need.
	maxAttempts int
}

func NewNotifications(db DB, lease time.Duration, maxAttempts int) *Notifications {
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	return &Notifications{db: db, lease: lease, maxAttempts: maxAttempts}
}

// Pending is one claimed notification, with everything needed to render and
// address the message. Joined up front so sending needs no further queries.
type Pending struct {
	ID       int64
	UserID   int64
	ChatID   int64
	Attempts int
	// CatchUp marks a notification queued because somebody subscribed to an
	// artist who had just released something, rather than because the release
	// was new to us. It changes the wording, nothing else.
	CatchUp bool

	ReleaseID        int64
	ReleaseGroupMBID string
	// ArtistMBID and ArtistName are the artist this recipient follows. On a
	// collaboration that is not always the one the release is filed under.
	ArtistMBID  string
	ArtistName  string
	Title       string
	PrimaryType string
	ReleaseDate time.Time
	CoverURL    string
	InfoURL     string
	// AppleMusicURL is the release's own page in Apple Music; empty when
	// Apple does not know it.
	AppleMusicURL string
	Explicit      bool
	TrackCount    int
	FromAlbum     string
	FromAlbumDate time.Time
	// PreviewURL is Apple's 30-second clip of PreviewTitle (D21).
	PreviewURL   string
	PreviewTitle string

	// MessageRef and PreviewSent describe the message already delivered; set
	// only on a row claimed for an update.
	MessageRef  string
	PreviewSent bool

	// NotOnApple is set when the wait for Apple Music ran out (D22).
	NotOnApple bool

	// Streaming links, joined from the artist. Empty when the artist was
	// subscribed to before link lookups existed.
	Spotify    string
	YouTube    string
	AppleMusic string
	Instagram  string
}

// Claim leases up to limit due notifications for this worker.
//
// Intervals are passed as seconds through make_interval rather than as a Go
// duration string cast to ::interval. The string form happens to parse for the
// values this app configures, but Postgres does not understand Go's "ns" or
// "µs" units — so it is correct only by coincidence of the current config.
//
// The lease is expressed by pushing next_attempt_at into the future rather than
// by a separate "sending" state. That means a crashed worker needs no cleanup
// job: its rows simply become due again when the lease expires. One fewer
// moving part, and one fewer state that can be left inconsistent.
//
// FOR UPDATE SKIP LOCKED makes two workers safe to run at once — each takes a
// different slice instead of blocking on the same rows. Nothing runs two
// notifiers today; the queue is built so that it could.
//
// Blocked users are excluded rather than claimed and skipped. Their rows stay
// pending and cost nothing until my_chat_member clears the flag, at which point
// the release goes out. Claiming them would burn a lease every tick to discover
// the same thing.
func (n *Notifications) Claim(ctx context.Context, limit int) ([]Pending, error) {
	if limit <= 0 {
		limit = 50
	}

	// A row that comes back with its attempts spent was claimed for the last
	// time and never reported an outcome: the process died mid-send, or the
	// answer was lost. The only ceiling used to be in Retry, which such an
	// attempt never reaches, so the row was re-sent every lease, forever
	// (review 16.09, Resilience #1). Whether any of those sends reached the
	// chat is unknowable, and Telegram has no idempotency key — so it is
	// failed rather than tried once more. The same bound in the CTE below
	// closes the gap between the two statements.
	if _, err := n.db.Exec(ctx, `
		UPDATE notifications
		SET state = 'failed', last_error = $2
		WHERE state = 'pending'
		  AND attempts >= $1
		  AND next_attempt_at <= now()`,
		n.maxAttempts, "gave up: the last attempt never reported an outcome"); err != nil {
		return nil, fmt.Errorf("fail exhausted notifications: %w", err)
	}

	rows, err := n.db.Query(ctx, `
		WITH due AS (
			SELECT n.id
			FROM notifications n
			JOIN users u ON u.id = n.user_id
			WHERE n.state = 'pending'
			  AND n.next_attempt_at <= now()
			  AND (n.held_until IS NULL OR n.held_until <= now())
			  AND n.attempts < $3
			  AND u.blocked_at IS NULL
			ORDER BY n.next_attempt_at
			LIMIT $1
			FOR UPDATE OF n SKIP LOCKED
		)
		UPDATE notifications n
		SET next_attempt_at = now() + make_interval(secs => $2),
		    attempts = n.attempts + 1
		FROM due, users u, releases r, artists a
		WHERE n.id = due.id
		  AND u.id = n.user_id
		  AND r.id = n.release_id
		  AND a.mbid = COALESCE(n.artist_mbid, r.artist_mbid)
		RETURNING `+claimedColumns,
		limit, n.lease.Seconds(), n.maxAttempts)
	if err != nil {
		return nil, fmt.Errorf("claim notifications: %w", err)
	}
	return scanPending(rows)
}

// Unclaim gives back rows that were claimed but never attempted, due again
// after delay.
//
// Claim charges an attempt for the whole batch up front, because a worker that
// dies mid-send cannot report anything afterwards. A batch abandoned on
// purpose — a 429, a shutdown — can, and has to: otherwise every row behind the
// rate-limited one loses an attempt without a single send, and a few long
// lockouts in a row fail notifications nobody ever tried to deliver.
//
// Rows that are no longer pending are left alone: a recipient dropped earlier
// in the same batch has already had theirs skipped.
func (n *Notifications) Unclaim(ctx context.Context, ids []int64, delay time.Duration) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := n.db.Exec(ctx, `
		UPDATE notifications
		SET attempts = greatest(attempts - 1, 0),
		    next_attempt_at = now() + make_interval(secs => $2)
		WHERE id = ANY($1) AND state = 'pending'`,
		ids, max(delay, 0).Seconds()); err != nil {
		return fmt.Errorf("give back %d unattempted notifications: %w", len(ids), err)
	}
	return nil
}

// MarkSent closes a notification for good.
//
// ref is the channel's handle on the delivered message, kept so that it can
// be updated later (D21); previewSent says Apple's preview went with it.
func (n *Notifications) MarkSent(ctx context.Context, id int64, ref string, previewSent bool) error {
	_, err := n.db.Exec(ctx, `
		UPDATE notifications
		SET state = 'sent', sent_at = now(), last_error = NULL,
		    message_ref = NULLIF($2, ''), preview_sent = $3
		WHERE id = $1`, id, ref, previewSent)
	if err != nil {
		return fmt.Errorf("mark notification %d sent: %w", id, err)
	}
	return nil
}

// Retry schedules another attempt, or gives up if the budget is spent.
//
// retryAfter overrides the backoff when the channel supplied one — Telegram's
// retry_after is not advice, and ignoring it escalates to much longer lockouts.
func (n *Notifications) Retry(ctx context.Context, id int64, attempts int, retryAfter time.Duration, reason string) (gaveUp bool, err error) {
	if attempts >= n.maxAttempts {
		if err := n.Fail(ctx, id, fmt.Sprintf("gave up after %d attempts: %s", attempts, reason)); err != nil {
			return true, err
		}
		return true, nil
	}

	delay := retryAfter
	if delay <= 0 {
		delay = backoffFor(attempts)
	}

	if _, err := n.db.Exec(ctx, `
		UPDATE notifications
		SET next_attempt_at = now() + make_interval(secs => $2), last_error = $3
		WHERE id = $1`, id, delay.Seconds(), truncateError(reason)); err != nil {
		return false, fmt.Errorf("reschedule notification %d: %w", id, err)
	}
	return false, nil
}

// Fail closes a notification without sending it, keeping the reason.
func (n *Notifications) Fail(ctx context.Context, id int64, reason string) error {
	_, err := n.db.Exec(ctx, `
		UPDATE notifications
		SET state = 'failed', last_error = $2
		WHERE id = $1`, id, truncateError(reason))
	if err != nil {
		return fmt.Errorf("mark notification %d failed: %w", id, err)
	}
	return nil
}

// DropRecipient handles a permanent delivery failure: the chat is unreachable
// for good, so the user's subscriptions go and their remaining queued
// notifications are skipped.
//
// One transaction, because a half-applied version leaves the notifier trying
// the same dead chat on every tick.
func (n *Notifications) DropRecipient(ctx context.Context, userID int64, reason string) error {
	tx, err := n.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`UPDATE users SET blocked_at = now() WHERE id = $1 AND blocked_at IS NULL`,
		userID); err != nil {
		return fmt.Errorf("mark user %d blocked: %w", userID, err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM subscriptions WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("delete subscriptions for user %d: %w", userID, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE notifications
		SET state = 'skipped', last_error = $2
		WHERE user_id = $1 AND state = 'pending'`,
		userID, truncateError(reason)); err != nil {
		return fmt.Errorf("skip queued notifications for user %d: %w", userID, err)
	}

	return tx.Commit(ctx)
}

// QueueDepth reports how much is waiting and how long the longest wait is.
//
// These are the two numbers an alert should watch (SPEC §15a): depth is the
// leading indicator, and the age of the oldest pending row is the delay a
// person is actually experiencing.
//
// Age counts from created_at, the moment the row was queued. It used to count
// from next_attempt_at, which measures how overdue the next attempt is: during
// a Telegram outage every row is rescheduled into the future, so the "age" sat
// at zero and QueueBacklogAgeing stayed quiet for exactly the outage it exists
// for (review 16.09, Resilience #7). Blocked users are left out because their
// rows can never be delivered — counting them kept the alert firing forever.
//
// Rows held for Apple (D22) are not waiting for delivery either, and one let go
// counts from that moment: a day's hold must not look like a stuck queue.
func (n *Notifications) QueueDepth(ctx context.Context) (pending int, oldest time.Duration, err error) {
	var oldestAt *time.Time
	if err := n.db.QueryRow(ctx, `
		SELECT count(*), min(greatest(n.created_at, n.held_until))
		FROM notifications n
		JOIN users u ON u.id = n.user_id
		WHERE n.state = 'pending'
		  AND (n.held_until IS NULL OR n.held_until <= now())
		  AND u.blocked_at IS NULL`).Scan(&pending, &oldestAt); err != nil {
		return 0, 0, fmt.Errorf("read queue depth: %w", err)
	}
	if oldestAt != nil {
		if age := time.Since(*oldestAt); age > 0 {
			oldest = age
		}
	}
	return pending, oldest, nil
}

// FailedCount is how many notifications ended without being delivered: given
// up after the last retry, rejected as malformed, or abandoned after a send
// that never reported back. Each one is a release somebody did not hear about,
// and until now the only trace was a log line.
func (n *Notifications) FailedCount(ctx context.Context) (int, error) {
	var failed int
	if err := n.db.QueryRow(ctx,
		`SELECT count(*) FROM notifications WHERE state = 'failed'`).Scan(&failed); err != nil {
		return 0, fmt.Errorf("count failed notifications: %w", err)
	}
	return failed, nil
}

// backoffFor spaces retries out: 1m, 5m, 30m, 2h, 12h.
//
// Slow on purpose. A transient failure that has already survived two retries is
// usually an outage rather than a blip, and hammering it costs rate-limit
// budget that live notifications need.
func backoffFor(attempts int) time.Duration {
	// A switch rather than an indexed table: the schedule is short, and there
	// is no index arithmetic to get wrong or to have to prove safe.
	switch {
	case attempts <= 1:
		return time.Minute
	case attempts == 2:
		return 5 * time.Minute
	case attempts == 3:
		return 30 * time.Minute
	case attempts == 4:
		return 2 * time.Hour
	default:
		return 12 * time.Hour
	}
}

// truncateError keeps last_error readable in a table dump.
func truncateError(s string) string {
	const maxLen = 500
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

// claimedColumns is what a claimed notification carries, for the first send
// and for an update alike. Aliases: n notifications, u users, r releases,
// a artists.
const claimedColumns = `
		n.id, n.user_id, u.telegram_chat_id, n.attempts, n.kind = 'catch_up',
		r.id, coalesce(r.release_group_mbid::text, ''), coalesce(r.apple_url, ''), a.mbid, a.name, r.title, r.primary_type,
		r.release_date,
		-- Apple's artwork first: 1200 px from a CDN, where Cover Art
		-- Archive redirects to archive.org, which is slow (C57, D19).
		coalesce(r.apple_cover_url, r.cover_url, ''),
		coalesce(r.explicit, false), coalesce(r.track_count, 0),
		coalesce(r.from_album, ''), r.from_album_date,
		coalesce(r.preview_url, ''), coalesce(r.preview_title, ''),
		coalesce(n.message_ref, ''), n.preview_sent,
		-- Held to the end and Apple still has nothing (D22).
		n.held_until IS NOT NULL AND r.apple_collection_id IS NULL,
		coalesce(a.links->>'spotify', ''),
		coalesce(a.links->>'youtube', ''),
		coalesce(a.links->>'apple_music', ''),
		coalesce(a.links->>'instagram', '')`

func scanPending(rows pgx.Rows) ([]Pending, error) {
	defer rows.Close()

	var out []Pending
	for rows.Next() {
		var p Pending
		var appleURL string
		var fromAlbumDate *time.Time
		if err := rows.Scan(&p.ID, &p.UserID, &p.ChatID, &p.Attempts, &p.CatchUp,
			&p.ReleaseID, &p.ReleaseGroupMBID, &appleURL, &p.ArtistMBID, &p.ArtistName, &p.Title, &p.PrimaryType,
			&p.ReleaseDate, &p.CoverURL, &p.Explicit, &p.TrackCount,
			&p.FromAlbum, &fromAlbumDate,
			&p.PreviewURL, &p.PreviewTitle, &p.MessageRef, &p.PreviewSent, &p.NotOnApple,
			&p.Spotify, &p.YouTube, &p.AppleMusic, &p.Instagram); err != nil {
			return nil, fmt.Errorf("scan claimed notification: %w", err)
		}
		// The release group, not the artist. The title in a notification is the
		// title of the release, and linking it to the artist page was simply
		// wrong — somebody who taps a release name expects that release.
		//
		// The release group rather than the release: the group is what the
		// dedup key is built on (D7), and it is the page that lists every
		// edition, which is the useful one when a release is region-specific.
		p.InfoURL = "https://musicbrainz.org/release-group/" + p.ReleaseGroupMBID
		if p.ReleaseGroupMBID == "" {
			// Only Apple knows this release (D18): its page there is the
			// only page it has.
			p.InfoURL = appleURL
		}
		p.AppleMusicURL = appleURL
		if fromAlbumDate != nil {
			p.FromAlbumDate = *fromAlbumDate
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate claimed notifications: %w", err)
	}
	return out, nil
}

// maxRefreshAttempts bounds how often an update of one message is tried. An
// update is a nicety: the notification itself is already delivered.
const maxRefreshAttempts = 3

// ClaimRefresh leases delivered notifications whose release has learned
// something their message lacks (D21), the same way Claim leases new ones.
func (n *Notifications) ClaimRefresh(ctx context.Context, limit int) ([]Pending, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := n.db.Query(ctx, `
		WITH due AS (
			SELECT n.id
			FROM notifications n
			JOIN users u ON u.id = n.user_id
			WHERE n.refresh_due <= now()
			  AND n.state = 'sent'
			  AND n.message_ref IS NOT NULL
			  AND n.refresh_attempts < $3
			  AND u.blocked_at IS NULL
			ORDER BY n.refresh_due
			LIMIT $1
			FOR UPDATE OF n SKIP LOCKED
		)
		UPDATE notifications n
		SET refresh_due = now() + make_interval(secs => $2),
		    refresh_attempts = n.refresh_attempts + 1
		FROM due, users u, releases r, artists a
		WHERE n.id = due.id
		  AND u.id = n.user_id
		  AND r.id = n.release_id
		  AND a.mbid = COALESCE(n.artist_mbid, r.artist_mbid)
		RETURNING `+claimedColumns,
		limit, n.lease.Seconds(), maxRefreshAttempts)
	if err != nil {
		return nil, fmt.Errorf("claim notifications to update: %w", err)
	}
	return scanPending(rows)
}

// MarkRefreshed records an update that went through. ref replaces the old
// handle when the channel had to deliver the message anew.
func (n *Notifications) MarkRefreshed(ctx context.Context, id int64, ref string, previewSent bool) error {
	_, err := n.db.Exec(ctx, `
		UPDATE notifications
		SET refresh_due = NULL,
		    message_ref = COALESCE(NULLIF($2, ''), message_ref),
		    preview_sent = preview_sent OR $3
		WHERE id = $1`, id, ref, previewSent)
	if err != nil {
		return fmt.Errorf("mark notification %d updated: %w", id, err)
	}
	return nil
}

// DropRefresh gives up on updating a message. The notification stands as
// first delivered.
func (n *Notifications) DropRefresh(ctx context.Context, id int64) error {
	_, err := n.db.Exec(ctx, `UPDATE notifications SET refresh_due = NULL WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("drop the update of notification %d: %w", id, err)
	}
	return nil
}
