package worker

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"math"
)

//go:embed jobs.sql
var schema string

var ErrFull = errors.New("job capacity reached")

type Store struct{ DB *sql.DB }

type claim struct {
	id      int64
	attempt int
	input   Input
}

func (s Store) Migrate(ctx context.Context) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Serialize concurrent startups before running PostgreSQL DDL.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(90401)"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	return tx.Commit()
}

func (s Store) Submit(ctx context.Context, input Input) (Job, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	// Serialize admission so concurrent submissions respect the durable bound.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(90402)"); err != nil {
		return Job{}, err
	}
	var active int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE status IN ('queued', 'running')").Scan(&active); err != nil {
		return Job{}, err
	}
	if active >= maxOutstanding {
		return Job{}, ErrFull
	}
	var id int64
	err = tx.QueryRowContext(ctx, "INSERT INTO jobs (subject, action, resource) VALUES ($1, $2, $3) RETURNING id", input.Subject, input.Action, input.Resource).Scan(&id)
	if err != nil {
		return Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return Job{}, err
	}
	return Job{ID: uint64(id), Status: "queued", Input: input}, nil
}

func (s Store) Get(ctx context.Context, id uint64) (Job, error) {
	if id > math.MaxInt64 {
		return Job{}, sql.ErrNoRows
	}
	job := Job{ID: id}
	var result Result
	err := s.DB.QueryRowContext(ctx, `SELECT subject, action, resource, status, allowed, reason, replica, error
		FROM jobs WHERE id = $1`, int64(id)).Scan(&job.Input.Subject, &job.Input.Action, &job.Input.Resource,
		&job.Status, &result.Allowed, &result.Reason, &result.Replica, &job.Error)
	if err == nil && job.Status == "succeeded" {
		job.Result = &result
	}
	return job, err
}

func (s Store) claim(ctx context.Context, capacity int) ([]claim, error) {
	// Exhausted leases become terminal. Other expired leases are reclaimable
	// and increment the attempt, which also serves as the fencing token.
	rows, err := s.DB.QueryContext(ctx, `
		WITH exhausted AS (
			UPDATE jobs SET status = 'failed', lease_until = NULL, error = 'job attempts exhausted'
			WHERE status = 'running' AND lease_until <= statement_timestamp() AND attempt >= $2
		), selected AS (
			SELECT id FROM jobs
			WHERE attempt < $2 AND (status = 'queued' OR (status = 'running' AND lease_until <= statement_timestamp()))
			ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED
		)
		UPDATE jobs SET status = 'running', attempt = jobs.attempt + 1,
			lease_until = statement_timestamp() + interval '15 seconds'
		FROM selected WHERE jobs.id = selected.id
		RETURNING jobs.id, jobs.attempt, jobs.subject, jobs.action, jobs.resource`, capacity, maxAttempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var claims []claim
	for rows.Next() {
		var job claim
		if err := rows.Scan(&job.id, &job.attempt, &job.input.Subject, &job.input.Action, &job.input.Resource); err != nil {
			return nil, err
		}
		claims = append(claims, job)
	}
	return claims, rows.Err()
}

func (s Store) finish(ctx context.Context, job claim, result Result, checkErr error) error {
	status, message := "succeeded", ""
	if checkErr != nil {
		status, message = "failed", "decision service unavailable"
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE jobs
		SET status = $3, lease_until = NULL, allowed = $4, reason = $5, replica = $6, error = $7
		WHERE id = $1 AND attempt = $2 AND status = 'running' AND lease_until > clock_timestamp()`,
		job.id, job.attempt, status, result.Allowed, result.Reason, result.Replica, message)
	return err
}
