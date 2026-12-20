package storage_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Yurii-Levchenko/music-release-notifier/internal/storage"
)

func subscribedReleases(t *testing.T) (context.Context, *storage.Releases) {
	t.Helper()
	ctx, releases, subs := testReleases(t)
	if _, err := subs.Subscribe(ctx, relChatA,
		storage.ArtistRef{MBID: relArtist, Name: "JAY-Z"}, "bot"); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	return ctx, releases
}

var (
	day18 = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

	fromListenBrainz = storage.NewRelease{
		ReleaseGroupMBID: relGroup, ArtistMBID: relArtist,
		Title: "Money, Cash, Hoes", PrimaryType: "Single", ReleaseDate: day18,
		CoverURL: "https://coverartarchive.org/release/x/front-1200",
	}
	fromApple = storage.NewRelease{
		AppleCollectionID: 6842484592, AppleURL: "https://music.apple.com/us/album/x/6842484592",
		ArtistMBID: relArtist,
		Title:      "Money, Cash, Hoes (feat. DMX)", PrimaryType: "Single", ReleaseDate: day18,
		CoverURL: "https://is1-ssl.mzstatic.com/image/thumb/a/1200x1200bb.jpg",
	}
)

type releaseRow struct {
	group, cover, appleURL string
	apple                  int64
}

func onlyRelease(ctx context.Context, t *testing.T) releaseRow {
	t.Helper()
	var r releaseRow
	var n int
	if err := testDBPool.QueryRow(ctx, `
		SELECT count(*) OVER (), coalesce(release_group_mbid::text, ''), coalesce(apple_collection_id, 0),
		       coalesce(apple_url, ''), coalesce(cover_url, '')
		FROM releases WHERE artist_mbid = $1`, relArtist).
		Scan(&n, &r.group, &r.apple, &r.appleURL, &r.cover); err != nil {
		t.Fatalf("read release: %v", err)
	}
	if n != 1 {
		t.Fatalf("%d releases recorded, want exactly 1", n)
	}
	return r
}

// The point of D18: whichever source sees a release first, the person hears
// about it once, and the row ends up carrying both identities.
func TestTwoSourcesAnnounceARelease_Once(t *testing.T) {
	for name, order := range map[string][]storage.NewRelease{
		"listenbrainz first": {fromListenBrainz, fromApple},
		"apple first":        {fromApple, fromListenBrainz},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, releases := subscribedReleases(t)

			first, err := releases.Record(ctx, order[0], true)
			if err != nil || !first.Created || first.Notified != 1 {
				t.Fatalf("first sighting: %+v, %v — want created and announced", first, err)
			}
			second, err := releases.Record(ctx, order[1], true)
			if err != nil || second.Created || second.Notified != 0 {
				t.Fatalf("second sighting: %+v, %v — want recognized as the same release", second, err)
			}
			if n := countNotifications(ctx, t, relChatA); n != 1 {
				t.Fatalf("%d notifications, want 1", n)
			}

			row := onlyRelease(ctx, t)
			if row.group != relGroup || row.apple != fromApple.AppleCollectionID || row.appleURL == "" {
				t.Fatalf("row %+v should carry both the release group and the Apple collection", row)
			}
			// The cover of whoever came first stays.
			if row.cover != order[0].CoverURL {
				t.Fatalf("cover %q, want the first source's %q", row.cover, order[0].CoverURL)
			}
		})
	}
}

func TestEachSourceRepeatingItselfIsANoOp(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	for _, rel := range []storage.NewRelease{fromApple, fromApple, fromListenBrainz, fromApple, fromListenBrainz} {
		if _, err := releases.Record(ctx, rel, true); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if n := countNotifications(ctx, t, relChatA); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}
	onlyRelease(ctx, t)
}

// A release ListenBrainz never sees is the reason Apple is a source at all.
func TestAppleOnlyReleaseIsAnnounced(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	easy := fromApple
	easy.Title, easy.AppleCollectionID = "Easy", 1
	out, err := releases.Record(ctx, easy, true)
	if err != nil || !out.Created || out.Notified != 1 {
		t.Fatalf("Record: %+v, %v", out, err)
	}
	if row := onlyRelease(ctx, t); row.group != "" || row.apple != 1 {
		t.Fatalf("row %+v: want an Apple-only release", row)
	}
}

