package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Releases records detected releases and fans them out to subscribers.
type Releases struct {
	// DB rather than the pool, for the same reason Notifications takes one:
	// a pgx.Tx satisfies it, so these operations can be tested inside a
	// transaction that is rolled back instead of against live rows.
	db DB
}

func NewReleases(db DB) *Releases { return &Releases{db: db} }

// NewRelease is a release a source wants to record.
//
// It carries the identity of whichever source saw it: a MusicBrainz release
// group (ListenBrainz), an Apple collection, or both. One is required.
type NewRelease struct {
	ReleaseGroupMBID string
	// AppleCollectionID and AppleURL are Apple's identity and page for it.
	AppleCollectionID int64
	AppleURL          string
	// AppleCoverURL, Explicit and TrackCount come only from Apple. Explicit is
	// nil when the source does not say (MusicBrainz never does).
	AppleCoverURL string
	Explicit      *bool
	TrackCount    int
	// FromAlbum and FromAlbumDate are set for a track released ahead of its
	// album (D20): the album it belongs to, and when that is due.
	FromAlbum     string
	FromAlbumDate time.Time
	// PreviewURL is Apple's 30-second clip of PreviewTitle, a track on it
	// (D21). Empty when Apple has none.
	PreviewURL   string
	PreviewTitle string
	// ArtistMBID is the artist the release is filed under.
	ArtistMBID string
	// CreditedMBIDs is everybody credited on it, so that a collaboration
	// reaches the followers of each of them. ArtistMBID need not be repeated
	// here, and artists nobody follows are harmless.
	CreditedMBIDs []string
	Title         string
	// AltTitle is the same title as another store writes it (C63): the
	// original of one Apple's US store translates. Used for matching only.
	AltTitle    string
	PrimaryType string // Album | Single | EP
	ReleaseDate time.Time
	CoverURL    string
}

// FanOut is what one recorded release produced.
type FanOut struct {
	ReleaseID int64
	// Created is false when this release group was already known. The poll
	// window is deliberately wider than the poll interval (SPEC.md D15), so most
	// of what a poll sees has been seen before — that is the design working, not
	// a problem.
	Created bool
	// Notified counts notifications queued. Zero on a repeat sighting, and also
	// zero when nobody is subscribed any more.
	Notified int
}

// TrackedArtistMBIDs returns the set the poller matches the feed against.
//
// Only artists somebody is actually subscribed to: the artists table also holds
// rows created by searches that nobody followed up on, and matching against
// those would record releases nobody asked for.
func (r *Releases) TrackedArtistMBIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := r.db.Query(ctx, `SELECT DISTINCT artist_mbid FROM subscriptions`)
	if err != nil {
		return nil, fmt.Errorf("read tracked artists: %w", err)
	}
	defer rows.Close()

	out := make(map[string]struct{})
	for rows.Next() {
		var mbid string
		if err := rows.Scan(&mbid); err != nil {
			return nil, fmt.Errorf("scan tracked artist: %w", err)
		}
		out[mbid] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tracked artists: %w", err)
	}
	return out, nil
}

