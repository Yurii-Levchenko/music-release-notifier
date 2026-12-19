package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/notify"
)

// previewServer serves a stand-in for Apple's 30-second preview.
func previewServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/x-m4p")
		_, _ = w.Write([]byte("m4a bytes"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func notifierWithPreviews(t *testing.T, f *fakeAPI) (*Notifier, string) {
	t.Helper()
	srv := previewServer(t)
	c := apiClient(t, f)
	c.http = srv.Client()
	return NewNotifier(c), srv.URL + "/preview.m4a"
}

var appleRelease = notify.Release{
	ArtistName: "Snoop Dogg", Title: "Oh Christmas Trees", PrimaryType: "EP",
	CoverURL:      "https://is1-ssl.mzstatic.com/image/thumb/a/1200x1200bb.jpg",
	AppleMusicURL: "https://music.apple.com/us/album/x/1",
	PreviewTitle:  "Christmas Trees",
}

// The preview follows the release as a reply that does not ring, and the
// handle on the release message is kept for later updates.
func TestSendRepliesWithAQuietPreview(t *testing.T) {
	f := &fakeAPI{}
	n, previewURL := notifierWithPreviews(t, f)
	rel := appleRelease
	rel.PreviewURL = previewURL

	got, err := n.Send(context.Background(), notify.Recipient{Address: "1"}, rel)
	if err != nil {
		t.Fatal(err)
	}
	if got != (notify.Delivered{Ref: "photo:1", Preview: true}) {
		t.Fatalf("delivered %+v", got)
	}
	if calls := f.calls(); calls != "sendPhoto sendAudio" {
		t.Fatalf("calls %q", calls)
	}
	body := f.bodies["sendAudio"][0]
	for _, want := range []string{"disable_notification", "reply_parameters", "Christmas Trees", "m4a bytes"} {
		if !strings.Contains(body, want) {
			t.Errorf("sendAudio body lacks %q", want)
		}
	}
	if strings.Contains(body, `name="caption"`) {
		t.Error("the preview carries a caption; the player says it all")
	}
}

// A preview that cannot be had costs nothing but the preview.
func TestAMissingPreviewStillDelivers(t *testing.T) {
	f := &fakeAPI{answers: map[string][]string{"sendAudio": {badRequest("AUDIO_INVALID")}}}
	n, previewURL := notifierWithPreviews(t, f)
	rel := appleRelease
	rel.PreviewURL = previewURL
	got, err := n.Send(context.Background(), notify.Recipient{Address: "1"}, rel)
	if err != nil || got != (notify.Delivered{Ref: "photo:1"}) {
		t.Fatalf("delivered %+v, err %v", got, err)
	}
}

func TestUpdateReplacesThePhotoAndSendsThePreviewOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		was   notify.Delivered
		calls string
	}{
		"no preview yet":  {notify.Delivered{Ref: "photo:5"}, "editMessageMedia sendAudio"},
		"preview already": {notify.Delivered{Ref: "photo:5", Preview: true}, "editMessageMedia"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeAPI{}
			n, previewURL := notifierWithPreviews(t, f)
			rel := appleRelease
			rel.PreviewURL = previewURL
			got, err := n.Update(context.Background(), notify.Recipient{Address: "1"}, tc.was, rel)
			if err != nil || !got.Preview || got.Ref != "photo:5" {
				t.Fatalf("delivered %+v, err %v", got, err)
			}
			if calls := f.calls(); calls != tc.calls {
				t.Fatalf("calls %q, want %q", calls, tc.calls)
			}
			if body := f.bodies["editMessageMedia"][0]; !strings.Contains(body, "1200x1200bb.jpg") || !strings.Contains(body, `"message_id":5`) {
				t.Errorf("editMessageMedia body %s", body)
			}
		})
	}
}

// A text message cannot become a photo: it gets the cover as a large preview
// above its new text.
func TestUpdateOfATextMessageShowsTheCoverAsAPreview(t *testing.T) {
	f := &fakeAPI{}
	n := NewNotifier(apiClient(t, f))
	if _, err := n.Update(context.Background(), notify.Recipient{Address: "1"},
		notify.Delivered{Ref: "text:5", Preview: true}, appleRelease); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); calls != "editMessageText" {
		t.Fatalf("calls %q", calls)
	}
	body := f.bodies["editMessageText"][0]
	for _, want := range []string{`"prefer_large_media":true`, `"show_above_text":true`, "1200x1200bb.jpg", "Apple Music"} {
		if !strings.Contains(body, want) {
			t.Errorf("editMessageText body lacks %s: %s", want, body)
		}
	}
}

// A picture Telegram cannot fetch keeps the old one; the words still update.
// An edit that changes nothing is what was wanted.
func TestUpdateFallsBackToTheCaptionAndToleratesNoChange(t *testing.T) {
	f := &fakeAPI{answers: map[string][]string{
		"editMessageMedia":   {badRequest("failed to get HTTP URL content")},
		"editMessageCaption": {badRequest("message is not modified: specified new message content and reply markup are exactly the same")},
	}}
	n := NewNotifier(apiClient(t, f))
	if _, err := n.Update(context.Background(), notify.Recipient{Address: "1"},
		notify.Delivered{Ref: "photo:5", Preview: true}, appleRelease); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); calls != "editMessageMedia editMessageCaption" {
		t.Fatalf("calls %q", calls)
	}
}

func TestMessageRefs(t *testing.T) {
	for _, m := range []sent{{id: 5, photo: true}, {id: 6}} {
		back, err := parseRef(m.ref())
		if err != nil || back != m {
			t.Errorf("%+v → %q → %+v, %v", m, m.ref(), back, err)
		}
	}
	for _, bad := range []string{"", "photo", "photo:x", "video:5", "text:0"} {
		if _, err := parseRef(bad); err == nil {
			t.Errorf("parseRef(%q) accepted", bad)
		}
	}
	if (sent{}).ref() != "" {
		t.Error("a message with no id has a ref")
	}
}