// Two different releases that reduce to one key — a title-track single and
// its album, two release groups titled alike — must both be announced.
// Twice is better than never.
func TestDifferentReleasesWithOneMatchKeyAreBothAnnounced(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	other := fromListenBrainz
	other.ReleaseGroupMBID, other.PrimaryType = relGroup2, "Album"
	for _, rel := range []storage.NewRelease{fromListenBrainz, other} {
		out, err := releases.Record(ctx, rel, true)
		if err != nil || !out.Created || out.Notified != 1 {
			t.Fatalf("Record %s: %+v, %v", rel.ReleaseGroupMBID, out, err)
		}
	}
	// And Apple, arriving last, joins one of them rather than making a third.
	if out, err := releases.Record(ctx, fromApple, true); err != nil || out.Created {
		t.Fatalf("Apple after both: %+v, %v", out, err)
	}
	if n := countNotifications(ctx, t, relChatA); n != 2 {
		t.Fatalf("%d notifications, want 2", n)
	}
}

func TestBackfillLetsAppleFindOlderReleases(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	if _, err := releases.Record(ctx, fromListenBrainz, true); err != nil {
		t.Fatal(err)
	}
	// As if recorded before match keys existed.
	if _, err := testDBPool.Exec(ctx,
		`UPDATE releases SET match_key = NULL WHERE artist_mbid = $1`, relArtist); err != nil {
		t.Fatal(err)
	}
	if _, err := releases.BackfillMatchKeys(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if out, err := releases.Record(ctx, fromApple, true); err != nil || out.Created {
		t.Fatalf("Apple after backfill: %+v, %v — want it matched to the existing release", out, err)
	}
	if n := countNotifications(ctx, t, relChatA); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}
}

func TestRecordNeedsASourceID(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	none := fromApple
	none.AppleCollectionID = 0
	if _, err := releases.Record(ctx, none, true); err == nil {
		t.Fatal("a release with neither a release group nor an Apple id was accepted")
	}
}

func TestMatchKey(t *testing.T) {
	key := func(title string) string {
		k := storage.MatchKey(title)
		if k == nil {
			return "<nil>"
		}
		return *k
	}
	for _, c := range [][2]string{
		{"Money, Cash, Hoes (feat. DMX) - Single", "Money, Cash, Hoes"},
		{"On To The Next One [feat. Swizz Beatz]", "On to the next one"},
		{"Nothing Burns Like Love - EP", "Nothing Burns Like Love"},
		{"STRANGER THAN HEAVEN (with Snoop Dogg)", "Stranger Than Heaven"},
		{"あいみょん - Single", "あいみょん"},
	} {
		if a, b := key(c[0]), key(c[1]); a != b {
			t.Errorf("%q and %q should match: %q vs %q", c[0], c[1], a, b)
		}
	}
	if a, b := key("Vessel (piano)"), key("Vessel"); a == b {
		t.Errorf("a version in brackets is part of the title, both gave %q", a)
	}
	if k := storage.MatchKey("(feat. X)"); k != nil {
		t.Errorf("a title with nothing left gave key %q, want nil", *k)
	}
}

// Found by replaying an Apple pass against a copy of production (19.12.2026):
// each of these was announced twice before the rule became "same title, a
// shared artist, within a week".
func TestSourcesThatDisagreeStillMeet(t *testing.T) {
	const ado = "dddddddd-0000-4000-8000-000000000011"
	cases := map[string]struct{ lb, apple func(*storage.NewRelease) }{
		"the type differs": {
			lb:    func(r *storage.NewRelease) { r.PrimaryType = "EP" },
			apple: func(r *storage.NewRelease) { r.PrimaryType = "Album" },
		},
		"the date is a day apart": {
			lb:    func(*storage.NewRelease) {},
			apple: func(r *storage.NewRelease) { r.ReleaseDate = day18.AddDate(0, 0, 1) },
		},
		"filed under different artists of a collaboration": {
			lb: func(r *storage.NewRelease) { r.ArtistMBID, r.CreditedMBIDs = ado, []string{relArtist} },
			apple: func(r *storage.NewRelease) {
				r.CreditedMBIDs = []string{ado}
			},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, releases := subscribedReleases(t)
			_, _ = testDBPool.Exec(ctx, `INSERT INTO artists (mbid, name) VALUES ($1, 'Ado') ON CONFLICT DO NOTHING`, ado)
			t.Cleanup(func() {
				_, _ = testDBPool.Exec(ctx, `DELETE FROM releases WHERE artist_mbid = $1`, ado)
				_, _ = testDBPool.Exec(ctx, `DELETE FROM artists WHERE mbid = $1`, ado)
			})
			lb, apple := fromListenBrainz, fromApple
			c.lb(&lb)
			c.apple(&apple)
			if out, err := releases.Record(ctx, lb, true); err != nil || !out.Created {
				t.Fatalf("ListenBrainz: %+v, %v", out, err)
			}
			if out, err := releases.Record(ctx, apple, true); err != nil || out.Created {
				t.Fatalf("Apple: %+v, %v — want it matched to the ListenBrainz release", out, err)
			}
			if n := countNotifications(ctx, t, relChatA); n != 1 {
				t.Fatalf("%d notifications, want 1", n)
			}
		})
	}
}

