// Package shadow reads Apple's catalog and compares it with ListenBrainz.
//
// It started as a measurement only (SPEC.md D17): both sources read on one
// schedule, every release written down with the moment it first appeared.
// Since D18 Apple is also a release source: with a Recorder attached, what
// Apple lists for a followed artist is recorded as a release and announced,
// deduplicated against ListenBrainz by the releases table itself. The
// sightings keep being written, so the comparison goes on.
package shadow

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/itunes"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/listenbrainz"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

const (
	sourceApple        = "apple"
	sourceListenBrainz = "listenbrainz"

	// Thirty minutes, so that a release reaches the message within half an
	// hour of appearing in Apple Music (C62). A pass is ~44 requests and ~2.5
	// minutes at the client's ~17 a minute; 48 passes a day stay far inside
	// the free tier's egress. Both sources are read at the same moments, so
	// neither wins "who showed it first" by being asked more often.
	defaultInterval = 30 * time.Minute

	// startDelay lets the bot and the poller finish starting first.
	startDelay = 30 * time.Second

	// The same look-back as the poller, so that the comparison is about the
	// sources and not about the window.
	windowDays = 7

	// After a refusal, wait this long and try the same artist once more.
	throttlePause = time.Minute

	// A second refusal in a row ends the pass. Carrying on would only ask a
	// service that has said no to say it again for every remaining artist.
	maxThrottled = 2
)

// Apple is the slice of the iTunes client this needs.
type Apple interface {
	ArtistAlbums(ctx context.Context, artistID string) ([]itunes.Album, error)
	ArtistSongs(ctx context.Context, artistID string) ([]itunes.Song, error)
	OriginalSongTitles(ctx context.Context, artistID string) (map[int64]string, error)
}

// Feed is the slice of ListenBrainz this needs.
type Feed interface {
	FreshReleases(ctx context.Context, days int) ([]listenbrainz.Release, error)
}

// Store writes the measurement. Announcing goes through Recorder, so that the
// comparison can run without it.
type Store interface {
	FollowedArtists(ctx context.Context) ([]storage.FollowedArtist, error)
	RecordSighting(ctx context.Context, g storage.Sighting) error
	RecordRun(ctx context.Context, r storage.SourceRun) error
}

// Recorder records Apple's releases into the releases table (D18).
type Recorder interface {
	Record(ctx context.Context, rel storage.NewRelease, notify bool) (storage.FanOut, error)
	Enrich(ctx context.Context, rel storage.NewRelease) error
	PollState(ctx context.Context, source string) (storage.PollState, bool, error)
	RecordPoll(ctx context.Context, source string, pollErr error) error
}

type Worker struct {
	recorder Recorder
	apple    Apple
	feed     Feed
	store    Store
	log      *slog.Logger
	interval time.Duration
	pause    time.Duration
	now      func() time.Time
}

func New(apple Apple, feed Feed, store Store, log *slog.Logger) *Worker {
	return &Worker{
		apple: apple, feed: feed, store: store, log: log,
		interval: defaultInterval, pause: throttlePause, now: time.Now,
	}
}

// WithRecorder makes Apple a release source and not only a measurement.
func (w *Worker) WithRecorder(r Recorder) *Worker {
	w.recorder = r
	return w
}

// Run compares on a schedule until ctx is canceled. It returns nothing: an
// error from one worker stops the whole process, and a measurement must not be
// able to take the bot down with it.
func (w *Worker) Run(ctx context.Context) {
	timer := time.NewTimer(startDelay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		w.once(ctx)
		timer.Reset(w.interval)
	}
}

// once runs one comparison. The recover is for the same reason Run has no
// error: an unexpected answer from an API on trial would otherwise crash the
// process, and again half an hour after every restart.
func (w *Worker) once(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			w.log.Error("shadow comparison panicked", "panic", r)
		}
	}()

	artists, err := w.store.FollowedArtists(ctx)
	if err != nil {
		w.log.Warn("shadow: could not read followed artists", "err", err)
		return
	}
	if len(artists) == 0 {
		return
	}
	// The feed first: it takes a second, and the Apple pass takes minutes.
	w.finish(ctx, w.readFeed(ctx, artists))
	w.finish(ctx, w.readApple(ctx, artists))
}

