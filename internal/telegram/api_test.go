package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mymmrac/telego"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/metrics"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/musicbrainz"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/notify"
	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

// fakeAPI is a Bot API server that records which methods were called and
// answers each from a script, so the order of calls and the handling of real
// error bodies can be tested without Telegram.
type fakeAPI struct {
	mu      sync.Mutex
	methods []string
	// answers are used up one per call to that method; after them, success.
	answers map[string][]string
	// bodies are the raw requests, by method, for tests that look inside.
	bodies map[string][]string
}

func (f *fakeAPI) calls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.methods, " ")
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	method := path.Base(r.URL.Path)

	f.mu.Lock()
	f.methods = append(f.methods, method)
	if f.bodies == nil {
		f.bodies = map[string][]string{}
	}
	f.bodies[method] = append(f.bodies[method], string(raw))
	body := `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":1,"type":"private"}}}`
	if method == "answerCallbackQuery" {
		body = `{"ok":true,"result":true}`
	}
	if script := f.answers[method]; len(script) > 0 {
		body = script[0]
		f.answers[method] = script[1:]
	}
	f.mu.Unlock()

	_, _ = io.WriteString(w, body)
}

func apiClient(t *testing.T, f *fakeAPI) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	// The shape of a token, not a token: telego checks the format.
	api, err := telego.NewBot("123456789:"+strings.Repeat("a", 35),
		telego.WithDiscardLogger(), telego.WithAPIServer(srv.URL))
	if err != nil {
		t.Fatalf("new bot: %v", err)
	}
	return &Client{api: api, log: discardLogger(), metrics: metrics.Nop()}
}

func badRequest(description string) string {
	b, _ := json.Marshal(map[string]any{"ok": false, "error_code": 400, "description": "Bad Request: " + description})
	return string(b)
}

func sendCover(t *testing.T, f *fakeAPI) error {
	t.Helper()
	_, err := NewNotifier(apiClient(t, f)).Send(context.Background(),
		notify.Recipient{Address: "1"},
		notify.Release{ArtistName: "A", Title: "B", CoverURL: "https://example.com/x.jpg"})
	return err
}

// A release must not be lost over its picture, whatever Telegram calls the
// problem. An error missing from our list used to be retried with the same
// broken picture until the notification was given up on.
func TestAnyRejectedPhotoFallsBackToText(t *testing.T) {
	for _, desc := range []string{"PHOTO_INVALID_DIMENSIONS", "wrong file identifier/HTTP URL specified", "SOMETHING_NEW"} {
		f := &fakeAPI{answers: map[string][]string{"sendPhoto": {badRequest(desc)}}}
		if err := sendCover(t, f); err != nil {
			t.Errorf("%s: %v", desc, err)
		}
		if got := f.calls(); got != "sendPhoto sendMessage" {
			t.Errorf("%s: calls = %q, want the text after the photo", desc, got)
		}
	}
}

// A chat that is gone is not a picture problem: the outbox has to hear it.
func TestGoneChatIsNotRetriedAsText(t *testing.T) {
	f := &fakeAPI{answers: map[string][]string{"sendPhoto": {badRequest("chat not found")}}}
	if d, _ := notify.DispositionOf(sendCover(t, f)); d != notify.Permanent {
		t.Errorf("disposition = %v, want permanent", d)
	}
	if got := f.calls(); got != "sendPhoto" {
		t.Errorf("calls = %q, want only the photo", got)
	}
}

// The second try at a cover can be rate limited. Sending the text straight
// after would walk into the same limit and hide the retry_after.
func TestRateLimitOnTheSecondCoverTryIsReported(t *testing.T) {
	f := &fakeAPI{answers: map[string][]string{"sendPhoto": {
		badRequest("WEBPAGE_CURL_FAILED"),
		`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":7}}`,
	}}}
	if _, wait := notify.DispositionOf(sendCover(t, f)); wait != 7*time.Second {
		t.Errorf("retry after = %v, want 7s", wait)
	}
	if got := f.calls(); got != "sendPhoto sendPhoto" {
		t.Errorf("calls = %q, want no text", got)
	}
}

// A Bot API connection that goes quiet must not hold the update loop for good,
// and a long poll, which is quiet by design, must not be cut short.
func TestAPICallsAreBounded(t *testing.T) {
	c := newHTTPClient()
	if c.ReadTimeout <= pollTimeout || c.WriteTimeout <= 0 {
		t.Fatalf("read %v, write %v: want both set, and read longer than the %v long poll",
			c.ReadTimeout, c.WriteTimeout, pollTimeout)
	}
}

