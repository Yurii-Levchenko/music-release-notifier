package itunes

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/time/rate"
)

func testClient(t *testing.T, status int, body string) (client *Client, query *string) {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RawQuery + " ua=" + r.UserAgent()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	c := New()
	c.baseURL = srv.URL
	c.limiter = rate.NewLimiter(rate.Inf, 1)
	return c, &got
}

func TestArtistAlbums(t *testing.T) {
	c, query := testClient(t, http.StatusOK, `{"resultCount":3,"results":[
		{"wrapperType":"artist","artistName":"Drake","artistId":271256},
		{"wrapperType":"collection","collectionId":7,"collectionName":"Ya Hit - Single","artistName":"Future","releaseDate":"2026-11-06T08:00:00Z"},
		{"wrapperType":"collection","collectionId":8,"collectionName":"No date","artistName":"Drake","releaseDate":""}]}`)

	albums, err := c.ArtistAlbums(context.Background(), "271256")
	if err != nil {
		t.Fatal(err)
	}
	if len(albums) != 1 || albums[0].CollectionID != 7 || albums[0].ArtistCredit != "Future" ||
		albums[0].ReleaseDate.Format("2006-01-02") != "2026-11-06" {
		t.Fatalf("unexpected albums: %+v", albums)
	}
	for _, want := range []string{"id=271256", "entity=album", "limit=200"} {
		if !strings.Contains(*query, want) {
			t.Errorf("request %q is missing %s", *query, want)
		}
	}
	// The operator's contact address belongs to MusicBrainz, which asks for it.
	if strings.Contains(*query, "@") {
		t.Errorf("a contact address was sent to Apple: %q", *query)
	}
}

func TestThrottlingIsDistinctFromFailure(t *testing.T) {
	for status, throttled := range map[int]bool{403: true, 429: true, 500: false, 404: false} {
		c, _ := testClient(t, status, "")
		_, err := c.ArtistAlbums(context.Background(), "1")
		if err == nil || errors.Is(err, ErrThrottled) != throttled {
			t.Errorf("status %d: throttled should be %v, got %v", status, throttled, err)
		}
	}
}

func TestDeadIDAndGarbageAreErrors(t *testing.T) {
	for _, body := range []string{`{"resultCount":0,"results":[]}`, `<html>`} {
		c, _ := testClient(t, http.StatusOK, body)
		if _, err := c.ArtistAlbums(context.Background(), "1"); err == nil {
			t.Errorf("body %q must not read as an artist with no releases", body)
		}
	}
}