func (w *Worker) finish(ctx context.Context, run storage.SourceRun) {
	// A pass cut short by a shutdown says nothing about the source.
	if ctx.Err() != nil {
		return
	}
	if err := w.store.RecordRun(ctx, run); err != nil {
		w.log.Warn("shadow: could not record the run", "source", run.Source, "err", err)
	}
	w.log.Info("shadow run complete", "source", run.Source,
		"requests", run.Requests, "failed", run.Failed, "throttled", run.Throttled,
		"sighted", run.Sighted, "took", w.now().Sub(run.StartedAt).Round(time.Second).String())
}

func (w *Worker) readFeed(ctx context.Context, artists []storage.FollowedArtist) storage.SourceRun {
	run := storage.SourceRun{Source: sourceListenBrainz, StartedAt: w.now(), Requests: 1}

	releases, err := w.feed.FreshReleases(ctx, windowDays)
	if err == nil && len(releases) == 0 {
		// Every artist in MusicBrainz, a whole week: empty is a broken answer.
		err = errors.New("the release feed came back empty")
	}
	if err != nil {
		run.Failed, run.LastError = 1, err.Error()
		return run
	}

	followed := make(map[string]bool, len(artists))
	for _, a := range artists {
		followed[a.MBID] = true
	}
	for i := range releases {
		rel := &releases[i]
		if !rel.Notifiable() {
			continue
		}
		for _, mbid := range rel.ArtistMBIDs {
			if !followed[mbid] {
				continue
			}
			releaseType := rel.PrimaryType
			if rel.SecondaryType != "" {
				releaseType += "/" + rel.SecondaryType
			}
			w.record(ctx, &run, storage.Sighting{
				Source: sourceListenBrainz, ExternalID: rel.ReleaseGroupMBID, ArtistMBID: mbid,
				Title: rel.Title, ArtistCredit: rel.ArtistName,
				ReleaseType: releaseType, ReleaseDate: rel.ReleaseDate,
			})
		}
	}
	return run
}

func (w *Worker) readApple(ctx context.Context, artists []storage.FollowedArtist) storage.SourceRun {
	run := storage.SourceRun{Source: sourceApple, StartedAt: w.now()}
	today := w.now().UTC().Truncate(24 * time.Hour)
	oldest := today.AddDate(0, 0, -windowDays)

	// The first pass with a recorder records a baseline and tells nobody,
	// for the poller's reason: a week of releases new to the table is not
	// new to the person reading.
	notify, recording := w.startRecording(ctx)
	complete := true
	defer func() {
		if recording && ctx.Err() == nil {
			var err error
			if !complete {
				err = errors.New("apple pass stopped early: " + run.LastError)
			}
			if rerr := w.recorder.RecordPoll(ctx, sourceApple, err); rerr != nil {
				w.log.Warn("apple: could not record the poll", "err", rerr)
			}
		}
	}()

	// Releases are gathered over the whole pass and recorded at the end, so
	// that a collaboration knows every followed artist it showed up for: Apple
	// files "STRANGER THAN HEAVEN" under Snoop Dogg, ListenBrainz under Ado, and
	// only with both credited can the two sightings meet.
	var found gathered
	defer func() {
		if recording {
			found.record(ctx, w, notify)
		}
	}()

	for _, a := range artists {
		id := itunes.ArtistID(a.AppleMusic)
		if id == "" {
			continue
		}
		albums, ok := w.lookup(ctx, &run, id)
		if !ok {
			complete = false
			return run
		}
		for i := range albums {
			al := &albums[i]
			// Future dates are kept: whether Apple lists pre-orders, and how
			// early, is one of the things being measured.
			if al.ReleaseDate.Before(oldest) {
				continue
			}
			w.record(ctx, &run, storage.Sighting{
				Source: sourceApple, ExternalID: strconv.FormatInt(al.CollectionID, 10), ArtistMBID: a.MBID,
				Title: al.Title, ArtistCredit: al.ArtistCredit, ReleaseDate: al.ReleaseDate,
			})
			if announceable(al, today) {
				found.add(al, a.MBID, strconv.FormatInt(al.ArtistID, 10) == id)
			}
		}
		if !w.readSongs(ctx, &run, &found, a.MBID, id, albums, oldest, today) {
			complete = false
			return run
		}
	}
	return run
}

