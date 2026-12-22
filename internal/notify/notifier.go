// Package notify is the boundary between the domain and any delivery channel.
//
// This package exists from the first commit on purpose (SPEC.md D13). Nothing
// here may mention Telegram, chat ids, parse modes, or retry_after: the domain
// says "deliver this release to this recipient" and knows nothing else. When a
// second channel arrives, it implements Notifier and no domain code changes.
//
// The rule to hold: if you find yourself importing a Telegram type into a
// caller of this package, the abstraction has already leaked.
package notify

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Release is the domain's view of something worth telling someone about.
type Release struct {
	ID          int64
	ArtistName  string
	Title       string
	PrimaryType string // Album | Single | EP
	ReleaseDate time.Time
	// CoverURL is empty for roughly a quarter of releases (SPEC C27b), so every
	// channel needs a no-image path. Not a rare edge case.
	CoverURL string
	InfoURL  string
	// AppleMusicURL is the release's own page in Apple Music (D19). Empty when
	// Apple does not know the release; a channel then falls back to a search.
	AppleMusicURL string
	// Explicit is only ever true when Apple says so. False means "clean or
	// unknown": MusicBrainz has no such flag.
	Explicit bool
	// TrackCount is 0 when unknown.
	TrackCount int
	// FromAlbum is set for a track released ahead of its album (D20), with
	// the date that album is due. Empty for everything else.
	FromAlbum     string
	FromAlbumDate time.Time
	// PreviewURL is Apple's 30-second clip of PreviewTitle, a track on the
	// release (D21). Empty when Apple has none; a channel that cannot play
	// audio ignores it.
	PreviewURL   string
	PreviewTitle string
	// NotOnAppleMusic is set when the release was looked for in Apple Music
	// for a day and is not there (D22). False also when nobody looked.
	NotOnAppleMusic bool

	// Links are the artist's own destinations. Empty is normal: they are
	// looked up once per artist, and an artist subscribed to before that
	// lookup existed has none. A channel must render fine without them.
	Links ArtistLinks
}

// ArtistLinks are an artist's external destinations.
//
// They live on the domain release rather than being resolved by a channel, for
// the same reason CoverURL does (D14): resolving at send time would mean one
// lookup per subscriber instead of one per artist, ever.
type ArtistLinks struct {
	Spotify    string
	YouTube    string
	AppleMusic string
	// Instagram is the profile URL. Not a place to listen, which is why this
	// type is not called ListenLinks — it was, briefly, and the name became a
	// lie the moment a social account joined it.
	Instagram string
}

// Listenable reports whether there is anywhere to go and play the thing.
func (l ArtistLinks) Listenable() bool {
	return l.Spotify != "" || l.YouTube != "" || l.AppleMusic != ""
}

// Recipient says where to deliver without saying how. Address is opaque to the
// domain: a chat id for Telegram, a mailbox for email.
type Recipient struct {
	UserID  int64
	Kind    string
	Address string
}

// Delivered is what a channel reports about a message it delivered.
type Delivered struct {
	// Ref is the channel's handle on the message, for Update. Opaque to the
	// domain, like Recipient.Address; empty when the channel keeps none.
	Ref string
	// Preview reports that the release's preview went out with it.
	Preview bool
}

// Notifier delivers one release to one recipient.
type Notifier interface {
	// Kind matches channels.kind in the database.
	Kind() string
	// Send returns what was delivered. On failure it should return a
	// *DeliveryError so the outbox can decide retry-vs-drop without inspecting
	// channel errors.
	Send(ctx context.Context, to Recipient, rel Release) (Delivered, error)
}

// Updater is a channel that can rewrite a message it delivered (D21): the
// first source to see a release is usually not the one with its cover, link
// and preview, and a second message for the same release would be noise.
type Updater interface {
	// Update makes the message was refers to show rel, and sends the preview
	// if it did not go out before. Errors are *DeliveryError, as for Send.
	Update(ctx context.Context, to Recipient, was Delivered, rel Release) (Delivered, error)
}

// Disposition tells the outbox what to do about a failure. This is the entire
// vocabulary the notifier worker needs; the mapping from a channel's own error
// codes lives inside that channel's package (for Telegram, see SPEC.md §10).
type Disposition int

const (
	// Transient — try again later. Network blips, 5xx, rate limits.
	Transient Disposition = iota
	// Permanent — this recipient can never be reached again: blocked the bot,
	// deleted their account, unknown chat. Drop the subscription.
	Permanent
	// BadMessage — our bug, not their fault. Mark this one message failed and
	// leave the subscription alone. A malformed caption must not cost a user
	// their subscriptions.
	BadMessage
)

func (d Disposition) String() string {
	switch d {
	case Transient:
		return "transient"
	case Permanent:
		return "permanent"
	case BadMessage:
		return "bad_message"
	default:
		return fmt.Sprintf("disposition(%d)", int(d))
	}
}

// DeliveryError wraps a channel failure with the only two things the outbox
// cares about: what to do, and how long to wait.
type DeliveryError struct {
	Disposition Disposition
	// RetryAfter is honored verbatim when the channel supplies one. Telegram
	// does, in seconds, and ignoring it escalates to longer lockouts.
	RetryAfter time.Duration
	Err        error
}

func (e *DeliveryError) Error() string {
	if e.Err == nil {
		return "delivery failed: " + e.Disposition.String()
	}
	return fmt.Sprintf("delivery failed (%s): %v", e.Disposition, e.Err)
}

func (e *DeliveryError) Unwrap() error { return e.Err }

// DispositionOf reports how the outbox should treat err. Anything that is not a
// *DeliveryError is treated as Transient: an unrecognized failure must never
// silently delete someone's subscriptions.
func DispositionOf(err error) (Disposition, time.Duration) {
	var de *DeliveryError
	if errors.As(err, &de) {
		return de.Disposition, de.RetryAfter
	}
	return Transient, 0
}

// Registry resolves a channel kind to its implementation.
type Registry struct {
	byKind map[string]Notifier
}

func NewRegistry(notifiers ...Notifier) *Registry {
	r := &Registry{byKind: make(map[string]Notifier, len(notifiers))}
	for _, n := range notifiers {
		r.byKind[n.Kind()] = n
	}
	return r
}

// ErrNoNotifier means the database holds a channel kind this build cannot
// deliver to — e.g. an 'email' row while only Telegram is compiled in.
var ErrNoNotifier = errors.New("no notifier registered for channel kind")

func (r *Registry) For(kind string) (Notifier, error) {
	n, ok := r.byKind[kind]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNoNotifier, kind)
	}
	return n, nil
}

func (r *Registry) Kinds() []string {
	out := make([]string, 0, len(r.byKind))
	for k := range r.byKind {
		out = append(out, k)
	}
	return out
}
