// Package jobs owns the deployment job lifecycle stored in PostgreSQL.
//
// A job moves pending -> running -> succeeded | failed. A worker that claims a
// job holds a lease on it and must renew the lease while it works. If the
// worker dies, the lease expires and ReclaimExpired returns the job to pending
// (or fails it once MaxAttempts is reached), so no job stays running forever.
// Every write after the claim is conditioned on claimed_by, so a worker whose
// lease was taken away cannot overwrite the new owner's result.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"launchpad/internal/runtime"
)

const (
	StatusPending   = "pending"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

var (
	ErrInvalidTransition = errors.New("invalid deployment state transition")
	// ErrLeaseLost means the job is no longer running under this worker.
	ErrLeaseLost = errors.New("job lease lost")
)

// ValidTransition reports whether a job may move from one status to another.
func ValidTransition(from, to string) bool {
	switch from {
	case StatusPending:
		return to == StatusRunning
	case StatusRunning:
		return to == StatusSucceeded || to == StatusFailed || to == StatusPending
	default:
		return false
	}
}

type Store struct {
	db          *pgxpool.Pool
	Lease       time.Duration
	MaxAttempts int
}

func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db, Lease: 30 * time.Second, MaxAttempts: 3}
}

// PendingIDs returns up to limit pending job IDs, oldest first.
func (s *Store) PendingIDs(ctx context.Context, limit int) ([]string, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id FROM deployment_jobs
         WHERE status = 'pending'
         ORDER BY created_at, id
         LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Claim atomically moves a pending job to running under workerID. ok is false
// when the job is not pending (another worker took it, or it already finished).
func (s *Store) Claim(ctx context.Context, jobID, workerID string) (req runtime.DeployRequest, attempt int, ok bool, err error) {
	err = s.db.QueryRow(ctx,
		`UPDATE deployment_jobs AS j
         SET status = 'running',
             claimed_by = $2,
             lease_expires_at = NOW() + make_interval(secs => $3),
             attempts = j.attempts + 1,
             updated_at = NOW()
         FROM releases AS r
         WHERE j.id = $1
           AND j.release_id = r.id
           AND j.status = 'pending'
         RETURNING j.id, j.release_id, r.application_id,
                   r.image_ref, r.container_port, j.attempts`,
		jobID, workerID, s.Lease.Seconds(),
	).Scan(&req.JobID, &req.ReleaseID, &req.ApplicationID,
		&req.ImageRef, &req.ContainerPort, &attempt)

	if errors.Is(err, pgx.ErrNoRows) {
		return req, 0, false, nil
	}
	if err != nil {
		return req, 0, false, fmt.Errorf("claim job: %w", err)
	}
	return req, attempt, true, nil
}

// Heartbeat extends the lease. It returns ErrLeaseLost if the worker no
// longer owns the job.
func (s *Store) Heartbeat(ctx context.Context, jobID, workerID string) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE deployment_jobs
         SET lease_expires_at = NOW() + make_interval(secs => $3)
         WHERE id = $1 AND status = 'running' AND claimed_by = $2`,
		jobID, workerID, s.Lease.Seconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrLeaseLost
	}
	return nil
}

// Finish records the result of a running job owned by workerID.
func (s *Store) Finish(ctx context.Context, jobID, workerID, status string, containerID, errorMessage *string) error {
	// running -> pending is reserved for ReclaimExpired.
	if status == StatusPending || !ValidTransition(StatusRunning, status) {
		return fmt.Errorf("%w: running -> %s", ErrInvalidTransition, status)
	}
	if status == StatusSucceeded && (containerID == nil || *containerID == "") {
		return errors.New("successful deployment requires container ID")
	}
	if status == StatusFailed && (errorMessage == nil || *errorMessage == "") {
		return errors.New("failed deployment requires error message")
	}

	tag, err := s.db.Exec(ctx,
		`UPDATE deployment_jobs
         SET status = $3,
             container_id = COALESCE($4, container_id),
             error_message = $5,
             lease_expires_at = NULL,
             updated_at = NOW()
         WHERE id = $1 AND status = 'running' AND claimed_by = $2`,
		jobID, workerID, status, containerID, errorMessage)
	if err != nil {
		return fmt.Errorf("finish job: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrLeaseLost
	}
	return nil
}

// ReclaimExpired returns running jobs whose lease has expired to pending, or
// marks them failed once they have used MaxAttempts. Jobs left running by
// versions without leases (NULL lease) are treated as expired.
func (s *Store) ReclaimExpired(ctx context.Context) (requeued, failed int64, err error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE deployment_jobs
         SET status = 'failed',
             error_message = 'worker lost while deploying; gave up after ' || attempts || ' attempts',
             claimed_by = NULL,
             lease_expires_at = NULL,
             updated_at = NOW()
         WHERE status = 'running'
           AND (lease_expires_at IS NULL OR lease_expires_at < NOW())
           AND attempts >= $1`, s.MaxAttempts)
	if err != nil {
		return 0, 0, fmt.Errorf("fail exhausted jobs: %w", err)
	}
	failed = tag.RowsAffected()

	tag, err = s.db.Exec(ctx,
		`UPDATE deployment_jobs
         SET status = 'pending',
             claimed_by = NULL,
             lease_expires_at = NULL,
             updated_at = NOW()
         WHERE status = 'running'
           AND (lease_expires_at IS NULL OR lease_expires_at < NOW())
           AND attempts < $1`, s.MaxAttempts)
	if err != nil {
		return 0, failed, fmt.Errorf("requeue expired jobs: %w", err)
	}
	return tag.RowsAffected(), failed, nil
}