// readSongs reads an artist's tracks for two things the album lookup lacks.
//
// Tracks out ahead of their album (D20): "Orange juice" was out on 16.12, its
// album "Smile Week" is due on 27.01, and the album lookup shows only the
// album, with a future date and no tracks.
//
// Previews (D21): Apple's 30-second clip is a property of a track, so the
// first track of each new record is where its preview comes from.
//
// Asked only for artists with a pre-order or a new record of their own, so it
// costs a request only when there can be an answer. ok is false when the pass
// should stop.
func (w *Worker) readSongs(
	ctx context.Context, run *storage.SourceRun, found *gathered,
	artistMBID, id string, albums []itunes.Album, oldest, today time.Time,
) bool {
	preorders := map[int64]*itunes.Album{}
	// Days on which a record of this artist came out. A pre-order album can
	// carry tracks first released on another record: OVERWERK's "INDEX" holds
	// the eight tracks of "Vessel (piano)", all dated 16.12, the day that
	// album came out. Those are the album's, already announced with it — eight
	// "singles" would be noise (found replaying a production copy, C59).
	releasedOn := map[time.Time]bool{}
	// New records of this artist's own that this pass announces, which want
	// a preview.
	fresh := map[int64]bool{}
	for i := range albums {
		al := &albums[i]
		if strconv.FormatInt(al.ArtistID, 10) != id {
			continue
		}
		d := utcDay(al.ReleaseDate)
		if d.After(today) {
			preorders[al.CollectionID] = al
			continue
		}
		releasedOn[d] = true
		if !d.Before(oldest) && announceable(al, today) {
			fresh[al.CollectionID] = true
		}
	}
	if (len(preorders) == 0 && len(fresh) == 0) || w.recorder == nil {
		return true
	}
	songs, ok := w.songs(ctx, run, id)
	if !ok {
		return false
	}
	found.previews(songs, fresh)
	var tracks []*itunes.Song
	for i := range songs {
		s := &songs[i]
		album, isPreRelease := preorders[s.CollectionID]
		if !isPreRelease || strconv.FormatInt(s.ArtistID, 10) != id {
			continue
		}
		if d := utcDay(s.ReleaseDate); d.After(today) || d.Before(oldest) || releasedOn[d] {
			continue
		}
		w.record(ctx, run, storage.Sighting{
			Source: sourceApple, ExternalID: strconv.FormatInt(s.TrackID, 10), ArtistMBID: artistMBID,
			Title: s.Title, ArtistCredit: s.ArtistCredit, ReleaseDate: s.ReleaseDate,
			ReleaseType: "pre-release track",
		})
		found.addTrack(s, album, artistMBID)
		tracks = append(tracks, s)
	}
	if len(fresh) == 0 && len(tracks) == 0 {
		return true
	}
	titles, ok := w.originalTitles(ctx, run, id)
	if !ok {
		return false
	}
	found.originalTitles(titles, songs, fresh, tracks)
	return true
}

func utcDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

// gathered is one pass's announceable Apple releases, in the order first seen.
type gathered struct {
	order []int64
	byID  map[int64]*candidate
}

type candidate struct {
	album *itunes.Album
	// fromAlbum is set for a track released ahead of its album (D20).
	fromAlbum *itunes.Album
	// main is the followed artist Apple files it under; empty when it only
	// features followed artists.
	main     string
	credited []string
	// preview is the track whose 30-second clip goes with it (D21); nil when
	// Apple has none or it was not asked for.
	preview *itunes.Song
	// altTitle is the original of a title the US store translates (C63).
	altTitle string
}

func (g *gathered) add(al *itunes.Album, artistMBID string, isMain bool) {
	if g.byID == nil {
		g.byID = map[int64]*candidate{}
	}
	c, ok := g.byID[al.CollectionID]
	if !ok {
		c = &candidate{album: al}
		g.byID[al.CollectionID] = c
		g.order = append(g.order, al.CollectionID)
	}
	if isMain {
		c.main = artistMBID
	}
	c.credited = append(c.credited, artistMBID)
}

