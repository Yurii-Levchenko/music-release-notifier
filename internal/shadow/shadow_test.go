package shadow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/itunes"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/listenbrainz"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

var today = time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)

type fakeApple struct {
	calls []string
	reply func(call int, id string) ([]itunes.Album, error)
}

func (f *fakeApple) ArtistAlbums(_ context.Context, id string) ([]itunes.Album, error) {
	f.calls = append(f.calls, id)
	return f.reply(len(f.calls), id)
}

type fakeFeed struct {
	releases []listenbrainz.Release
	err      error
}

func (f fakeFeed) FreshReleases(context.Context, int) ([]listenbrainz.Release, error) {
	return f.releases, f.err
}

type fakeStore struct {
	artists   []storage.FollowedArtist
	sightings []storage.Sighting
	runs      map[string]storage.SourceRun
}

func (f *fakeStore) FollowedArtists(context.Context) ([]storage.FollowedArtist, error) {
	return f.artists, nil
}

func (f *fakeStore) RecordSighting(_ context.Context, g storage.Sighting) error {
	f.sightings = append(f.sightings, g)
	return nil
}

func (f *fakeStore) RecordRun(_ context.Context, r storage.SourceRun) error {
	f.runs[r.Source] = r
	return nil
}

func newStore(artists int) *fakeStore {
	s := &fakeStore{runs: map[string]storage.SourceRun{}}
	for i := 1; i <= artists; i++ {
		s.artists = append(s.artists, storage.FollowedArtist{
			MBID: fmt.Sprintf("mbid-%d", i), AppleMusic: fmt.Sprintf("https://music.apple.com/us/artist/%d", i),
		})
	}
	return s
}

func worker(a Apple, f Feed, s Store) *Worker {
	w := New(a, f, s, slog.New(slog.DiscardHandler))
	w.now = func() time.Time { return today }
	w.pause = 0
	return w
}

func day(offset int) time.Time { return today.Truncate(24*time.Hour).AddDate(0, 0, offset) }

func TestAppleKeepsTheWindowAndPreorders(t *testing.T) {
	store := newStore(1)
	store.artists = append(store.artists, storage.FollowedArtist{MBID: "no-link"})
	apple := &fakeApple{reply: func(int, string) ([]itunes.Album, error) {
		return []itunes.Album{
			{CollectionID: 1, ReleaseDate: day(-8)},
			{CollectionID: 2, ReleaseDate: day(-7)},
			{CollectionID: 3, ReleaseDate: day(0)},
			{CollectionID: 4, ReleaseDate: day(30)},
		}, nil
	}}
	worker(apple, fakeFeed{err: errors.New("down")}, store).once(context.Background())

	if len(apple.calls) != 1 {
		t.Errorf("an artist without an Apple link was looked up: %v", apple.calls)
	}
	if len(store.sightings) != 3 || store.sightings[0].ExternalID != "2" {
		t.Errorf("want releases 2, 3 and 4, got %+v", store.sightings)
	}
	if r := store.runs[sourceListenBrainz]; r.Failed != 1 || r.LastError == "" {
		t.Errorf("the feed failure was not recorded: %+v", r)
	}
}

func TestOneFailureCostsOneArtist(t *testing.T) {
	store := newStore(3)
	apple := &fakeApple{reply: func(_ int, id string) ([]itunes.Album, error) {
		if id == "2" {
			return nil, errors.New("http 500")
		}
		return []itunes.Album{{CollectionID: 9, ReleaseDate: day(0)}}, nil
	}}
	worker(apple, fakeFeed{}, store).once(context.Background())

	if r := store.runs[sourceApple]; r.Requests != 3 || r.Failed != 1 || r.Throttled != 0 || r.Sighted != 2 {
		t.Errorf("unexpected run: %+v", r)
	}
}

func TestThrottlingIsRetriedOnceThenEndsThePass(t *testing.T) {
	refused := fmt.Errorf("%w: http 403", itunes.ErrThrottled)

	store := newStore(2)
	once := &fakeApple{reply: func(call int, _ string) ([]itunes.Album, error) {
		if call == 1 {
			return nil, refused
		}
		return nil, nil
	}}
	worker(once, fakeFeed{}, store).once(context.Background())
	if r := store.runs[sourceApple]; len(once.calls) != 3 || r.Throttled != 1 || r.Failed != 0 {
		t.Errorf("a single refusal should be retried: calls %v, run %+v", once.calls, r)
	}

	store = newStore(5)
	always := &fakeApple{reply: func(int, string) ([]itunes.Album, error) { return nil, refused }}
	worker(always, fakeFeed{}, store).once(context.Background())
	if r := store.runs[sourceApple]; len(always.calls) != 2 || r.Throttled != 2 {
		t.Errorf("the pass should stop after two refusals: calls %v, run %+v", always.calls, r)
	}
}

func TestFeedIsFilteredLikeThePoller(t *testing.T) {
	store := newStore(2)
	feed := fakeFeed{releases: []listenbrainz.Release{
		{ReleaseGroupMBID: "joint", ArtistMBIDs: []string{"mbid-1", "stranger", "mbid-2"}, PrimaryType: "Single", SecondaryType: "Remix"},
		{ReleaseGroupMBID: "mix", ArtistMBIDs: []string{"mbid-1"}, PrimaryType: "Album", SecondaryType: "DJ-mix"},
		{ReleaseGroupMBID: "other", ArtistMBIDs: []string{"stranger"}, PrimaryType: "Album"},
	}}
	apple := &fakeApple{reply: func(int, string) ([]itunes.Album, error) { return nil, nil }}
	worker(apple, feed, store).once(context.Background())

	if len(store.sightings) != 2 || store.sightings[0].ReleaseType != "Single/Remix" ||
		store.sightings[1].ArtistMBID != "mbid-2" {
		t.Errorf("want the joint release once per followed artist, got %+v", store.sightings)
	}
}

func TestAPanicDoesNotEscape(_ *testing.T) {
	apple := &fakeApple{reply: func(int, string) ([]itunes.Album, error) { panic("unexpected") }}
	worker(apple, fakeFeed{}, newStore(1)).once(context.Background())
}
