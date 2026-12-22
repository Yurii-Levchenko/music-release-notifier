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
	calls     []string
	reply     func(call int, id string) ([]itunes.Album, error)
	songs     []itunes.Song
	songCalls []string
	originals map[int64]string
}

func (f *fakeApple) OriginalSongTitles(context.Context, string) (map[int64]string, error) {
	return f.originals, nil
}

func (f *fakeApple) ArtistSongs(_ context.Context, id string) ([]itunes.Song, error) {
	f.songCalls = append(f.songCalls, id)
	return f.songs, nil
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

type fakeRecorder struct {
	everOK   bool
	recorded []storage.NewRelease
	enriched []storage.NewRelease
	notify   []bool
	polls    []error
}

func (f *fakeRecorder) Record(_ context.Context, rel storage.NewRelease, notify bool) (storage.FanOut, error) {
	f.recorded = append(f.recorded, rel)
	f.notify = append(f.notify, notify)
	return storage.FanOut{Created: true}, nil
}

func (f *fakeRecorder) Enrich(_ context.Context, rel storage.NewRelease) error {
	f.enriched = append(f.enriched, rel)
	return nil
}

func (f *fakeRecorder) PollState(context.Context, string) (storage.PollState, bool, error) {
	if !f.everOK {
		return storage.PollState{}, false, nil
	}
	return storage.PollState{LastOKAt: today.Add(-3 * time.Hour)}, true, nil
}

func (f *fakeRecorder) RecordPoll(_ context.Context, _ string, err error) error {
	f.polls = append(f.polls, err)
	return nil
}

func appleCatalog(int, string) ([]itunes.Album, error) {
	return []itunes.Album{
		{CollectionID: 1, ArtistID: 1, Title: "Easy - Single", ReleaseDate: day(-2),
			URL: "https://music.apple.com/us/album/easy/1", ArtworkURL: "https://a/1200x1200bb.jpg"},
		{CollectionID: 2, ArtistID: 99, Title: "Guest Spot", ReleaseDate: day(-1)},
		{CollectionID: 3, ArtistID: 1, Title: "Smile Week", ReleaseDate: day(40)},
		{CollectionID: 4, ArtistID: 1, Title: "Episode 1 (DJ Mix)", ReleaseDate: day(-1)},
		{CollectionID: 5, ArtistID: 1, Title: "Old Album", ReleaseDate: day(-30)},
	}, nil
}

// Only what the poller would announce: out, by this artist, not a DJ mix,
// inside the window. Everything stays a sighting.
func TestAppleRecordsOnlyAnnounceableReleases(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{everOK: true}
	w := worker(&fakeApple{reply: appleCatalog}, fakeFeed{}, store).WithRecorder(rec)

	w.readApple(context.Background(), store.artists)

	if len(rec.recorded) != 1 {
		t.Fatalf("recorded %+v, want only Easy", rec.recorded)
	}
	got := rec.recorded[0]
	if got.AppleCollectionID != 1 || got.Title != "Easy" || got.PrimaryType != "Single" ||
		got.ArtistMBID != "mbid-1" || got.AppleCoverURL == "" || got.CoverURL != "" || got.AppleURL == "" || !rec.notify[0] {
		t.Fatalf("recorded %+v notify=%v", got, rec.notify[0])
	}
	// The guest spot is not announced, but may complete a row ListenBrainz
	// made (D22), under the followed artist.
	if len(rec.enriched) != 1 || rec.enriched[0].AppleCollectionID != 2 || rec.enriched[0].ArtistMBID != "mbid-1" {
		t.Fatalf("enriched %+v, want the guest spot", rec.enriched)
	}
	if len(store.sightings) != 4 {
		t.Fatalf("%d sightings, want 4 (all but the one outside the window)", len(store.sightings))
	}
	if len(rec.polls) != 1 || rec.polls[0] != nil {
		t.Fatalf("polls %v, want one success", rec.polls)
	}
}

func TestAppleFirstPassTellsNobody(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{}
	worker(&fakeApple{reply: appleCatalog}, fakeFeed{}, store).WithRecorder(rec).
		readApple(context.Background(), store.artists)
	if len(rec.recorded) != 1 || rec.notify[0] {
		t.Fatalf("recorded %d, notify %v — want a silent baseline", len(rec.recorded), rec.notify)
	}
}

func TestAnAppleOutageIsAFailedPoll(t *testing.T) {
	store, rec := newStore(2), &fakeRecorder{everOK: true}
	apple := &fakeApple{reply: func(int, string) ([]itunes.Album, error) {
		return nil, fmt.Errorf("%w: http 429", itunes.ErrThrottled)
	}}
	worker(apple, fakeFeed{}, store).WithRecorder(rec).readApple(context.Background(), store.artists)
	if len(rec.polls) != 1 || rec.polls[0] == nil {
		t.Fatalf("polls %v, want one failure", rec.polls)
	}
}

// "Orange juice" (16.12) ahead of "Smile Week" (27.01): announced as a single
// that says which album it is from. Tracks of albums already out are the
// album's, and nobody's songs are asked for without a pre-order.
func TestATrackAheadOfItsAlbumIsASingle(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{everOK: true}
	apple := &fakeApple{
		reply: func(int, string) ([]itunes.Album, error) {
			return []itunes.Album{{CollectionID: 50, ArtistID: 1, Title: "Smile Week", ReleaseDate: day(40)}}, nil
		},
		songs: []itunes.Song{
			{TrackID: 51, ArtistID: 1, Title: "Orange juice", ReleaseDate: day(-2), CollectionID: 50,
				URL: "https://music.apple.com/us/song/orange-juice/51", ArtworkURL: "https://a/1200x1200bb.jpg"},
			{TrackID: 52, ArtistID: 1, Title: "Not out yet", ReleaseDate: day(40), CollectionID: 50},
			{TrackID: 53, ArtistID: 1, Title: "From an old album", ReleaseDate: day(-1), CollectionID: 9},
			{TrackID: 54, ArtistID: 7, Title: "Somebody else's", ReleaseDate: day(-1), CollectionID: 50},
		},
	}
	worker(apple, fakeFeed{}, store).WithRecorder(rec).readApple(context.Background(), store.artists)

	if len(rec.recorded) != 1 {
		t.Fatalf("recorded %+v, want only Orange juice", rec.recorded)
	}
	got := rec.recorded[0]
	if got.AppleCollectionID != 51 || got.Title != "Orange juice" || got.PrimaryType != "Single" ||
		got.FromAlbum != "Smile Week" || !got.FromAlbumDate.Equal(day(40)) || got.TrackCount != 1 {
		t.Fatalf("recorded %+v", got)
	}
}

func TestNoSongLookupWithNothingNew(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{everOK: true}
	apple := &fakeApple{reply: func(int, string) ([]itunes.Album, error) {
		return []itunes.Album{
			{CollectionID: 1, ArtistID: 1, Title: "Easy - Single", ReleaseDate: day(-30)},
			// New, but filed under somebody else: not this artist's to preview.
			{CollectionID: 2, ArtistID: 9, Title: "Guest Spot - Single", ReleaseDate: day(-2)},
		}, nil
	}}
	worker(apple, fakeFeed{}, store).WithRecorder(rec).readApple(context.Background(), store.artists)
	if len(apple.songCalls) != 0 {
		t.Fatalf("asked for songs %d times with no pre-order or new record", len(apple.songCalls))
	}
}

// D21: a new record's preview is its first track's, whatever order Apple
// lists the tracks in.
func TestANewRecordGetsItsFirstTracksPreview(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{everOK: true}
	apple := &fakeApple{
		reply: func(int, string) ([]itunes.Album, error) {
			return []itunes.Album{{CollectionID: 70, ArtistID: 1, Title: "Oh Christmas Trees - EP", ReleaseDate: day(-1), TrackCount: 3}}, nil
		},
		songs: []itunes.Song{
			{TrackID: 73, ArtistID: 1, Title: "Third", CollectionID: 70, DiscNumber: 1, TrackNumber: 3, PreviewURL: "p3"},
			{TrackID: 71, ArtistID: 1, Title: "First", CollectionID: 70, DiscNumber: 1, TrackNumber: 1, PreviewURL: "p1"},
			{TrackID: 72, ArtistID: 1, Title: "Second", CollectionID: 70, DiscNumber: 1, TrackNumber: 2, PreviewURL: "p2"},
			{TrackID: 80, ArtistID: 1, Title: "Old", CollectionID: 9, DiscNumber: 1, TrackNumber: 1, PreviewURL: "old"},
		},
	}
	worker(apple, fakeFeed{}, store).WithRecorder(rec).readApple(context.Background(), store.artists)
	if len(rec.recorded) != 1 || rec.recorded[0].PreviewURL != "p1" || rec.recorded[0].PreviewTitle != "First" {
		t.Fatalf("recorded %+v", rec.recorded)
	}
}

// OVERWERK: "Vessel (piano)" came out on 16.12 and its eight tracks also sit
// on the pre-order "INDEX", dated 16.12. They are the album's tracks, not
// eight singles.
func TestTracksOfAnAlbumAlreadyOutAreNotSingles(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{everOK: true}
	apple := &fakeApple{
		reply: func(int, string) ([]itunes.Album, error) {
			return []itunes.Album{
				{CollectionID: 60, ArtistID: 1, Title: "Vessel (piano)", ReleaseDate: day(-3), TrackCount: 8},
				{CollectionID: 61, ArtistID: 1, Title: "INDEX", ReleaseDate: day(26)},
			}, nil
		},
		songs: []itunes.Song{
			{TrackID: 62, ArtistID: 1, Title: "Beyond (piano)", ReleaseDate: day(-3), CollectionID: 61},
			{TrackID: 63, ArtistID: 1, Title: "Geist (piano)", ReleaseDate: day(-3), CollectionID: 61},
		},
	}
	worker(apple, fakeFeed{}, store).WithRecorder(rec).readApple(context.Background(), store.artists)
	if len(rec.recorded) != 1 || rec.recorded[0].AppleCollectionID != 60 {
		t.Fatalf("recorded %+v, want only the album", rec.recorded)
	}
}

// C63: the US store translates Japanese titles. A record gets the original of
// its title track, a pre-release track its own; other tracks lend nothing.
func TestTranslatedTitlesKeepTheirOriginal(t *testing.T) {
	store, rec := newStore(1), &fakeRecorder{everOK: true}
	apple := &fakeApple{
		reply: func(int, string) ([]itunes.Album, error) {
			return []itunes.Album{
				{CollectionID: 90, ArtistID: 1, Title: "Patient A - Single", ReleaseDate: day(-1)},
				{CollectionID: 95, ArtistID: 1, Title: "Next Album", ReleaseDate: day(30)},
			}, nil
		},
		songs: []itunes.Song{
			{TrackID: 92, ArtistID: 1, Title: "B-side", CollectionID: 90, ReleaseDate: day(-1)},
			{TrackID: 91, ArtistID: 1, Title: "Patient A", CollectionID: 90, ReleaseDate: day(-1)},
			{TrackID: 96, ArtistID: 1, Title: "Shinka", CollectionID: 95, ReleaseDate: day(-3)},
		},
		originals: map[int64]string{91: "患者A", 92: "裏", 96: "シンカ"},
	}
	worker(apple, fakeFeed{}, store).WithRecorder(rec).readApple(context.Background(), store.artists)
	got := map[string]string{}
	for i := range rec.recorded {
		got[rec.recorded[i].Title] = rec.recorded[i].AltTitle
	}
	if len(got) != 2 || got["Patient A"] != "患者A" || got["Shinka"] != "シンカ" {
		t.Fatalf("original titles %v", got)
	}
}
