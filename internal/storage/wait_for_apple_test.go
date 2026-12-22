package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

// appleIsRead makes the followed artist one Apple is asked about, with the last
// complete Apple pass age ago.
func appleIsRead(ctx context.Context, t *testing.T, age time.Duration) {
	t.Helper()
	if _, err := testDBPool.Exec(ctx, `
		UPDATE artists SET links = '{"apple_music": "https://music.apple.com/us/artist/1"}'
		WHERE mbid = $1`, relArtist); err != nil {
		t.Fatal(err)
	}
	if _, err := testDBPool.Exec(ctx, `
		INSERT INTO poll_state (source, last_ok_at) VALUES ('apple', now() - make_interval(secs => $1))
		ON CONFLICT (source) DO UPDATE SET last_ok_at = EXCLUDED.last_ok_at`, age.Seconds()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = testDBPool.Exec(context.Background(), `DELETE FROM poll_state WHERE source = 'apple'`)
	})
}

func claimOne(ctx context.Context, t *testing.T, outbox *storage.Notifications) storage.Pending {
	t.Helper()
	got, err := outbox.Claim(ctx, 50)
	if err != nil || len(got) != 1 {
		t.Fatalf("claimed %d, err %v — want 1", len(got), err)
	}
	return got[0]
}

func claimNone(ctx context.Context, t *testing.T, outbox *storage.Notifications, when string) {
	t.Helper()
	if got, err := outbox.Claim(ctx, 50); err != nil || len(got) != 0 {
		t.Fatalf("claimed %d %s, err %v — want none", len(got), when, err)
	}
}

// D22: a release only ListenBrainz has is held, does not look like a stuck
// queue, and goes out whole, once, when Apple gets it.
func TestAReleaseWaitsForApple(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	appleIsRead(ctx, t, time.Minute)
	outbox := storage.NewNotifications(testDBPool, 5*time.Minute, 5)

	if out, err := releases.Record(ctx, fromListenBrainz, true); err != nil || out.Notified != 1 {
		t.Fatalf("Record: %+v, %v", out, err)
	}
	claimNone(ctx, t, outbox, "while waiting for Apple")
	if depth, oldest, err := outbox.QueueDepth(ctx); err != nil || depth != 0 || oldest != 0 {
		t.Fatalf("queue depth %d, oldest %v, err %v — a held row is not a backlog", depth, oldest, err)
	}
	// Seen again by ListenBrainz: still waiting.
	if _, err := releases.Record(ctx, fromListenBrainz, true); err != nil {
		t.Fatal(err)
	}
	claimNone(ctx, t, outbox, "after ListenBrainz repeated itself")

	// Ten hours on, Apple gets it.
	if _, err := testDBPool.Exec(ctx, `
		UPDATE notifications SET created_at = created_at - interval '10 hours'
		WHERE state = 'pending'`); err != nil {
		t.Fatal(err)
	}
	if out, err := releases.Record(ctx, fromApple, true); err != nil || out.Created {
		t.Fatalf("Apple: %+v, %v", out, err)
	}
	if depth, oldest, err := outbox.QueueDepth(ctx); err != nil || depth != 1 || oldest > time.Minute {
		t.Fatalf("queue depth %d, oldest %v, err %v — want one row, counted from its release", depth, oldest, err)
	}
	p := claimOne(ctx, t, outbox)
	if p.AppleMusicURL != fromApple.AppleURL || p.NotOnApple {
		t.Fatalf("claimed %+v, want Apple's link and no note", p)
	}
	if err := outbox.MarkSent(ctx, p.ID, "photo:1", false); err != nil {
		t.Fatal(err)
	}
	if due, err := outbox.ClaimRefresh(ctx, 50); err != nil || len(due) != 0 {
		t.Fatalf("%d updates due, err %v — the message was sent whole", len(due), err)
	}
}

