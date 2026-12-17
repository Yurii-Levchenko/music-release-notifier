package storage

import (
	"context"
	"fmt"
	"time"
)

// Sightings records what each release source showed, for comparing them. It
// never touches releases or notifications (SPEC.md D17).
type Sightings struct {
	db DB
}

func NewSightings(db DB) *Sightings { return &Sightings{db: db} }

// Sighting is one release as one source showed it.
type Sighting struct {
	Source       string
	ExternalID   string
	ArtistMBID   string
	Title        string
	ArtistCredit string
	ReleaseType  string
	ReleaseDate  time.Time
}

// SourceRun is how one pass over one source went.
type SourceRun struct {
	Source    string
	StartedAt time.Time
	Requests  int
	Failed    int
	Throttled int
	Sighted   int
	LastError string
}

// FollowedArtist is an artist somebody is subscribed to. AppleMusic is empty
// when MusicBrainz has no link for them.
type FollowedArtist struct {
	MBID       string
	AppleMusic string
}

func (s *Sightings) FollowedArtists(ctx context.Context) ([]FollowedArtist, error) {
	rows, err := s.db.Query(ctx, `
		SELECT a.mbid, coalesce(a.links->>'apple_music', '')
		FROM artists a
		WHERE EXISTS (SELECT 1 FROM subscriptions s WHERE s.artist_mbid = a.mbid)
		ORDER BY a.mbid`)
	if err != nil {
		return nil, fmt.Errorf("read followed artists: %w", err)
	}
	defer rows.Close()

	var out []FollowedArtist
	for rows.Next() {
		var a FollowedArtist
		if err := rows.Scan(&a.MBID, &a.AppleMusic); err != nil {
			return nil, fmt.Errorf("scan followed artist: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate followed artists: %w", err)
	}
	return out, nil
}

// RecordSighting keeps the first time a release was seen and moves the last.
func (s *Sightings) RecordSighting(ctx context.Context, g Sighting) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO source_sightings
			(source, external_id, artist_mbid, title, artist_credit, release_type, release_date)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (source, external_id, artist_mbid) DO UPDATE
			SET last_seen_at = now(),
			    release_date = EXCLUDED.release_date`,
		g.Source, g.ExternalID, g.ArtistMBID, g.Title, g.ArtistCredit, g.ReleaseType, g.ReleaseDate)
	if err != nil {
		return fmt.Errorf("record %s sighting %s: %w", g.Source, g.ExternalID, err)
	}
	return nil
}

func (s *Sightings) RecordRun(ctx context.Context, r SourceRun) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO source_runs
			(source, started_at, requests, failed, throttled, sighted, last_error)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''))`,
		r.Source, r.StartedAt, r.Requests, r.Failed, r.Throttled, r.Sighted, r.LastError)
	if err != nil {
		return fmt.Errorf("record %s run: %w", r.Source, err)
	}
	return nil
}
