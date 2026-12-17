// Package shadow compares two release sources without telling anybody.
//
// Apple's catalog may become the main source (SPEC.md D17). Until that is
// decided, this worker reads it and ListenBrainz on one schedule and writes
// down what each showed and when. It has no way to send a message: its store
// can only write sightings, and the poller keeps working exactly as before.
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

	// Three hours is the resolution of "who showed it first". Both sources are
	// read at the same moments, so neither wins by being asked more often.
	defaultInterval = 3 * time.Hour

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
}

// Feed is the slice of ListenBrainz this needs.
type Feed interface {
	FreshReleases(ctx context.Context, days int) ([]listenbrainz.Release, error)
}

// Store deliberately cannot reach releases or notifications.
type Store interface {
	FollowedArtists(ctx context.Context) ([]storage.FollowedArtist, error)
	RecordSighting(ctx context.Context, g storage.Sighting) error
	RecordRun(ctx context.Context, r storage.SourceRun) error
}

type Worker struct {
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
// process, and again three hours after every restart.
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
	oldest := w.now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -windowDays)

	for _, a := range artists {
		id := itunes.ArtistID(a.AppleMusic)
		if id == "" {
			continue
		}
		albums, ok := w.lookup(ctx, &run, id)
		if !ok {
			return run
		}
		for _, al := range albums {
			// Future dates are kept: whether Apple lists pre-orders, and how
			// early, is one of the things being measured.
			if al.ReleaseDate.Before(oldest) {
				continue
			}
			w.record(ctx, &run, storage.Sighting{
				Source: sourceApple, ExternalID: strconv.FormatInt(al.CollectionID, 10), ArtistMBID: a.MBID,
				Title: al.Title, ArtistCredit: al.ArtistCredit, ReleaseDate: al.ReleaseDate,
			})
		}
	}
	return run
}

// lookup asks about one artist. ok is false when the pass should stop; an
// ordinary failure costs only that artist.
func (w *Worker) lookup(ctx context.Context, run *storage.SourceRun, id string) (albums []itunes.Album, ok bool) {
	for refusals := 0; ; {
		run.Requests++
		albums, err := w.apple.ArtistAlbums(ctx, id)
		if err == nil {
			return albums, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		run.LastError = err.Error()
		if !errors.Is(err, itunes.ErrThrottled) {
			run.Failed++
			w.log.Warn("shadow: apple lookup failed", "artist_id", id, "err", err)
			return nil, true
		}

		run.Throttled++
		refusals++
		if refusals >= maxThrottled {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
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
