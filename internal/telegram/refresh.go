package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mymmrac/telego"
	tu "github.com/mymmrac/telego/telegoutil"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/notify"
)

// sent is a delivered release message: its id, and whether it is a photo. A
// photo's caption and picture can be replaced; a text message can only be
// rewritten, and its picture is a link preview.
type sent struct {
	id    int
	photo bool
}

// ref is the handle kept in the database: "photo:123" or "text:123".
func (m sent) ref() string {
	if m.id == 0 {
		return ""
	}
	kind := "text"
	if m.photo {
		kind = "photo"
	}
	return kind + ":" + strconv.Itoa(m.id)
}

func parseRef(ref string) (sent, error) {
	kind, id, ok := strings.Cut(ref, ":")
	n, err := strconv.Atoi(id)
	if !ok || err != nil || n <= 0 || (kind != "photo" && kind != "text") {
		return sent{}, fmt.Errorf("malformed message ref %q", ref)
	}
	return sent{id: n, photo: kind == "photo"}, nil
}

// Update rewrites a delivered release message with what the release says now
// (D21), and sends the preview if it has not gone out yet.
//
// A photo gets the new picture and caption. A text message cannot become a
// photo, so it gets the new text with the cover as a large link preview above
// it: the picture shows, and the message stays where it was in the chat, with
// no second notification for the same release.
func (n *Notifier) Update(ctx context.Context, to notify.Recipient, was notify.Delivered, rel notify.Release) (notify.Delivered, error) {
	chatID, err := parseChatID(to.Address)
	if err != nil {
		return was, &notify.DeliveryError{Disposition: notify.BadMessage, Err: err}
	}
	m, err := parseRef(was.Ref)
	if err != nil {
		return was, &notify.DeliveryError{Disposition: notify.BadMessage, Err: err}
	}

	body := formatRelease(rel, n.now())
	if m.photo {
		err = n.client.editPhoto(ctx, chatID, m.id, rel.CoverURL, body)
	} else {
		err = n.client.editText(ctx, chatID, m.id, body, rel.CoverURL)
	}
	if err != nil && !isNotModified(err) {
		return was, err
	}

	out := was
	if !was.Preview {
		out.Preview = n.sendPreview(ctx, chatID, m.id, rel)
	}
	return out, nil
}

// editPhoto replaces a photo message's picture and caption, or only the
// caption when there is no picture to give it or Telegram cannot fetch it.
func (c *Client) editPhoto(ctx context.Context, chatID int64, id int, coverURL, caption string) error {
	if coverURL != "" {
		_, err := c.api.EditMessageMedia(ctx, &telego.EditMessageMediaParams{
			ChatID:    telego.ChatID{ID: chatID},
			MessageID: id,
			Media: &telego.InputMediaPhoto{
				Type:      telego.MediaTypePhoto,
				Media:     telego.InputFile{URL: coverURL},
				Caption:   caption,
				ParseMode: telego.ModeHTML,
			},
		})
		err = c.observe(err)
		if err == nil || isNotModified(err) || !isRejected(err) {
			return err
		}
		// The picture could not be fetched: keep the old one, update the
		// words.
		c.log.Warn("telegram could not fetch the new cover, updating the caption only",
			"message_id", id, "err", err)
	}
	_, err := c.api.EditMessageCaption(ctx, &telego.EditMessageCaptionParams{
		ChatID:    telego.ChatID{ID: chatID},
		MessageID: id,
		Caption:   caption,
		ParseMode: telego.ModeHTML,
	})
	return c.observe(err)
}

// editText rewrites a text message, showing the cover as a large preview
// above the text when there is one.
func (c *Client) editText(ctx context.Context, chatID int64, id int, text, coverURL string) error {
	preview := &telego.LinkPreviewOptions{IsDisabled: true}
	if coverURL != "" {
		preview = &telego.LinkPreviewOptions{URL: coverURL, PreferLargeMedia: true, ShowAboveText: true}
	}
	_, err := c.api.EditMessageText(ctx, &telego.EditMessageTextParams{
		ChatID:             telego.ChatID{ID: chatID},
		MessageID:          id,
		Text:               text,
		ParseMode:          telego.ModeHTML,
		LinkPreviewOptions: preview,
	})
	return c.observe(err)
}

// maxPreviewBytes bounds a downloaded preview. Apple's are about 1 MB.
const maxPreviewBytes = 10 << 20

// previewTimeout bounds downloading one preview.
const previewTimeout = 15 * time.Second

// sendPreview sends Apple's 30-second clip as a silent reply to the release
// message (D21), and reports whether it went out. Best effort: the
// notification is already delivered, so a failure is logged and nothing more.
//
// Downloaded and uploaded rather than passed as a URL: Apple serves previews
// as audio/x-m4p, a type Telegram does not take from a URL as audio.
func (n *Notifier) sendPreview(ctx context.Context, chatID int64, replyTo int, rel notify.Release) bool {
	if rel.PreviewURL == "" || replyTo == 0 {
		return false
	}
	audio, err := download(ctx, n.client.http, rel.PreviewURL)
	if err != nil {
		n.client.log.Warn("could not download the preview", "release_id", rel.ID, "err", err)
		n.client.metrics.PreviewSends.WithLabelValues("download_failed").Inc()
		return false
	}
	title := rel.PreviewTitle
	if title == "" {
		title = rel.Title
	}
	caption := "🎧 30 секунд"
	if rel.AppleMusicURL != "" {
		// Apple's terms tie a preview to a link back to the release.
		caption += " · " + link(rel.AppleMusicURL, "Apple Music")
	}
	_, err = n.client.api.SendAudio(ctx, &telego.SendAudioParams{
		ChatID:              telego.ChatID{ID: chatID},
		Audio:               telego.InputFile{File: tu.NameReader(bytes.NewReader(audio), "preview.m4a")},
		Caption:             caption,
		ParseMode:           telego.ModeHTML,
		Performer:           rel.ArtistName,
		Title:               title,
		DisableNotification: true,
		ReplyParameters:     &telego.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true},
	})
	if err = n.client.observe(err); err != nil {
		n.client.log.Warn("could not send the preview", "release_id", rel.ID, "err", err)
		n.client.metrics.PreviewSends.WithLabelValues("send_failed").Inc()
		return false
	}
	n.client.metrics.PreviewSends.WithLabelValues("ok").Inc()
	return true
}

func download(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, previewTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPreviewBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if len(body) == 0 || len(body) > maxPreviewBytes {
		return nil, errors.New("empty or oversized preview")
	}
	return body, nil
}