// What Apple never gets goes out after a day and says so; if Apple gets it
// later still, the message is updated and the note goes.
func TestTheWaitForAppleEnds(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	appleIsRead(ctx, t, time.Minute)
	outbox := storage.NewNotifications(testDBPool, 5*time.Minute, 5)
	if _, err := releases.Record(ctx, fromListenBrainz, true); err != nil {
		t.Fatal(err)
	}
	var hold time.Duration
	if err := testDBPool.QueryRow(ctx, `
		SELECT held_until - created_at FROM notifications WHERE state = 'pending'`).Scan(&hold); err != nil {
		t.Fatal(err)
	}
	if hold < 23*time.Hour || hold > 25*time.Hour {
		t.Fatalf("held for %v, want about a day", hold)
	}
	if _, err := testDBPool.Exec(ctx, `
		UPDATE notifications SET held_until = now() - interval '1 second' WHERE state = 'pending'`); err != nil {
		t.Fatal(err)
	}
	p := claimOne(ctx, t, outbox)
	if !p.NotOnApple {
		t.Fatal("the message should say Apple Music has not got it")
	}
	if err := outbox.MarkSent(ctx, p.ID, "photo:1", false); err != nil {
		t.Fatal(err)
	}
	if _, err := releases.Record(ctx, fromApple, true); err != nil {
		t.Fatal(err)
	}
	due, err := outbox.ClaimRefresh(ctx, 50)
	if err != nil || len(due) != 1 || due[0].NotOnApple || due[0].AppleMusicURL == "" {
		t.Fatalf("updates %+v, err %v", due, err)
	}
}

// Holding is only for what waiting can help.
func TestNoWaitWhenItCannotHelp(t *testing.T) {
	outbox := storage.NewNotifications(testDBPool, 5*time.Minute, 5)
	t.Run("Apple saw it first", func(t *testing.T) {
		ctx, releases := subscribedReleases(t)
		appleIsRead(ctx, t, time.Minute)
		if _, err := releases.Record(ctx, fromApple, true); err != nil {
			t.Fatal(err)
		}
		claimOne(ctx, t, outbox)
	})
	t.Run("Apple is not answering", func(t *testing.T) {
		ctx, releases := subscribedReleases(t)
		appleIsRead(ctx, t, 5*time.Hour)
		if _, err := releases.Record(ctx, fromListenBrainz, true); err != nil {
			t.Fatal(err)
		}
		if p := claimOne(ctx, t, outbox); p.NotOnApple {
			t.Fatal("nobody looked in Apple, so the message must not say it is not there")
		}
	})
	t.Run("artist without an Apple page", func(t *testing.T) {
		ctx, releases := subscribedReleases(t)
		appleIsRead(ctx, t, time.Minute)
		if _, err := testDBPool.Exec(ctx, `UPDATE artists SET links = '{}' WHERE mbid = $1`, relArtist); err != nil {
			t.Fatal(err)
		}
		if _, err := releases.Record(ctx, fromListenBrainz, true); err != nil {
			t.Fatal(err)
		}
		claimOne(ctx, t, outbox)
	})
}

// A guest appearance: Apple does not announce it, but its arrival there still
// ends the wait. With nothing recorded, Enrich records nothing.
func TestEnrichEndsTheWaitAndCreatesNothing(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	appleIsRead(ctx, t, time.Minute)
	outbox := storage.NewNotifications(testDBPool, 5*time.Minute, 5)
	if err := releases.Enrich(ctx, fromApple); err != nil {
		t.Fatal(err)
	}
	if out, err := releases.Record(ctx, fromListenBrainz, true); err != nil || !out.Created {
		t.Fatalf("Record after Enrich: %+v, %v — Enrich must not create", out, err)
	}
	claimNone(ctx, t, outbox, "before Apple")
	if err := releases.Enrich(ctx, fromApple); err != nil {
		t.Fatal(err)
	}
	claimOne(ctx, t, outbox)
}

// C63: 患者A in MusicBrainz is "Patient A" in Apple's US store. One release,
// whichever source comes first.
func TestATranslatedTitleIsTheSameRelease(t *testing.T) {
	original, translated := fromListenBrainz, fromApple
	original.Title = "患者A"
	translated.Title, translated.AltTitle = "Patient A", "患者A"
	romanized := original
	romanized.ReleaseGroupMBID, romanized.Title = relGroup2, "Patient A"

	for name, order := range map[string][]storage.NewRelease{
		"ListenBrainz first": {original, translated, romanized},
		"Apple first":        {translated, original, romanized},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, releases := subscribedReleases(t)
			for i, rel := range order {
				if out, err := releases.Record(ctx, rel, true); err != nil || out.Created != (i == 0) {
					t.Fatalf("sighting %d: %+v, %v", i, out, err)
				}
			}
			onlyRelease(ctx, t)
			if n := countNotifications(ctx, t, relChatA); n != 1 {
				t.Fatalf("%d notifications, want 1", n)
			}
		})
	}
}