// --- update loop ------------------------------------------------------------

func cardBot(t *testing.T, f *fakeAPI, search ArtistSearcher, subs SubscriptionStore) *Bot {
	t.Helper()
	payload := mustPayload(t, []musicbrainz.Artist{{MBID: "m1", Name: "One"}, {MBID: "m2", Name: "Two"}})
	return NewBot(apiClient(t, f), nil, search, &cardCache{payload: payload}, subs, discardLogger())
}

// cardCache answers every lookup by hash with the same candidates.
type cardCache struct {
	SearchCache
	payload []byte
}

func (c *cardCache) GetByHash(context.Context, string) (storage.CachedSearch, bool, error) {
	return storage.CachedSearch{Query: "q", Payload: c.payload}, true, nil
}

type cardSubs struct{ SubscriptionStore }

func (cardSubs) IsSubscribed(context.Context, int64, string) (bool, error) { return false, nil }
func (cardSubs) Subscribe(context.Context, int64, storage.ArtistRef, string) (bool, error) {
	return true, nil
}
func (cardSubs) NeedsLinks(context.Context, string, int) (bool, error) { return true, nil }

func press(data string) telego.Update {
	return telego.Update{CallbackQuery: &telego.CallbackQuery{
		ID: "1", From: telego.User{ID: 1}, Data: data,
		Message: &telego.Message{MessageID: 5, Date: 1, Chat: telego.Chat{ID: 1, Type: "private"}},
	}}
}

// SPEC C8: the spinner goes first, then the work.
func TestNavigationAnswersBeforeRedrawing(t *testing.T) {
	f := &fakeAPI{}
	u := press(navData("h", 1))
	cardBot(t, f, nil, cardSubs{}).handle(context.Background(), &u)

	if got := f.calls(); got != "answerCallbackQuery editMessageText" {
		t.Fatalf("calls = %q, want the answer before the edit", got)
	}
}

// slowLinks hangs until its context ends, as a MusicBrainz outage does.
type slowLinks struct {
	ArtistSearcher
	started chan struct{}
}

func (s slowLinks) ArtistLinks(ctx context.Context, _ string) (musicbrainz.Links, error) {
	close(s.started)
	<-ctx.Done()
	return musicbrainz.Links{}, ctx.Err()
}

type catchUpFunc func() (int, error)

func (f catchUpFunc) CatchUp(context.Context, int64, string) (int, error) { return f() }

// One person's subscribe must not hold everybody else's buttons while somebody
// else's server is slow — and stopping must not wait for that server either.
func TestSlowLookupAfterSubscribeDoesNotHoldTheLoop(t *testing.T) {
	f := &fakeAPI{}
	slow := slowLinks{started: make(chan struct{})}
	b := cardBot(t, f, slow, cardSubs{})

	first, second := press(cbSubscribe+":h:0"), press(navData("h", 1))
	first.UpdateID, second.UpdateID = 1, 2
	p := newFakePoller(pollResponse{updates: []telego.Update{first, second}})
	stop := runPoll(t, b, p)

	p.waitCalls(t, 2) // the second getUpdates means both updates were handled
	select {
	case <-slow.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the link lookup never ran")
	}
	if got := strings.Count(f.calls(), "editMessageText"); got != 2 {
		t.Errorf("redrew %d cards while the lookup hung, want 2", got)
	}
	if err := stop(); err != nil {
		t.Fatalf("poll: %v", err)
	}
}

// Moving the catch-up off the loop must not lose it, with or without a worker.
func TestCatchUpRunsAfterSubscribe(t *testing.T) {
	ran := make(chan struct{}, 1)
	b := cardBot(t, &fakeAPI{}, failingLinks{}, cardSubs{}).
		WithCatchUp(catchUpFunc(func() (int, error) { ran <- struct{}{}; return 1, nil }))

	u := press(cbSubscribe + ":h:0")
	b.handle(context.Background(), &u) // no worker: in place
	if len(ran) != 1 {
		t.Fatal("no catch-up without a worker")
	}
	<-ran

	stop := b.startFollowUps(context.Background())
	defer stop()
	b.handle(context.Background(), &u)
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("no catch-up with a worker")
	}
}

type failingLinks struct{ ArtistSearcher }

func (failingLinks) ArtistLinks(context.Context, string) (musicbrainz.Links, error) {
	return musicbrainz.Links{}, errors.New("503")
}
