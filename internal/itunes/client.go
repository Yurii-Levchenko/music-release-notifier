// Package itunes reads an artist's releases from Apple's public catalog.
//
// The iTunes Search API needs no key and costs nothing, and for the artists
// followed here it knew about more releases than MusicBrainz did (SPEC.md C54).
// The price is its shape: there is no feed, so it is one request per artist,
// under a documented limit of roughly twenty a minute.
package itunes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

const (
	defaultBaseURL = "https://itunes.apple.com"

	// "Approximately 20 calls per minute (subject to change)". Seventeen, so
	// that being slightly wrong about "approximately" costs nothing.
	requestInterval = 3500 * time.Millisecond

	requestTimeout = 30 * time.Second

	// The most one lookup returns. Not a smaller number: sort=recent does not
	// strictly sort by date, so a short page can miss a new release.
	lookupLimit = 200

	// 200 albums are about 210 KB.
	maxResponseBytes = 8 << 20

	// Without the contact address the MusicBrainz clients send: Apple does not
	// ask for one, so it is not given one.
	userAgent = "music-release-bot/1.0"
)

// ErrThrottled means Apple refused the request for its rate, not its content.
// Separate from other failures because the cure is waiting, for every artist.
var ErrThrottled = errors.New("itunes: throttled")

// Album is one entry of an artist's catalog. Apple calls everything an album;
// a single is one whose title ends in " - Single".
type Album struct {
	CollectionID int64
	// ArtistID is the main artist. A lookup also returns records the artist
	// only appears on, under somebody else's id.
	ArtistID     int64
	Title        string
	ArtistCredit string
	ReleaseDate  time.Time
	// URL is the release's own page in Apple Music.
	URL string
	// ArtworkURL is the cover at 1200 px. Apple serves any size from the same
	// path; 1200 is what Telegram shows anyway.
	ArtworkURL string
	TrackCount int
	Explicit   bool
	Genre      string
}

// PrimaryType maps Apple's naming onto the types the bot announces. Apple has
// no type field: a single or an EP is marked in the title, and everything else
// is an album.
func (a Album) PrimaryType() string {
	switch {
	case strings.HasSuffix(a.Title, " - Single"):
		return "Single"
	case strings.HasSuffix(a.Title, " - EP"):
		return "EP"
	default:
		return "Album"
	}
}

// Notifiable leaves out what the ListenBrainz side leaves out by secondary
// type (DJ mixes, compilations, interviews), as far as Apple's titles show it.
func (a Album) Notifiable() bool {
	t := strings.ToLower(a.Title)
	for _, marker := range []string{"dj mix", "(mixed)", "interview", "greatest hits", "best of"} {
		if strings.Contains(t, marker) {
			return false
		}
	}
	return true
}

// DisplayTitle is the title without Apple's " - Single" / " - EP" suffix: the
// type is shown separately.
func (a Album) DisplayTitle() string {
	return strings.TrimSuffix(strings.TrimSuffix(a.Title, " - Single"), " - EP")
}

type Client struct {
	httpClient *http.Client
	baseURL    string
	limiter    *rate.Limiter
}

func New() *Client {
	return &Client{
		httpClient: &http.Client{Timeout: requestTimeout},
		baseURL:    defaultBaseURL,
		limiter:    rate.NewLimiter(rate.Every(requestInterval), 1),
	}
}

type lookupResponse struct {
	Results []struct {
		WrapperType       string `json:"wrapperType"`
		CollectionID      int64  `json:"collectionId"`
		ArtistID          int64  `json:"artistId"`
		CollectionName    string `json:"collectionName"`
		ArtistName        string `json:"artistName"`
		ReleaseDate       string `json:"releaseDate"`
		ViewURL           string `json:"collectionViewUrl"`
		Artwork100        string `json:"artworkUrl100"`
		TrackCount        int    `json:"trackCount"`
		Explicitness      string `json:"collectionExplicitness"`
		Genre             string `json:"primaryGenreName"`
		TrackID           int64  `json:"trackId"`
		TrackName         string `json:"trackName"`
		TrackViewURL      string `json:"trackViewUrl"`
		TrackExplicitness string `json:"trackExplicitness"`
		DiscNumber        int    `json:"discNumber"`
		TrackNumber       int    `json:"trackNumber"`
		PreviewURL        string `json:"previewUrl"`
	} `json:"results"`
}

// ArtistAlbums returns what the US store lists for an artist, including records
// they only appear on. It waits its turn under the rate limit and does not
// retry: the caller knows whether a second attempt is worth anything.
func (c *Client) ArtistAlbums(ctx context.Context, artistID string) ([]Album, error) {
	parsed, err := c.lookup(ctx, artistID, "album", "")
	if err != nil {
		return nil, err
	}
	out := make([]Album, 0, len(parsed.Results))
	for i := range parsed.Results {
		r := &parsed.Results[i]
		if r.WrapperType != "collection" || r.CollectionID == 0 {
			continue
		}
		date, err := time.Parse(time.RFC3339, r.ReleaseDate)
		if err != nil {
			continue
		}
		out = append(out, Album{
			CollectionID: r.CollectionID,
			ArtistID:     r.ArtistID,
			Title:        r.CollectionName,
			ArtistCredit: r.ArtistName,
			ReleaseDate:  date,
			URL:          cleanURL(r.ViewURL),
			ArtworkURL:   artwork(r.Artwork100, 1200),
			TrackCount:   r.TrackCount,
			Explicit:     r.Explicitness == "explicit",
			Genre:        r.Genre,
		})
	}
	return out, nil
}