// previews gives each fresh record the preview of its first track. Apple's
// song lookup lists an artist's tracks newest first, so the order they come
// in says nothing about their place on the record.
func (g *gathered) previews(songs []itunes.Song, fresh map[int64]bool) {
	for i := range songs {
		s := &songs[i]
		c, ok := g.byID[s.CollectionID]
		if !ok || !fresh[s.CollectionID] || s.PreviewURL == "" {
			continue
		}
		if c.preview == nil || before(s, c.preview) {
			c.preview = s
		}
	}
}

// originalTitles gives new records their original title where the US store
// shows a translation (C63). Only tracks keep it, albums are translated in the
// Japanese store too, so a record gets the title of its title track, and an
// album without one keeps only the translation.
func (g *gathered) originalTitles(
	titles map[int64]string, songs []itunes.Song, fresh map[int64]bool, tracks []*itunes.Song,
) {
	for i := range songs {
		s := &songs[i]
		c, ok := g.byID[s.CollectionID]
		if !ok || !fresh[s.CollectionID] || c.altTitle != "" {
			continue
		}
		record, track := storage.MatchKey(c.album.Title), storage.MatchKey(s.Title)
		if record != nil && track != nil && *record == *track {
			c.altTitle = titles[s.TrackID]
		}
	}
	for _, s := range tracks {
		g.byID[s.TrackID].altTitle = titles[s.TrackID]
	}
}

// before reports whether a comes earlier on its record than b.
func before(a, b *itunes.Song) bool {
	if a.DiscNumber != b.DiscNumber {
		return a.DiscNumber < b.DiscNumber
	}
	return a.TrackNumber < b.TrackNumber
}

// addTrack adds a track out ahead of its album, as a single of its own: that
// is what it is to somebody listening, and what MusicBrainz files it as.
// Apple's ids are unique across albums and tracks, so the track id can stand
// in the collection id's place.
func (g *gathered) addTrack(s *itunes.Song, album *itunes.Album, artistMBID string) {
	al := &itunes.Album{
		CollectionID: s.TrackID, ArtistID: s.ArtistID,
		Title: s.Title + " - Single", ArtistCredit: s.ArtistCredit, ReleaseDate: s.ReleaseDate,
		URL: s.URL, ArtworkURL: s.ArtworkURL, TrackCount: 1, Explicit: s.Explicit,
	}
	g.add(al, artistMBID, true)
	c := g.byID[al.CollectionID]
	c.fromAlbum = album
	if s.PreviewURL != "" {
		c.preview = s
	}
}

// record announces what this pass found. A record that only features followed
// artists is left to ListenBrainz, which credits everybody: filed here under a
// guest, it would be announced under the wrong name. If ListenBrainz has
// already found it, though, Apple's details go to that row, and a notification
// waiting for Apple goes out (D22).
func (g *gathered) record(ctx context.Context, w *Worker, notify bool) {
	for _, id := range g.order {
		c := g.byID[id]
		if ctx.Err() != nil {
			return
		}
		if c.main == "" {
			if err := w.recorder.Enrich(ctx, newRelease(c, c.credited[0])); err != nil {
				w.log.Error("apple: could not add to a release", "collection", id, "err", err)
			}
			continue
		}
		w.recordRelease(ctx, c, notify)
	}
}

// startRecording reports whether releases are recorded this pass, and whether
// anybody is told about them.
func (w *Worker) startRecording(ctx context.Context) (notify, recording bool) {
	if w.recorder == nil {
		return false, false
	}
	state, found, err := w.recorder.PollState(ctx, sourceApple)
	if err != nil {
		w.log.Warn("apple: could not read the poll state, recording nothing", "err", err)
		return false, false
	}
	first := !found || state.LastOKAt.IsZero()
	if first {
		w.log.Info("apple: first pass, recording a baseline without notifying anyone")
	}
	return !first, true
}

