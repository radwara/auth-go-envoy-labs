package worker

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"
)

func TestPostgresFencesStaleCompletion(t *testing.T) {
	dsn := os.Getenv("JOBS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("run make test-jobs-postgres for PostgreSQL integration")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store := Store{DB: db}
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := store.Submit(ctx, Input{Subject: "lease-test", Action: "read", Resource: "document"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM jobs WHERE id = $1", int64(job.ID)); err != nil {
			t.Error(err)
		}
	})
	claimJob := func() claim {
		t.Helper()
		claims, err := store.claim(ctx, 1)
		if err != nil || len(claims) != 1 || uint64(claims[0].id) != job.ID {
			t.Fatalf("claim job %d: claims %v, error %v", job.ID, claims, err)
		}
		return claims[0]
	}
	assertRunning := func() {
		t.Helper()
		got, err := store.Get(ctx, job.ID)
		if err != nil || got.Status != "running" || got.Result != nil || got.Error != "" {
			t.Fatalf("job after stale completion = %+v, error %v", got, err)
		}
	}

	first := claimJob()
	if _, err := db.ExecContext(ctx, "UPDATE jobs SET lease_until = now() - interval '1 second' WHERE id = $1", first.id); err != nil {
		t.Fatal(err)
	}
	if err := store.finish(ctx, first, Result{Allowed: true, Reason: "expired"}, nil); err != nil {
		t.Fatal(err)
	}
	assertRunning()

	second := claimJob()
	if second.attempt != first.attempt+1 {
		t.Fatalf("reclaimed attempt = %d, prior attempt = %d", second.attempt, first.attempt)
	}
	if err := store.finish(ctx, first, Result{Allowed: true, Reason: "superseded"}, nil); err != nil {
		t.Fatal(err)
	}
	assertRunning()

	want := Result{Allowed: false, Reason: "explicit_deny", Replica: "test"}
	if err := store.finish(ctx, second, want, nil); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, job.ID)
	if err != nil || got.Status != "succeeded" || got.Result == nil || *got.Result != want {
		t.Fatalf("job after current completion = %+v, error %v", got, err)
	}
}