func TestArtistID(t *testing.T) {
	for link, want := range map[string]string{
		"https://music.apple.com/us/artist/271256":       "271256",
		"https://music.apple.com/us/artist/drake/271256": "271256",
		"https://music.apple.com/artist/id271256?uo=4":   "271256",
		"https://music.apple.com/us/artist/271256/":      "271256",
		"https://music.apple.com/us/album/1440818588":    "",
		"https://music.apple.com/us/artist/drake":        "",
		"": "",
	} {
		if got := ArtistID(link); got != want {
			t.Errorf("ArtistID(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestArtistAlbumsReadsTheUsefulFields(t *testing.T) {
	c, _ := testClient(t, http.StatusOK, `{"results":[
		{"wrapperType":"artist","artistId":17976294},
		{"wrapperType":"collection","collectionId":6842484592,"artistId":17976294,
		 "collectionName":"Play with the Voice - Single","artistName":"Armin van Buuren",
		 "releaseDate":"2026-12-18T08:00:00Z",
		 "collectionViewUrl":"https://music.apple.com/us/album/play-with-the-voice-single/6842484592?uo=4",
		 "artworkUrl100":"https://is1-ssl.mzstatic.com/image/thumb/Music211/v4/a5/x.png/100x100bb.jpg",
		 "trackCount":2,"collectionExplicitness":"explicit","primaryGenreName":"Trance"}]}`)
	albums, err := c.ArtistAlbums(context.Background(), "17976294")
	if err != nil || len(albums) != 1 {
		t.Fatalf("albums %+v, err %v", albums, err)
	}
	a := albums[0]
	if a.ArtistID != 17976294 || a.TrackCount != 2 || !a.Explicit || a.Genre != "Trance" {
		t.Errorf("fields not read: %+v", a)
	}
	if a.URL != "https://music.apple.com/us/album/play-with-the-voice-single/6842484592" {
		t.Errorf("URL %q should have lost its tracking query", a.URL)
	}
	if a.ArtworkURL != "https://is1-ssl.mzstatic.com/image/thumb/Music211/v4/a5/x.png/1200x1200bb.jpg" {
		t.Errorf("ArtworkURL %q", a.ArtworkURL)
	}
	if a.PrimaryType() != "Single" || a.DisplayTitle() != "Play with the Voice" {
		t.Errorf("type %q, title %q", a.PrimaryType(), a.DisplayTitle())
	}
}

func TestAlbumTypeAndFilter(t *testing.T) {
	for title, want := range map[string]string{
		"Easy - Single": "Single", "Nothing Burns Like Love - EP": "EP",
		"the eternal sunshine tour live": "Album", "Single Ladies": "Album",
	} {
		if got := (Album{Title: title}).PrimaryType(); got != want {
			t.Errorf("%q: type %q, want %q", title, got, want)
		}
	}
	for title, want := range map[string]bool{
		"Asot 1308 - A State of Trance Episode 1308 (DJ Mix)": false,
		"Greatest Hits": false,
		"Easy - Single": true,
	} {
		if got := (Album{Title: title}).Notifiable(); got != want {
			t.Errorf("%q: notifiable %v, want %v", title, got, want)
		}
	}
}

func TestArtworkNeedsTheExpectedShape(t *testing.T) {
	for in, want := range map[string]string{
		"https://a.mzstatic.com/x/100x100bb.jpg": "https://a.mzstatic.com/x/1200x1200bb.jpg",
		"http://a.mzstatic.com/x/100x100bb.jpg":  "",
		"https://a.mzstatic.com/x/cover.jpg":     "",
		"":                                       "",
	} {
		if got := artwork(in, 1200); got != want {
			t.Errorf("artwork(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestArtistSongsReadsTracks(t *testing.T) {
	c, query := testClient(t, http.StatusOK, `{"results":[
		{"wrapperType":"artist","artistId":1},
		{"wrapperType":"track","trackId":6841847160,"artistId":1,"trackName":"Orange juice",
		 "artistName":"aimyon","releaseDate":"2026-12-16T08:00:00Z","collectionId":6841847154,
		 "collectionName":"Smile Week","trackViewUrl":"https://music.apple.com/us/song/orange-juice/6841847160?uo=4",
		 "artworkUrl100":"https://a.mzstatic.com/x/100x100bb.jpg","trackExplicitness":"notExplicit",
		 "discNumber":1,"trackNumber":4,"previewUrl":"https://audio-ssl.itunes.apple.com/p/x.m4a"}]}`)
	songs, err := c.ArtistSongs(context.Background(), "1")
	if err != nil || len(songs) != 1 {
		t.Fatalf("songs %+v, err %v", songs, err)
	}
	s := songs[0]
	if s.TrackID != 6841847160 || s.CollectionID != 6841847154 || s.AlbumTitle != "Smile Week" ||
		s.URL != "https://music.apple.com/us/song/orange-juice/6841847160" || s.Explicit ||
		s.DiscNumber != 1 || s.TrackNumber != 4 || s.PreviewURL != "https://audio-ssl.itunes.apple.com/p/x.m4a" {
		t.Errorf("song %+v", s)
	}
	if !strings.Contains(*query, "entity=song") {
		t.Errorf("request %q did not ask for songs", *query)
	}
}

func TestOriginalSongTitlesAsksTheJapaneseStore(t *testing.T) {
	c, query := testClient(t, http.StatusOK, `{"results":[{"wrapperType":"artist"},
		{"wrapperType":"track","trackId":91,"trackName":"患者A","releaseDate":"2026-10-24T12:00:00Z"}]}`)
	got, err := c.OriginalSongTitles(context.Background(), "1492604670")
	if err != nil || got[91] != "患者A" || !strings.Contains(*query, "country=JP") {
		t.Fatalf("titles %v, query %q, err %v", got, *query, err)
	}
}
