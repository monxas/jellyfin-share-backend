package database

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jellyfin-share/jellyfin-share-backend/internal/models"
)

// Needs a disposable PostgreSQL database; CI provides one.
func testDB(t *testing.T) *DB {
	dsn := os.Getenv("JFSHARE_TEST_DSN")
	if dsn == "" {
		t.Skip("JFSHARE_TEST_DSN not set")
	}
	db, err := New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.RunMigrationsFromPath(context.Background(), "../../migrations"); err != nil {
		t.Fatal(err)
	}
	return db
}

func newShare(t *testing.T, db *DB, limitColumn string, limit int) uuid.UUID {
	id := uuid.New()
	share := &models.Share{ID: id, PublicToken: id.String(), JellyfinItemID: "i", JellyfinUserID: "u", Title: "t", ItemType: "Movie", CreatedAt: time.Now()}
	if err := db.CreateShare(context.Background(), share); err != nil {
		t.Fatal(err)
	}
	if limitColumn != "" {
		db.MustExec("UPDATE shares SET "+limitColumn+" = $1 WHERE id = $2", limit, id)
	}
	return id
}

func newSession(share uuid.UUID) *models.ShareSession {
	id := uuid.New()
	return &models.ShareSession{ID: id, ShareID: share, SessionToken: id.String(), StartedAt: time.Now(), LastHeartbeatAt: time.Now()}
}

func TestStartPlayEnforcesLimitsConcurrently(t *testing.T) {
	db := testDB(t)
	for _, column := range []string{"max_total_plays", "max_concurrent_viewers"} {
		share := newShare(t, db, column, 3)
		var started atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				ok, err := db.StartPlay(context.Background(), newSession(share))
				if err != nil {
					t.Error(err)
				}
				if ok {
					started.Add(1)
				}
			})
		}
		wg.Wait()
		if started.Load() != 3 {
			t.Errorf("%s: %d plays started, want 3", column, started.Load())
		}
	}
	revoked := newShare(t, db, "", 0)
	if err := db.RevokeShare(context.Background(), revoked); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.StartPlay(context.Background(), newSession(revoked)); ok || err != nil {
		t.Errorf("revoked share: started=%v err=%v", ok, err)
	}
}

func TestFinishSessionReleasesOneSlot(t *testing.T) {
	db := testDB(t)
	share := newShare(t, db, "", 0)
	first := newSession(share)
	for _, s := range []*models.ShareSession{first, newSession(share)} {
		if ok, err := db.StartPlay(context.Background(), s); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	for range 3 {
		if err := db.FinishSession(context.Background(), first.ID, models.TerminationReasonNormal); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.ReconcileConcurrentViewers(context.Background(), share, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetShareByID(context.Background(), share)
	if err != nil || got.CurrentConcurrentViewers != 1 || got.TotalPlays != 2 {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestMigrationScrubsAuditedPasswords(t *testing.T) {
	db := testDB(t)
	id := uuid.New()
	db.MustExec(`INSERT INTO audit_logs (id, event_type, details) VALUES ($1, 'share_updated', '{"updates":{"password":"hunter2","maxTotalPlays":3}}')`, id)
	sql, err := os.ReadFile("../../migrations/000005_scrub_audit_passwords.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	db.MustExec(string(sql))
	var details string
	if err := db.Get(&details, `SELECT details::text FROM audit_logs WHERE id = $1`, id); err != nil || details != `{"updates": {"maxTotalPlays": 3}}` {
		t.Errorf("details = %s, %v", details, err)
	}
}
