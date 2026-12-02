package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	decision "authzlab/api/decision/v1"
	"authzlab/internal/worker"
)

func TestPostgresAcceptedJobSurvivesRestart(t *testing.T) {
	dsn := os.Getenv("JOBS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("run make test-jobs-postgres for PostgreSQL integration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	openStore := func() worker.Store {
		t.Helper()
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		store := worker.Store{DB: db}
		if err := store.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		return store
	}

	// Keep polling off until the replacement instance starts.
	first := openStore()
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/jobs",
		strings.NewReader(`{"subject":"restart","action":"read","resource":"document"}`))
	response := httptest.NewRecorder()
	jobsHandler(first).ServeHTTP(response, request)
	var accepted worker.Job
	if response.Code != http.StatusAccepted {
		t.Fatalf("POST status = %d, body = %s", response.Code, response.Body)
	}
	if err := json.NewDecoder(response.Body).Decode(&accepted); err != nil || accepted.ID == 0 || accepted.Status != "queued" {
		t.Fatalf("accepted job = %+v, error %v", accepted, err)
	}
	location := response.Header().Get("Location")
	if err := first.DB.Close(); err != nil {
		t.Fatal(err)
	}

	second := openStore()
	t.Cleanup(func() {
		if _, err := second.DB.Exec("DELETE FROM jobs WHERE id = $1", int64(accepted.ID)); err != nil {
			t.Error(err)
		}
	})
	handler := jobsHandler(second)
	getJob := func() worker.Job {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, location, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET status = %d, body = %s", response.Code, response.Body)
		}
		var job worker.Job
		if err := json.NewDecoder(response.Body).Decode(&job); err != nil || job.ID != accepted.ID {
			t.Fatalf("GET job = %+v, error %v", job, err)
		}
		return job
	}
	if job := getJob(); job.Status != "queued" {
		t.Fatalf("status after restart = %q", job.Status)
	}

	pollCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(pollCtx, second, func(_ context.Context, _ worker.Input) (*decision.CheckResponse, error) {
			return &decision.CheckResponse{Allowed: true, Reason: "explicit_allow", Replica: "test"}, nil
		})
	}()
	defer func() {
		stop()
		<-done
	}()

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("job did not complete after restart")
		case <-ticker.C:
			job := getJob()
			if job.Status == "succeeded" && job.Result != nil && job.Result.Allowed {
				return
			}
		}
	}
}