// Song is one track. Only what the pre-release check needs (D20): a track
// released ahead of its album carries its own date, earlier than the album's.
type Song struct {
	TrackID      int64
	ArtistID     int64
	Title        string
	ArtistCredit string
	ReleaseDate  time.Time
	CollectionID int64
	AlbumTitle   string
	URL          string
	ArtworkURL   string
	Explicit     bool
	// DiscNumber and TrackNumber place it on its album; PreviewURL is Apple's
	// 30-second preview, an .m4a, empty when Apple has none.
	DiscNumber  int
	TrackNumber int
	PreviewURL  string
}

// ArtistSongs returns an artist's most recent tracks. The album lookup cannot
// answer "which tracks of a pre-order are already out": Apple lists a
// pre-order album with no tracks at all, but the artist's songs include them.
func (c *Client) ArtistSongs(ctx context.Context, artistID string) ([]Song, error) {
	return c.artistSongs(ctx, artistID, "")
}

// OriginalSongTitles returns the titles of the same tracks in the Japanese
// store, by track id. The US store translates or romanizes Japanese titles
// ("Patient A"); the Japanese one keeps the original (患者A), which is what
// MusicBrainz has (C63). Track ids are the same in every store.
func (c *Client) OriginalSongTitles(ctx context.Context, artistID string) (map[int64]string, error) {
	songs, err := c.artistSongs(ctx, artistID, "JP")
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(songs))
	for i := range songs {
		out[songs[i].TrackID] = songs[i].Title
	}
	return out, nil
}

func (c *Client) artistSongs(ctx context.Context, artistID, country string) ([]Song, error) {
	parsed, err := c.lookup(ctx, artistID, "song", country)
	if err != nil {
		return nil, err
	}
	out := make([]Song, 0, len(parsed.Results))
	for i := range parsed.Results {
		r := &parsed.Results[i]
		if r.WrapperType != "track" || r.TrackID == 0 {
			continue
		}
		date, err := time.Parse(time.RFC3339, r.ReleaseDate)
		if err != nil {
			continue
		}
		out = append(out, Song{
			TrackID:      r.TrackID,
			ArtistID:     r.ArtistID,
			Title:        r.TrackName,
			ArtistCredit: r.ArtistName,
			ReleaseDate:  date,
			CollectionID: r.CollectionID,
			AlbumTitle:   r.CollectionName,
			URL:          cleanURL(r.TrackViewURL),
			ArtworkURL:   artwork(r.Artwork100, 1200),
			Explicit:     r.TrackExplicitness == "explicit",
			DiscNumber:   r.DiscNumber,
			TrackNumber:  r.TrackNumber,
			PreviewURL:   r.PreviewURL,
		})
	}
	return out, nil
}

// lookup is one rate-limited request for an artist's catalog of one kind. An
// empty country is Apple's default, the US store.
func (c *Client) lookup(ctx context.Context, artistID, entity, country string) (*lookupResponse, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("itunes: wait for rate limit: %w", err)
	}

	q := url.Values{}
	q.Set("id", artistID)
	q.Set("entity", entity)
	q.Set("limit", strconv.Itoa(lookupLimit))
	q.Set("sort", "recent")
	if country != "" {
		q.Set("country", country)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/lookup?"+q.Encode(), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("itunes: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("itunes: request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden, http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: http %d", ErrThrottled, resp.StatusCode)
	default:
		return nil, fmt.Errorf("itunes: http %d", resp.StatusCode)
	}

	var parsed lookupResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("itunes: decode lookup: %w", err)
	}
	// A known artist comes back as a row of its own, even with no albums. Zero
	// rows means the id is dead, which must not read as "released nothing".
	if len(parsed.Results) == 0 {
		return nil, fmt.Errorf("itunes: no artist with id %s", artistID)
	}
	return &parsed, nil
}

// ArtistID takes the numeric id out of an Apple Music artist link, which comes
// as .../us/artist/271256, .../artist/drake/271256 or .../artist/id271256.
// Empty when there is none.
func ArtistID(link string) string {
	u, err := url.Parse(link)
	if err != nil || !strings.Contains(u.Path, "/artist/") {
		return ""
	}
	path := strings.TrimRight(u.Path, "/")
	id := strings.TrimPrefix(path[strings.LastIndex(path, "/")+1:], "id")
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return ""
	}
	return id
}

// cleanURL drops the affiliate tracking query (?uo=4) Apple appends.
func cleanURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	u.RawQuery = ""
	return u.String()
}

// artwork turns Apple's 100 px thumbnail address into one for size px. The
// size is the last path segment ("100x100bb.jpg"); any size Apple has, it
// serves. Empty when the address is not the shape that rewrite relies on.
func artwork(thumb string, size int) string {
	i := strings.LastIndex(thumb, "/")
	if i < 0 || !strings.HasPrefix(thumb, "https://") || !strings.HasPrefix(thumb[i+1:], "100x100") {
		return ""
	}
	return fmt.Sprintf("%s/%dx%dbb.jpg", thumb[:i], size, size)
}