// Record stores a release and, when it is new, queues a notification for every
// current subscriber.
//
// notify=false records without fanning out. That is the first-run seed: with a
// seven-day look-back window, the very first poll finds a week of releases that
// are new to us but not new to the user, and sending all of them would be a
// flood on day one. After the baseline exists, only genuinely new releases
// arrive.
//
// Both writes happen in one transaction. A release recorded without its
// notifications would be silently swallowed forever, because the next poll
// would see the release group as already known and fan out nothing.
//
// A release seen by both sources is one row (SPEC D18). Which of them comes
// first decides nothing: the second finds the first's row, adds its own id to
// it and announces nothing. The lookup and the insert run under an advisory
// lock on the match key, so two workers seeing one release at the same moment
// take turns instead of both inserting.
func (r *Releases) Record(ctx context.Context, rel NewRelease, notify bool) (FanOut, error) {
	if (rel.ReleaseGroupMBID == "" && rel.AppleCollectionID == 0) || rel.ArtistMBID == "" {
		return FanOut{}, errors.New("storage: release needs a source id and an artist")
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return FanOut{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	keys := matchKeys(rel)
	known, err := r.lockAndFind(ctx, tx, rel, keys)
	if err != nil {
		return FanOut{}, err
	}
	if known != 0 {
		// Already known, from this source or the other. Nothing to announce;
		// the first sighting did that.
		return FanOut{Created: false}, r.enrichAndCommit(ctx, tx, known, rel, keys)
	}

	out, err := insertRelease(ctx, tx, rel, keys)
	if err != nil {
		return FanOut{}, err
	}

	if !notify {
		return out, tx.Commit(ctx)
	}

	// Fan out to whoever is subscribed right now. Someone who subscribes
	// tomorrow does not get today's release: they signed up for what comes
	// next, not for a backlog.
	//
	// blocked_at is not filtered here on purpose. A block is reversible, and the
	// notifier skips blocked users at send time — dropping the row would mean
	// the release is lost for good if they unblock.
	//
	// Everybody credited counts, not only the artist the release is filed
	// under: the release is recorded once, so a follower missed here is missed
	// for good. DISTINCT ON keeps it to one row for somebody who follows
	// several of them, about the main artist if they follow that one and
	// otherwise the first credited one.
	//
	// What Apple has not got yet is held (D22): a message about a release
	// nobody can play is of no use. Only where waiting can end early, though —
	// Apple is being read successfully, and a followed artist on the release
	// has an Apple page to read.
	tag, err := tx.Exec(ctx, `
		INSERT INTO notifications (user_id, release_id, artist_mbid, held_until)
		SELECT DISTINCT ON (s.user_id) s.user_id, $1::bigint, s.artist_mbid,
		       CASE WHEN $3::boolean
		             AND EXISTS (
		                 SELECT 1 FROM poll_state
		                 WHERE source = 'apple'
		                   AND last_ok_at > now() - make_interval(secs => $4))
		             AND EXISTS (
		                 SELECT 1 FROM artists a
		                 JOIN subscriptions f ON f.artist_mbid = a.mbid
		                 WHERE a.mbid = ANY($2::uuid[])
		                   AND coalesce(a.links->>'apple_music', '') <> '')
		            THEN now() + make_interval(secs => $5)
		       END
		FROM subscriptions s
		WHERE s.artist_mbid = ANY($2::uuid[])
		ORDER BY s.user_id, array_position($2::uuid[], s.artist_mbid)
		ON CONFLICT (user_id, release_id) DO NOTHING`,
		out.ReleaseID, creditedArtists(rel), rel.AppleCollectionID == 0,
		appleStale.Seconds(), appleWait.Seconds())
	if err != nil {
		return FanOut{}, fmt.Errorf("fan out release %s: %w", describe(rel), err)
	}
	out.Notified = int(tag.RowsAffected())

	return out, tx.Commit(ctx)
}

const (
	// appleWait is the longest a notification is held for Apple (D22). A
	// starting value, not a measured one: held_until - created_at of sent rows
	// is the measurement.
	appleWait = 24 * time.Hour

	// appleStale is how old Apple's last complete pass may be before holding
	// for it makes no sense. Passes are half an hour apart.
	appleStale = 3 * time.Hour
)

// Enrich adds what rel knows to the release already recorded, if there is one,
// and records nothing otherwise. For a source that recognizes a release but is
// not the one to announce it: Apple files a guest appearance under an artist
// nobody follows, so announcing it is left to ListenBrainz (D18), but its
// link, cover and arrival in the store are as good as for any other.
func (r *Releases) Enrich(ctx context.Context, rel NewRelease) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	keys := matchKeys(rel)
	known, err := r.lockAndFind(ctx, tx, rel, keys)
	if err != nil || known == 0 {
		return err
	}
	return r.enrichAndCommit(ctx, tx, known, rel, keys)
}

// matchKeys are the match keys a release goes by: its title's and, when that
// differs, its alternative title's.
func matchKeys(rel NewRelease) []string {
	var keys []string
	for _, title := range []string{rel.Title, rel.AltTitle} {
		if key := MatchKey(title); key != nil && !slices.Contains(keys, *key) {
			keys = append(keys, *key)
		}
	}
	return keys
}

// lockAndFind takes the advisory lock of every key and looks the release up.
// In sorted order, so that two workers holding one key each cannot wait for
// the other's.
func (r *Releases) lockAndFind(ctx context.Context, tx pgx.Tx, rel NewRelease, keys []string) (int64, error) {
	for _, key := range slices.Sorted(slices.Values(keys)) {
		if _, err := tx.Exec(ctx,
			`SELECT pg_advisory_xact_lock(hashtextextended('release:' || $1, 0))`, key); err != nil {
			return 0, fmt.Errorf("lock release %s: %w", describe(rel), err)
		}
	}
	return r.findSame(ctx, tx, rel, keys)
}

// sameReleaseWindow is how far apart two sources' dates for one release may
// be. Apple and MusicBrainz are usually the same day; a week also keeps a
// same-titled album months after its single from being taken for it.
const sameReleaseWindow = 7

// findSame returns the row that already stands for this release, or 0.
//
// First by this source's own id — the usual case, since every pass re-reads a
// seven-day window. Then by the match key: a row whose title reduces to the
// same thing, crediting one of the same artists, dated within a week. Such a
// row is this release unless it already carries a different id from the same
// source — two MusicBrainz release groups, which are two releases (D7). Two
// Apple collections are not: Apple lists a clean and an explicit edition, or a
// deluxe, as separate collections of one release.
func (r *Releases) findSame(ctx context.Context, tx pgx.Tx, rel NewRelease, keys []string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `
		SELECT id FROM releases
		WHERE ($1 <> '' AND release_group_mbid = NULLIF($1, '')::uuid)
		   OR ($2::bigint <> 0 AND apple_collection_id = $2::bigint)
		LIMIT 1`,
		rel.ReleaseGroupMBID, rel.AppleCollectionID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("find release %s: %w", describe(rel), err)
	}
	if len(keys) == 0 {
		return 0, nil
	}

	// Two MusicBrainz release groups are two releases when their types
	// differ: a title-track single and its album, a week apart, are both news.
	// Of the same type, the same artist, the same title and the same week,
	// they are one release entered twice: Lil Baby's "Don't Forget Where You
	// Came From" exists as two singles, one with ’ and one with ', and was
	// announced twice (C61). Across sources the type is not compared, since
	// the sources do not agree on it (C58).
	fromListenBrainz := rel.ReleaseGroupMBID != ""
	err = tx.QueryRow(ctx, `
		SELECT id FROM releases
		WHERE (match_key = ANY($1) OR alt_match_key = ANY($1))
		  AND artist_mbid = ANY($2::uuid[])
		  AND release_date BETWEEN $3::date - $4::int AND $3::date + $4::int
		  AND (NOT $5 OR release_group_mbid IS NULL OR primary_type = $6)
		ORDER BY abs(release_date - $3::date), id
		LIMIT 1`,
		keys, creditedArtists(rel), rel.ReleaseDate, sameReleaseWindow, fromListenBrainz,
		rel.PrimaryType).Scan(&id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("find release by match key %s: %w", describe(rel), err)
	}
	return id, nil
}

