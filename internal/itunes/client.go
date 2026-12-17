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
	Title        string
	ArtistCredit string
	ReleaseDate  time.Time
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
		WrapperType    string `json:"wrapperType"`
		CollectionID   int64  `json:"collectionId"`
		CollectionName string `json:"collectionName"`
		ArtistName     string `json:"artistName"`
		ReleaseDate    string `json:"releaseDate"`
	} `json:"results"`
}

// ArtistAlbums returns what the US store lists for an artist, including records
// they only appear on. It waits its turn under the rate limit and does not
// retry: the caller knows whether a second attempt is worth anything.
func (c *Client) ArtistAlbums(ctx context.Context, artistID string) ([]Album, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("itunes: wait for rate limit: %w", err)
	}

	q := url.Values{}
	q.Set("id", artistID)
	q.Set("entity", "album")
	q.Set("limit", strconv.Itoa(lookupLimit))
	q.Set("sort", "recent")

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
			Title:        r.CollectionName,
			ArtistCredit: r.ArtistName,
			ReleaseDate:  date,
		})
	}
	return out, nil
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