// announceable is the Apple side of what the poller announces: released (not
// a pre-order) and not a DJ mix or a compilation.
func announceable(al *itunes.Album, today time.Time) bool {
	if al.ReleaseDate.UTC().Truncate(24 * time.Hour).After(today) {
		return false
	}
	return al.Notifiable()
}

func (w *Worker) recordRelease(ctx context.Context, c *candidate, notify bool) {
	al := c.album
	out, err := w.recorder.Record(ctx, newRelease(c, c.main), notify)
	if err != nil {
		w.log.Error("apple: could not record a release", "collection", al.CollectionID, "err", err)
		return
	}
	if out.Created && notify {
		w.log.Info("new release", "source", sourceApple, "artist", al.ArtistCredit,
			"title", al.Title, "date", al.ReleaseDate.Format(time.DateOnly), "notified", out.Notified)
	}
}

func newRelease(c *candidate, artistMBID string) storage.NewRelease {
	al := c.album
	return storage.NewRelease{
		AppleCollectionID: al.CollectionID,
		AppleURL:          al.URL,
		ArtistMBID:        artistMBID,
		CreditedMBIDs:     c.credited,
		Title:             al.DisplayTitle(),
		AltTitle:          c.altTitle,
		PrimaryType:       al.PrimaryType(),
		ReleaseDate:       al.ReleaseDate.UTC().Truncate(24 * time.Hour),
		AppleCoverURL:     al.ArtworkURL,
		Explicit:          &al.Explicit,
		TrackCount:        al.TrackCount,
		FromAlbum:         fromAlbumTitle(c.fromAlbum),
		FromAlbumDate:     fromAlbumDate(c.fromAlbum),
		PreviewURL:        previewURL(c.preview),
		PreviewTitle:      previewTitle(c.preview),
	}
}

// lookup asks about one artist. ok is false when the pass should stop; an
// ordinary failure costs only that artist.
func (w *Worker) lookup(ctx context.Context, run *storage.SourceRun, id string) (albums []itunes.Album, ok bool) {
	return retrying(ctx, w, run, id, w.apple.ArtistAlbums)
}

// songs asks for an artist's tracks, the same way.
func (w *Worker) songs(ctx context.Context, run *storage.SourceRun, id string) ([]itunes.Song, bool) {
	return retrying(ctx, w, run, id, w.apple.ArtistSongs)
}

// originalTitles asks what the same tracks are called in Japan, the same way.
func (w *Worker) originalTitles(
	ctx context.Context, run *storage.SourceRun, id string,
) (map[int64]string, bool) {
	return retrying(ctx, w, run, id, w.apple.OriginalSongTitles)
}

func retrying[T any](
	ctx context.Context, w *Worker, run *storage.SourceRun, id string,
	ask func(context.Context, string) (T, error),
) (T, bool) {
	var none T
	for refusals := 0; ; {
		run.Requests++
		got, err := ask(ctx, id)
		if err == nil {
			return got, true
		}
		if ctx.Err() != nil {
			return none, false
		}
		run.LastError = err.Error()
		if !errors.Is(err, itunes.ErrThrottled) {
			run.Failed++
			w.log.Warn("shadow: apple lookup failed", "artist_id", id, "err", err)
			return none, true
		}

		run.Throttled++
		refusals++
		if refusals >= maxThrottled {
			return none, false
		}
		select {
		case <-ctx.Done():
			return none, false
		case <-time.After(w.pause):
		}
	}
}

func (w *Worker) record(ctx context.Context, run *storage.SourceRun, g storage.Sighting) {
	if err := w.store.RecordSighting(ctx, g); err != nil {
		run.LastError = err.Error()
		w.log.Warn("shadow: could not record a sighting", "err", err)
		return
	}
	run.Sighted++
}

func fromAlbumTitle(al *itunes.Album) string {
	if al == nil {
		return ""
	}
	return al.DisplayTitle()
}

func fromAlbumDate(al *itunes.Album) time.Time {
	if al == nil {
		return time.Time{}
	}
	return utcDay(al.ReleaseDate)
}

func previewURL(s *itunes.Song) string {
	if s == nil {
		return ""
	}
	return s.PreviewURL
}

func previewTitle(s *itunes.Song) string {
	if s == nil {
		return ""
	}
	return s.Title
}
