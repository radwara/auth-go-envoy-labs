package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	decision "authzlab/api/decision/v1"
	"authzlab/internal/policy"
	"authzlab/internal/transport"
	"authzlab/internal/worker"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, cancel := transport.Context()
	defer cancel()
	db, err := policy.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	store := worker.Store{DB: db}
	migrateCtx, stopMigration := context.WithTimeout(ctx, 5*time.Second)
	err = store.Migrate(migrateCtx)
	stopMigration()
	if err != nil {
		return err
	}
	conn, err := transport.DecisionClient()
	if err != nil {
		return err
	}
	defer conn.Close()
	client := decision.NewDecisionServiceClient(conn)
	pollCtx, stopPoll := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(pollCtx, store, func(ctx context.Context, input worker.Input) (*decision.CheckResponse, error) {
			return transport.Check(ctx, client, input)
		})
	}()
	defer func() {
		stopPoll()
		<-done
	}()
	return transport.Serve(ctx, transport.Env("HTTP_ADDR", ":8082"), jobsHandler(store))
}

func jobsHandler(store worker.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := store.DB.PingContext(r.Context()); err != nil {
			transport.Error(w, 503, "database unavailable")
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		var input worker.Input
		if !transport.Read(w, r, &input) {
			return
		}
		if !input.Valid() {
			transport.Error(w, 400, "valid subject, action and resource required")
			return
		}
		job, err := store.Submit(r.Context(), input)
		if err != nil {
			w.Header().Set("Retry-After", "1")
			message := "job store unavailable"
			if errors.Is(err, worker.ErrFull) {
				message = err.Error()
			} else {
				log.Printf("submit job: %v", err)
			}
			transport.Error(w, 503, message)
			return
		}
		w.Header().Set("Location", "/jobs/"+strconv.FormatUint(job.ID, 10))
		transport.Write(w, 202, job)
	})
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
		if err != nil || id == 0 {
			transport.Error(w, 400, "invalid job ID")
			return
		}
		job, err := store.Get(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			transport.Error(w, 404, "job not found")
			return
		}
		if err != nil {
			log.Printf("get job: %v", err)
			transport.Error(w, 503, "job store unavailable")
			return
		}
		transport.Write(w, 200, job)
	})
	return mux
}
