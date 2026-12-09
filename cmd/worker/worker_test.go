package main

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"launchpad/internal/deployment"
	"launchpad/internal/jobs"
	"launchpad/internal/runtime"
	"launchpad/internal/testdb"
)

// fakeRuntime records deployments; instances stay running.
type fakeRuntime struct {
	mu       sync.Mutex
	deploys  map[string]int // job ID -> Deploy calls
	onDeploy func(jobID string)
}

func (f *fakeRuntime) Deploy(ctx context.Context, req runtime.DeployRequest) (runtime.Instance, error) {
	f.mu.Lock()
	if f.deploys == nil {
		f.deploys = map[string]int{}
	}
	f.deploys[req.JobID]++
	hook := f.onDeploy
	f.mu.Unlock()
	if hook != nil {
		hook(req.JobID)
	}
	return runtime.Instance{ID: "c-" + req.JobID}, nil
}

func (f *fakeRuntime) Inspect(ctx context.Context, id string) (runtime.InstanceStatus, error) {
	return runtime.InstanceStatus{ID: id, Running: true, Status: "running"}, nil
}
func (f *fakeRuntime) Stop(context.Context, string) error   { return nil }
func (f *fakeRuntime) Remove(context.Context, string) error { return nil }
func (f *fakeRuntime) Logs(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(nil), nil
}

func newWorker(t *testing.T) (*Worker, *pgxpool.Pool, *fakeRuntime, string) {
	db := testdb.New(t)
	rt := &fakeRuntime{}
	w := &Worker{
		jobs:     jobs.NewStore(db),
		executor: deployment.NewExecutor(rt),
		consumer: uuid.NewString(),
	}
	return w, db, rt, testdb.Release(t, db, "nginx:alpine")
}

func jobState(t *testing.T, db *pgxpool.Pool, id string) (status string, attempts int, container *string) {
	t.Helper()
	if err := db.QueryRow(context.Background(),
		`SELECT status, attempts, container_id FROM deployment_jobs WHERE id=$1`, id,
	).Scan(&status, &attempts, &container); err != nil {
		t.Fatal(err)
	}
	return
}

// Jobs with no Redis notification are found by the PostgreSQL scan.
func TestReconcileDeploysUnnotifiedJobs(t *testing.T) {
	w, db, rt, rel := newWorker(t)
	ids := testdb.Jobs(t, db, rel, 3)

	w.reconcile(context.Background())

	for _, id := range ids {
		if st, _, c := jobState(t, db, id); st != "succeeded" || c == nil {
			t.Errorf("job %s: status=%s container=%v", id, st, c)
		}
		if rt.deploys[id] != 1 {
			t.Errorf("job %s deployed %d times", id, rt.deploys[id])
		}
	}
}

// A job whose worker died mid-deploy is reclaimed after its lease expires
// and finished by another worker.
func TestReconcileRecoversJobFromCrashedWorker(t *testing.T) {
	w, db, _, rel := newWorker(t)
	id := testdb.Jobs(t, db, rel, 1)[0]
	ctx := context.Background()

	crashed := jobs.NewStore(db)
	if _, _, ok, _ := crashed.Claim(ctx, id, "crashed-worker"); !ok {
		t.Fatal("claim failed")
	}
	w.reconcile(ctx) // lease still live: must not touch it
	if st, _, _ := jobState(t, db, id); st != "running" {
		t.Fatalf("live job touched: %s", st)
	}

	db.Exec(ctx, `UPDATE deployment_jobs SET lease_expires_at = NOW() - INTERVAL '1 second' WHERE id=$1`, id)
	w.reconcile(ctx)

	if st, attempts, _ := jobState(t, db, id); st != "succeeded" || attempts != 2 {
		t.Fatalf("status=%s attempts=%d, want succeeded on attempt 2", st, attempts)
	}
}

// SIGTERM during a deployment lets the job finish instead of failing it.
func TestShutdownFinishesInFlightJob(t *testing.T) {
	w, db, _, rel := newWorker(t)
	id := testdb.Jobs(t, db, rel, 1)[0]

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel) // signal arrives mid-deploy

	if err := w.process(ctx, id); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := jobState(t, db, id); st != "succeeded" {
		t.Fatalf("status=%s after shutdown, want succeeded", st)
	}
}

// If another worker takes the job over, this worker stops and does not
// overwrite the new owner's state.
func TestLostLeaseAbortsWithoutOverwriting(t *testing.T) {
	w, db, rt, rel := newWorker(t)
	w.jobs.Lease = 1500 * time.Millisecond // heartbeat every 500ms
	id := testdb.Jobs(t, db, rel, 1)[0]
	rt.onDeploy = func(jobID string) {
		db.Exec(context.Background(),
			`UPDATE deployment_jobs SET claimed_by='other-worker' WHERE id=$1`, jobID)
	}

	start := time.Now()
	if err := w.process(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 1900*time.Millisecond {
		t.Errorf("deployment not cancelled promptly after losing lease (%s)", time.Since(start))
	}
	var owner string
	st, _, _ := jobState(t, db, id)
	db.QueryRow(context.Background(), `SELECT claimed_by FROM deployment_jobs WHERE id=$1`, id).Scan(&owner)
	if st != "running" || owner != "other-worker" {
		t.Fatalf("status=%s owner=%s; new owner's state was overwritten", st, owner)
	}
}