// Apple lists a clean and an explicit edition as two collections. One release.
func TestTwoAppleEditionsAreOneRelease(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	explicit := fromApple
	explicit.AppleCollectionID++
	for _, rel := range []storage.NewRelease{fromApple, explicit} {
		if _, err := releases.Record(ctx, rel, true); err != nil {
			t.Fatal(err)
		}
	}
	if n := countNotifications(ctx, t, relChatA); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}
}

// An album named after a single that came out months before is a new release.
func TestSameTitleMonthsLaterIsANewRelease(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	album := fromApple
	album.AppleCollectionID, album.PrimaryType = 77, "Album"
	album.ReleaseDate = day18.AddDate(0, 3, 0)
	for _, rel := range []storage.NewRelease{fromListenBrainz, album} {
		if out, err := releases.Record(ctx, rel, true); err != nil || !out.Created {
			t.Fatalf("Record %s: %+v, %v", describeForTest(rel), out, err)
		}
	}
}

func describeForTest(rel storage.NewRelease) string { return rel.Title + " " + rel.PrimaryType }

// The poller and the Apple worker run in separate goroutines and can see one
// release in the same moment. The advisory lock is what keeps that to one
// notification; without it both would find nothing and both would insert.
func TestBothSourcesAtOnceAnnounceOnce(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	requireDisposableDB(ctx, t)

	for round := 0; round < 20; round++ {
		lb, apple := fromListenBrainz, fromApple
		lb.Title = fmt.Sprintf("Race %d", round)
		apple.Title = lb.Title + " - Single"
		lb.ReleaseGroupMBID = fmt.Sprintf("eeeeeeee-0000-4000-8000-%012d", 100+round)
		apple.AppleCollectionID = int64(9_000_000_000 + round)

		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, rel := range []storage.NewRelease{lb, apple} {
			wg.Add(1)
			go func(rel storage.NewRelease) {
				defer wg.Done()
				_, err := releases.Record(ctx, rel, true)
				errs <- err
			}(rel)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
	if n := countNotifications(ctx, t, relChatA); n != 20 {
		t.Fatalf("%d notifications for 20 releases each seen by both sources at once, want 20", n)
	}
}

// Apple's details reach the message whichever source came first, and its cover
// wins over Cover Art Archive's.
func TestAppleDetailsReachTheMessage(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	explicit := true
	apple := fromApple
	apple.CoverURL, apple.AppleCoverURL, apple.Explicit, apple.TrackCount =
		"", "https://is1-ssl.mzstatic.com/image/thumb/a/1200x1200bb.jpg", &explicit, 2
	for _, rel := range []storage.NewRelease{fromListenBrainz, apple} {
		if _, err := releases.Record(ctx, rel, true); err != nil {
			t.Fatal(err)
		}
	}
	var cover, page string
	var isExplicit bool
	var tracks int
	if err := testDBPool.QueryRow(ctx, `
		SELECT coalesce(apple_cover_url, cover_url), apple_url, explicit, track_count
		FROM releases WHERE artist_mbid = $1`, relArtist).Scan(&cover, &page, &isExplicit, &tracks); err != nil {
		t.Fatal(err)
	}
	if cover != apple.AppleCoverURL || page != apple.AppleURL || !isExplicit || tracks != 2 {
		t.Fatalf("cover %q page %q explicit %v tracks %d", cover, page, isExplicit, tracks)
	}
}

// ListenBrainz files "Orange juice" as a single; Apple's sighting of the same
// track adds the album it is from, without a second notification.
func TestAPreReleaseTrackMeetsTheListenBrainzSingle(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	lb := fromListenBrainz
	lb.Title = "Orange juice"
	track := fromApple
	track.Title, track.AppleCollectionID = "Orange juice", 6841847160
	track.FromAlbum, track.FromAlbumDate = "Smile Week", time.Date(2027, 1, 27, 0, 0, 0, 0, time.UTC)
	for _, rel := range []storage.NewRelease{lb, track} {
		if _, err := releases.Record(ctx, rel, true); err != nil {
			t.Fatal(err)
		}
	}
	var album string
	var due time.Time
	if err := testDBPool.QueryRow(ctx,
		`SELECT from_album, from_album_date FROM releases WHERE artist_mbid = $1`, relArtist).Scan(&album, &due); err != nil {
		t.Fatal(err)
	}
	if album != "Smile Week" || !due.Equal(track.FromAlbumDate) {
		t.Fatalf("from_album %q due %v", album, due)
	}
	if n := countNotifications(ctx, t, relChatA); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}
}

// Apple lists the clean edition first; the explicit one must still mark it.
func TestExplicitIfAnyEditionIs(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	clean, dirty := false, true
	a, b := fromApple, fromApple
	a.Explicit = &clean
	b.AppleCollectionID, b.Explicit = b.AppleCollectionID+1, &dirty
	for _, rel := range []storage.NewRelease{a, b} {
		if _, err := releases.Record(ctx, rel, true); err != nil {
			t.Fatal(err)
		}
	}
	var explicit bool
	if err := testDBPool.QueryRow(ctx, `SELECT explicit FROM releases WHERE artist_mbid = $1`, relArtist).Scan(&explicit); err != nil {
		t.Fatal(err)
	}
	if !explicit {
		t.Fatal("the explicit edition did not mark the release explicit")
	}
}

// D21: ListenBrainz usually sees a release first, so the message goes out
// without Apple's cover, link or preview. When Apple's sighting adds them, the
// delivered message is due an update — once, and not for a sighting that
// adds nothing.
func TestAppleDetailsMarkTheDeliveredMessageForAnUpdate(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	outbox := storage.NewNotifications(testDBPool, 5*time.Minute, 5)

	if _, err := releases.Record(ctx, fromListenBrainz, true); err != nil {
		t.Fatal(err)
	}
	claimed, err := outbox.Claim(ctx, 50)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed %d, err %v", len(claimed), err)
	}
	id := claimed[0].ID
	if err := outbox.MarkSent(ctx, id, "photo:7", false); err != nil {
		t.Fatal(err)
	}
	if due, _ := outbox.ClaimRefresh(ctx, 50); len(due) != 0 {
		t.Fatalf("%d updates due before Apple said anything", len(due))
	}

	apple := fromApple
	apple.CoverURL, apple.AppleCoverURL = "", "https://is1-ssl.mzstatic.com/image/thumb/a/1200x1200bb.jpg"
	apple.PreviewURL, apple.PreviewTitle = "https://audio-ssl.itunes.apple.com/p/x.m4a", "Money, Cash, Hoes"
	if _, err := releases.Record(ctx, apple, true); err != nil {
		t.Fatal(err)
	}
	due, err := outbox.ClaimRefresh(ctx, 50)
	if err != nil || len(due) != 1 {
		t.Fatalf("%d updates due, err %v — want the delivered message", len(due), err)
	}
	p := due[0]
	if p.ID != id || p.MessageRef != "photo:7" || p.PreviewSent || p.CoverURL != apple.AppleCoverURL ||
		p.AppleMusicURL != apple.AppleURL || p.PreviewURL != apple.PreviewURL || p.PreviewTitle != apple.PreviewTitle {
		t.Fatalf("update %+v", p)
	}
	if err := outbox.MarkRefreshed(ctx, id, "", true); err != nil {
		t.Fatal(err)
	}

	// The same sighting again changes nothing, so nothing is due.
	if _, err := releases.Record(ctx, apple, true); err != nil {
		t.Fatal(err)
	}
	if due, _ := outbox.ClaimRefresh(ctx, 50); len(due) != 0 {
		t.Fatalf("%d updates due after a sighting that added nothing", len(due))
	}
	var ref string
	var preview bool
	if err := testDBPool.QueryRow(ctx,
		`SELECT message_ref, preview_sent FROM notifications WHERE id = $1`, id).Scan(&ref, &preview); err != nil {
		t.Fatal(err)
	}
	if ref != "photo:7" || !preview {
		t.Fatalf("ref %q preview %v", ref, preview)
	}
}

// C61: one single entered in MusicBrainz twice — Lil Baby's "Don’t Forget
// Where You Came From", with ’ in one release group and ' in the other — is
// one release, announced once, and stays one when either group is seen again.
func TestOneSingleEnteredTwiceIsAnnouncedOnce(t *testing.T) {
	ctx, releases := subscribedReleases(t)
	first := fromListenBrainz
	first.Title = "Don’t Forget Where You Came From"
	second := first
	second.ReleaseGroupMBID, second.Title = relGroup2, "Don't Forget Where You Came From"

	for i, rel := range []storage.NewRelease{first, second, first, second} {
		out, err := releases.Record(ctx, rel, true)
		if err != nil || out.Created != (i == 0) {
			t.Fatalf("sighting %d: %+v, %v", i, out, err)
		}
	}
	if n := countNotifications(ctx, t, relChatA); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}
	if row := onlyRelease(ctx, t); row.group != first.ReleaseGroupMBID {
		t.Fatalf("row %+v: the first group seen should stay", row)
	}
}
