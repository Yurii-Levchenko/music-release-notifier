package storage_test

import (
	"testing"
	"time"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

func TestSightingsKeepTheFirstTimeAndQueueNothing(t *testing.T) {
	ctx, tx := testTx(t)
	s := storage.NewSightings(tx)

	const artist = "dddddddd-0000-4000-8000-0000000000a1"
	if _, err := tx.Exec(ctx, `
		INSERT INTO artists (mbid, name, links)
		VALUES ($1, 'Shadow', '{"apple_music":"https://music.apple.com/us/artist/5"}')`, artist); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		WITH u AS (INSERT INTO users (telegram_chat_id) VALUES (-999000990) RETURNING id)
		INSERT INTO subscriptions (user_id, artist_mbid, source) SELECT id, $1, 'bot' FROM u`, artist); err != nil {
		t.Fatal(err)
	}

	count := func(table string) (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	releases, notifications := count("releases"), count("notifications")

	followed, err := s.FollowedArtists(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var link string
	for _, a := range followed {
		if a.MBID == artist {
			link = a.AppleMusic
		}
	}
	if link != "https://music.apple.com/us/artist/5" {
		t.Errorf("followed artist came back with link %q", link)
	}

	g := storage.Sighting{
		Source: "apple", ExternalID: "42", ArtistMBID: artist, Title: "T", ArtistCredit: "Shadow",
		ReleaseDate: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC),
	}
	if err := s.RecordSighting(ctx, g); err != nil {
		t.Fatal(err)
	}
	// Age the row, so that a second sighting has something to preserve.
	if _, err := tx.Exec(ctx, `
		UPDATE source_sightings SET first_seen_at = now() - interval '1 day', last_seen_at = now() - interval '1 day'
		WHERE external_id = '42'`); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordSighting(ctx, g); err != nil {
		t.Fatal(err)
	}

	var rows int
	var keptFirst, movedLast bool
	if err := tx.QueryRow(ctx, `
		SELECT count(*), bool_and(first_seen_at < now()), bool_and(last_seen_at = now())
		FROM source_sightings WHERE external_id = '42'`).Scan(&rows, &keptFirst, &movedLast); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || !keptFirst || !movedLast {
		t.Errorf("rows %d, kept first %v, moved last %v", rows, keptFirst, movedLast)
	}

	if err := s.RecordRun(ctx, storage.SourceRun{Source: "apple", StartedAt: time.Now(), Requests: 1}); err != nil {
		t.Fatal(err)
	}
	if count("releases") != releases || count("notifications") != notifications {
		t.Error("recording a sighting touched releases or notifications")
	}
}
