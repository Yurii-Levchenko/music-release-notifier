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