func (r *Releases) enrichAndCommit(
	ctx context.Context, tx pgx.Tx, id int64, rel NewRelease, keys []string,
) error {
	if err := r.enrich(ctx, tx, id, rel, keys); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// insertRelease records a release nobody has seen yet.
func insertRelease(ctx context.Context, tx pgx.Tx, rel NewRelease, keys []string) (FanOut, error) {
	out := FanOut{Created: true}
	var key, altKey *string
	if len(keys) > 0 {
		key = &keys[0]
	}
	if len(keys) > 1 {
		altKey = &keys[1]
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO releases
			(release_group_mbid, apple_collection_id, apple_url, artist_mbid, title,
			 primary_type, release_date, cover_url, dedup_key, match_key,
			 apple_cover_url, explicit, track_count, from_album, from_album_date,
			 preview_url, preview_title, alt_match_key)
		VALUES (NULLIF($1, '')::uuid, NULLIF($2::bigint, 0), NULLIF($3, ''), $4, $5,
		        $6, $7, NULLIF($8, ''), $9, $10,
		        NULLIF($11, ''), $12, NULLIF($13::int, 0), NULLIF($14, ''), $15,
		        NULLIF($16, ''), NULLIF($17, ''), $18)
		RETURNING id`,
		rel.ReleaseGroupMBID, rel.AppleCollectionID, rel.AppleURL, rel.ArtistMBID, rel.Title,
		rel.PrimaryType, rel.ReleaseDate, rel.CoverURL, DedupKey(rel), key,
		rel.AppleCoverURL, rel.Explicit, rel.TrackCount, rel.FromAlbum, nullDate(rel.FromAlbumDate),
		rel.PreviewURL, rel.PreviewTitle, altKey,
	).Scan(&out.ReleaseID)
	if err != nil {
		return FanOut{}, fmt.Errorf("insert release %s: %w", describe(rel), err)
	}
	return out, nil
}

// enrich adds what this source knows and the row lacks. Never overwrites:
// whichever source saw a release first owns its title and date.
//
// When that changes anything a notification shows, the notifications already
// out are marked for an update (D21): ListenBrainz usually sees a release
// hours before Apple does, so without this the first message is the one with
// no Apple cover, link or preview, and it stays that way.
func (r *Releases) enrich(ctx context.Context, tx pgx.Tx, id int64, rel NewRelease, keys []string) error {
	var shown bool
	err := tx.QueryRow(ctx, `
		WITH old AS (
			SELECT apple_url, apple_cover_url, explicit, track_count,
			       from_album, from_album_date, preview_url
			FROM releases WHERE id = $1
		)
		UPDATE releases r SET
			release_group_mbid  = COALESCE(r.release_group_mbid, NULLIF($2, '')::uuid),
			apple_collection_id = COALESCE(r.apple_collection_id, NULLIF($3::bigint, 0)),
			apple_url           = COALESCE(r.apple_url, NULLIF($4, '')),
			cover_url           = COALESCE(r.cover_url, NULLIF($5, '')),
			apple_cover_url     = COALESCE(r.apple_cover_url, NULLIF($6, '')),
			-- Explicit if any edition is: Apple lists the clean and the explicit
			-- one as two collections, and the clean one is often seen first.
			explicit            = CASE WHEN $7::boolean IS NULL THEN r.explicit
			                           ELSE COALESCE(r.explicit, false) OR $7::boolean END,
			track_count         = COALESCE(r.track_count, NULLIF($8::int, 0)),
			from_album          = COALESCE(r.from_album, NULLIF($9, '')),
			from_album_date     = COALESCE(r.from_album_date, $10),
			preview_url         = COALESCE(r.preview_url, NULLIF($11, '')),
			preview_title       = COALESCE(r.preview_title, NULLIF($12, '')),
			alt_match_key       = COALESCE(r.alt_match_key,
			                               (SELECT k FROM unnest($13::text[]) k
			                                WHERE k <> r.match_key LIMIT 1))
		FROM old
		WHERE r.id = $1
		-- The CTE reads the row as it was; RETURNING sees it as it is now.
		RETURNING (old.apple_url, old.apple_cover_url, old.explicit, old.track_count,
		           old.from_album, old.from_album_date, old.preview_url)
		          IS DISTINCT FROM
		          (r.apple_url, r.apple_cover_url, r.explicit, r.track_count,
		           r.from_album, r.from_album_date, r.preview_url)`,
		id, rel.ReleaseGroupMBID, rel.AppleCollectionID, rel.AppleURL, rel.CoverURL,
		rel.AppleCoverURL, rel.Explicit, rel.TrackCount, rel.FromAlbum, nullDate(rel.FromAlbumDate),
		rel.PreviewURL, rel.PreviewTitle, keys).Scan(&shown)
	if err != nil {
		return fmt.Errorf("enrich release %s: %w", describe(rel), err)
	}
	if shown {
		// Pending ones too: a row claimed before this commit is being sent with
		// what the release used to say. Its update finds nothing to change if
		// the claim came after, which costs one request. Not the held ones:
		// nobody can have claimed them.
		if _, err := tx.Exec(ctx, `
			UPDATE notifications
			SET refresh_due = now(), refresh_attempts = 0
			WHERE release_id = $1
			  AND (state = 'sent'
			       OR (state = 'pending' AND (held_until IS NULL OR held_until <= now())))`, id); err != nil {
			return fmt.Errorf("mark notifications of release %s for an update: %w", describe(rel), err)
		}
	}
	if rel.AppleCollectionID == 0 {
		return nil
	}
	// Apple has it: what was waiting for that goes out now (D22).
	if _, err := tx.Exec(ctx, `
		UPDATE notifications
		SET held_until = now()
		WHERE release_id = $1 AND state = 'pending' AND held_until > now()`, id); err != nil {
		return fmt.Errorf("release held notifications of %s: %w", describe(rel), err)
	}
	return nil
}

// nullDate stores the zero time as NULL.
func nullDate(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// describe names a release in an error by whichever id it has.
func describe(rel NewRelease) string {
	if rel.ReleaseGroupMBID != "" {
		return rel.ReleaseGroupMBID
	}
	return fmt.Sprintf("apple:%d", rel.AppleCollectionID)
}

// creditedArtists lists the artists whose followers should hear about a
// release, the one it is filed under first.
//
// The other ids come straight from the feed. One that is not a UUID is left
// out: it cannot match a subscription, and passed to Postgres it would fail the
// whole insert and lose the release for everybody else.
func creditedArtists(rel NewRelease) []pgtype.UUID {
	out := make([]pgtype.UUID, 0, 1+len(rel.CreditedMBIDs))
	for _, mbid := range append([]string{rel.ArtistMBID}, rel.CreditedMBIDs...) {
		var id pgtype.UUID
		if err := id.Scan(mbid); err != nil {
			continue
		}
		out = append(out, id)
	}
	return out
}

// DedupKey is the fallback identity for a release, used when two sources
// disagree about release groups.
//
// release_group_mbid is the primary key for deduplication (SPEC.md D7) because
// MusicBrainz release groups already merge every edition of an album. This
// composite exists as a second line of defense and to make near-duplicates
// visible in the data: normalizing the title collapses "Album (Deluxe Edition)"
// and "album deluxe edition" onto the same string.
func DedupKey(rel NewRelease) string {
	return strings.Join([]string{
		rel.ArtistMBID,
		normalizeTitle(rel.Title),
		rel.ReleaseDate.Format(time.DateOnly),
	}, "|")
}

// normalizeTitle lowercases, strips punctuation and collapses whitespace.
func normalizeTitle(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastWasSpace := true // suppresses a leading space

	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastWasSpace = false
		case !lastWasSpace:
			b.WriteByte(' ')
			lastWasSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// MatchKey is the title part of "is this the release the other source
// already reported" (SPEC D18).
//
// The two name the same record differently: Apple says "Money, Cash, Hoes
// (feat. DMX) - Single", MusicBrainz says "Money, Cash, Hoes" and credits DMX
// separately. So the key drops Apple's length suffix and any featured-artist
// credit and normalizes what is left. The type is left out on purpose: the
// sources disagree about it — "Oh Christmas Trees" is an EP to MusicBrainz and
// a nine-track album to Apple.
//
// nil when nothing is left to match on.
func MatchKey(title string) *string {
	core := normalizeTitle(stripCredits(title))
	if core == "" {
		return nil
	}
	return &core
}

// stripCredits removes Apple's " - Single" / " - EP" suffix and bracketed
// featured-artist credits.
func stripCredits(title string) string {
	t := strings.TrimSpace(title)
	for _, suffix := range []string{" - Single", " - EP"} {
		t = strings.TrimSuffix(t, suffix)
	}
	var b strings.Builder
	for t != "" {
		i := strings.IndexAny(t, "([")
		if i < 0 {
			b.WriteString(t)
			break
		}
		closing := map[byte]byte{'(': ')', '[': ']'}[t[i]]
		j := strings.IndexByte(t[i:], closing)
		if j < 0 {
			b.WriteString(t)
			break
		}
		inner := strings.ToLower(strings.TrimSpace(t[i+1 : i+j]))
		b.WriteString(t[:i])
		if !isCredit(inner) {
			b.WriteString(t[i : i+j+1])
		}
		t = t[i+j+1:]
	}
	return b.String()
}

func isCredit(s string) bool {
	for _, p := range []string{"feat.", "feat ", "ft.", "ft ", "featuring ", "with "} {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// BackfillMatchKeys gives rows recorded before match keys existed a key of
// their own, so that Apple finds the releases ListenBrainz already announced.
// Run once at startup, before any worker records anything.
func (r *Releases) BackfillMatchKeys(ctx context.Context) (int, error) {
	rows, err := r.db.Query(ctx, `SELECT id, title FROM releases WHERE match_key IS NULL`)
	if err != nil {
		return 0, fmt.Errorf("read releases without a match key: %w", err)
	}
	keys := map[int64]string{}
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan release: %w", err)
		}
		if key := MatchKey(title); key != nil {
			keys[id] = *key
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate releases: %w", err)
	}

	for id, key := range keys {
		if _, err := r.db.Exec(ctx,
			`UPDATE releases SET match_key = $2 WHERE id = $1 AND match_key IS NULL`, id, key); err != nil {
			return 0, fmt.Errorf("set match key for release %d: %w", id, err)
		}
	}
	return len(keys), nil
}

// PollState records when a source was last read, so a restart does not re-poll
// immediately and a stalled poller is visible in the data.
type PollState struct {
	LastPolledAt time.Time
	LastOKAt     time.Time
	LastError    string
}

func (r *Releases) PollState(ctx context.Context, source string) (PollState, bool, error) {
	var st PollState
	var polled, ok *time.Time
	var lastErr *string

	err := r.db.QueryRow(ctx,
		`SELECT last_polled_at, last_ok_at, last_error FROM poll_state WHERE source = $1`,
		source).Scan(&polled, &ok, &lastErr)
	if errors.Is(err, pgx.ErrNoRows) {
		return PollState{}, false, nil
	}
	if err != nil {
		return PollState{}, false, fmt.Errorf("read poll state for %s: %w", source, err)
	}

	if polled != nil {
		st.LastPolledAt = *polled
	}
	if ok != nil {
		st.LastOKAt = *ok
	}
	if lastErr != nil {
		st.LastError = *lastErr
	}
	return st, true, nil
}

// RecordPoll stores the outcome of an attempt. A failure updates last_polled_at
// and last_error but leaves last_ok_at alone, so the gap between the two is how
// long the poller has been failing.
func (r *Releases) RecordPoll(ctx context.Context, source string, pollErr error) error {
	var msg *string
	if pollErr != nil {
		s := pollErr.Error()
		msg = &s
	}

	_, err := r.db.Exec(ctx, `
		INSERT INTO poll_state (source, last_polled_at, last_ok_at, last_error)
		VALUES ($1, now(), CASE WHEN $2::text IS NULL THEN now() END, $2)
		ON CONFLICT (source) DO UPDATE
			SET last_polled_at = now(),
			    last_ok_at = CASE WHEN $2::text IS NULL THEN now() ELSE poll_state.last_ok_at END,
			    last_error = $2`,
		source, msg)
	if err != nil {
		return fmt.Errorf("record poll state for %s: %w", source, err)
	}
	return nil
}

// LastSuccessfulPoll reports when the release poller last completed without an
// error. Read by the metrics collector at scrape time, so the answer survives
// restarts — an in-memory timestamp would reset on every deploy and make a
// fresh container look like a poller that has never run.
func (r *Releases) LastSuccessfulPoll(ctx context.Context) (time.Time, bool, error) {
	st, found, err := r.PollState(ctx, "listenbrainz")
	if err != nil || !found {
		return time.Time{}, false, err
	}
	if st.LastOKAt.IsZero() {
		return time.Time{}, false, nil
	}
	return st.LastOKAt, true, nil
}

// QueueCatchUp gives one subscriber a notification for a release that was
// already known, so that subscribing to an artist who released something two
// days ago is worth doing today rather than tomorrow.
//
// Only for releases that already exist. A release nobody has recorded yet is
// handled by Record, which fans out to everybody subscribed — and must, since
// the poller skips a release group it has already seen, so a release recorded
// here without a fan-out would never reach the other subscribers at all.
//
// ON CONFLICT covers the case that matters: a subscriber who already has a row
// for this release, sent or pending, does not get a second one.
//
// artistMBID is the artist they just subscribed to, which on a collaboration
// need not be the one the release is filed under. The subscription is checked
// again here because the lookup runs after the button has been answered:
// somebody who changed their mind meanwhile gets nothing.
func (r *Releases) QueueCatchUp(
	ctx context.Context, chatID int64, releaseGroupMBID, artistMBID string,
) (queued bool, err error) {
	tag, err := r.db.Exec(ctx, `
		INSERT INTO notifications (user_id, release_id, kind, artist_mbid)
		SELECT u.id, rel.id, 'catch_up', s.artist_mbid
		FROM users u
		JOIN subscriptions s ON s.user_id = u.id AND s.artist_mbid = $3
		JOIN releases rel ON rel.release_group_mbid = $2
		WHERE u.telegram_chat_id = $1
		ON CONFLICT (user_id, release_id) DO NOTHING`,
		chatID, releaseGroupMBID, artistMBID)
	if err != nil {
		return false, fmt.Errorf("queue catch-up for chat %d, release group %s: %w",
			chatID, releaseGroupMBID, err)
	}
	return tag.RowsAffected() > 0, nil
}
