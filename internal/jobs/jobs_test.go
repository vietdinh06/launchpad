package jobs_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"launchpad/internal/jobs"
	"launchpad/internal/testdb"
)

var ctx = context.Background()

func strp(s string) *string { return &s }

func status(t *testing.T, db *pgxpool.Pool, id string) (st string, attempts int, owner *string) {
	t.Helper()
	if err := db.QueryRow(ctx,
		`SELECT status, attempts, claimed_by FROM deployment_jobs WHERE id = $1`, id,
	).Scan(&st, &attempts, &owner); err != nil {
		t.Fatal(err)
	}
	return
}

func expireLease(t *testing.T, db *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := db.Exec(ctx,
		`UPDATE deployment_jobs SET lease_expires_at = NOW() - INTERVAL '1 second' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T, n int) (*pgxpool.Pool, *jobs.Store, []string) {
	db := testdb.New(t)
	ids := testdb.Jobs(t, db, testdb.Release(t, db, "nginx:alpine"), n)
	return db, jobs.NewStore(db), ids
}

func TestValidTransition(t *testing.T) {
	tests := []struct {
		from, to string
		allowed  bool
	}{
		{"pending", "running", true},
		{"running", "succeeded", true},
		{"running", "failed", true},
		{"running", "pending", true}, // lease reclaim
		{"pending", "succeeded", false},
		{"pending", "failed", false},
		{"succeeded", "running", false},
		{"succeeded", "pending", false},
		{"failed", "pending", false},
		{"failed", "running", false},
	}
	for _, tt := range tests {
		if got := jobs.ValidTransition(tt.from, tt.to); got != tt.allowed {
			t.Errorf("%s -> %s: got %v, want %v", tt.from, tt.to, got, tt.allowed)
		}
	}
}

func TestClaimReturnsDeployRequest(t *testing.T) {
	db, store, ids := setup(t, 1)

	req, attempt, ok, err := store.Claim(ctx, ids[0], "w1")
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if req.JobID != ids[0] || req.ImageRef != "nginx:alpine" || req.ContainerPort != 80 || attempt != 1 {
		t.Fatalf("unexpected request %+v attempt %d", req, attempt)
	}
	st, _, owner := status(t, db, ids[0])
	if st != "running" || owner == nil || *owner != "w1" {
		t.Fatalf("status=%s owner=%v", st, owner)
	}
}

func TestClaimUnknownOrFinishedJob(t *testing.T) {
	_, store, ids := setup(t, 1)

	if _, _, ok, err := store.Claim(ctx, uuid.NewString(), "w1"); ok || err != nil {
		t.Fatalf("unknown job: ok=%v err=%v", ok, err)
	}
	store.Claim(ctx, ids[0], "w1")
	if err := store.Finish(ctx, ids[0], "w1", jobs.StatusSucceeded, strp("c1"), nil); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := store.Claim(ctx, ids[0], "w2"); ok {
		t.Fatal("claimed a succeeded job")
	}
}

// 64 workers race for one job: exactly one wins.
func TestClaimIsExclusive(t *testing.T) {
	_, store, ids := setup(t, 1)

	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, ok, err := store.Claim(ctx, ids[0], uuid.NewString())
			if err != nil {
				t.Error(err)
			}
			if ok {
				wins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("job claimed %d times, want 1", wins.Load())
	}
}

// 8 workers drain 200 jobs by scanning and claiming: every job is claimed
// exactly once, and none is missed.
func TestConcurrentWorkersClaimEachJobOnce(t *testing.T) {
	_, store, ids := setup(t, 200)

	var mu sync.Mutex
	claims := map[string]int{}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(worker string) {
			defer wg.Done()
			for {
				pending, err := store.PendingIDs(ctx, 20)
				if err != nil {
					t.Error(err)
					return
				}
				if len(pending) == 0 {
					return
				}
				for _, id := range pending {
					if _, _, ok, err := store.Claim(ctx, id, worker); err != nil {
						t.Error(err)
					} else if ok {
						mu.Lock()
						claims[id]++
						mu.Unlock()
					}
				}
			}
		}(uuid.NewString())
	}
	wg.Wait()

	if len(claims) != len(ids) {
		t.Fatalf("%d of %d jobs claimed", len(claims), len(ids))
	}
	for id, n := range claims {
		if n != 1 {
			t.Fatalf("job %s claimed %d times", id, n)
		}
	}
}

func TestFinishValidation(t *testing.T) {
	_, store, ids := setup(t, 1)
	store.Claim(ctx, ids[0], "w1")

	if err := store.Finish(ctx, ids[0], "w1", jobs.StatusPending, nil, nil); !errors.Is(err, jobs.ErrInvalidTransition) {
		t.Errorf("finish as pending: %v", err)
	}
	if err := store.Finish(ctx, ids[0], "w1", jobs.StatusSucceeded, nil, nil); err == nil {
		t.Error("succeeded without container ID accepted")
	}
	if err := store.Finish(ctx, ids[0], "w1", jobs.StatusFailed, nil, strp("")); err == nil {
		t.Error("failed without error message accepted")
	}
	if err := store.Finish(ctx, ids[0], "w1", jobs.StatusFailed, nil, strp("boom")); err != nil {
		t.Errorf("valid failure rejected: %v", err)
	}
	if err := store.Finish(ctx, ids[0], "w1", jobs.StatusSucceeded, strp("c"), nil); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Errorf("finished a job twice: %v", err)
	}
}

func TestFinishRequiresOwnership(t *testing.T) {
	_, store, ids := setup(t, 1)
	store.Claim(ctx, ids[0], "owner")

	if err := store.Finish(ctx, ids[0], "intruder", jobs.StatusSucceeded, strp("c"), nil); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("non-owner finish: %v", err)
	}
}

func TestLiveLeaseIsNotReclaimed(t *testing.T) {
	db, store, ids := setup(t, 1)
	store.Claim(ctx, ids[0], "w1")

	if requeued, failed, err := store.ReclaimExpired(ctx); err != nil || requeued+failed != 0 {
		t.Fatalf("reclaimed live job: requeued=%d failed=%d err=%v", requeued, failed, err)
	}
	if st, _, _ := status(t, db, ids[0]); st != "running" {
		t.Fatalf("status %s", st)
	}
}

func TestExpiredLeaseIsRequeuedAndRetried(t *testing.T) {
	db, store, ids := setup(t, 1)
	store.Claim(ctx, ids[0], "crashed")
	expireLease(t, db, ids[0])

	requeued, failed, err := store.ReclaimExpired(ctx)
	if err != nil || requeued != 1 || failed != 0 {
		t.Fatalf("requeued=%d failed=%d err=%v", requeued, failed, err)
	}
	if st, _, owner := status(t, db, ids[0]); st != "pending" || owner != nil {
		t.Fatalf("status=%s owner=%v", st, owner)
	}
	if _, attempt, ok, _ := store.Claim(ctx, ids[0], "rescuer"); !ok || attempt != 2 {
		t.Fatalf("retry claim ok=%v attempt=%d", ok, attempt)
	}
}

// A worker that stalls past its lease must not overwrite the result of the
// worker that took the job over.
func TestZombieWorkerCannotFinishReclaimedJob(t *testing.T) {
	db, store, ids := setup(t, 1)
	store.Claim(ctx, ids[0], "zombie")
	expireLease(t, db, ids[0])
	store.ReclaimExpired(ctx)
	store.Claim(ctx, ids[0], "rescuer")

	if err := store.Heartbeat(ctx, ids[0], "zombie"); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Errorf("zombie heartbeat: %v", err)
	}
	if err := store.Finish(ctx, ids[0], "zombie", jobs.StatusFailed, nil, strp("late")); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Errorf("zombie finish: %v", err)
	}
	if err := store.Finish(ctx, ids[0], "rescuer", jobs.StatusSucceeded, strp("c"), nil); err != nil {
		t.Errorf("rescuer finish: %v", err)
	}
}

func TestHeartbeatExtendsLease(t *testing.T) {
	db, store, ids := setup(t, 1)
	store.Lease = 2 * time.Second
	store.Claim(ctx, ids[0], "w1")
	expireLease(t, db, ids[0])

	if err := store.Heartbeat(ctx, ids[0], "w1"); err != nil {
		t.Fatal(err)
	}
	if requeued, _, _ := store.ReclaimExpired(ctx); requeued != 0 {
		t.Fatal("heartbeat did not extend the lease")
	}
}

func TestJobFailsAfterMaxAttempts(t *testing.T) {
	db, store, ids := setup(t, 1)
	store.MaxAttempts = 3

	for attempt := 1; attempt <= 3; attempt++ {
		if _, got, ok, _ := store.Claim(ctx, ids[0], "w"); !ok || got != attempt {
			t.Fatalf("attempt %d: ok=%v got=%d", attempt, ok, got)
		}
		expireLease(t, db, ids[0])
		store.ReclaimExpired(ctx)
	}

	var st, msg string
	db.QueryRow(ctx, `SELECT status, error_message FROM deployment_jobs WHERE id=$1`, ids[0]).Scan(&st, &msg)
	if st != "failed" || msg == "" {
		t.Fatalf("status=%s message=%q", st, msg)
	}
}

// Rows left running by a pre-lease version of the worker have a NULL lease.
func TestLegacyRunningJobIsReclaimed(t *testing.T) {
	db, store, ids := setup(t, 1)
	db.Exec(ctx, `UPDATE deployment_jobs SET status='running', attempts=1 WHERE id=$1`, ids[0])

	if requeued, _, _ := store.ReclaimExpired(ctx); requeued != 1 {
		t.Fatal("legacy running job not reclaimed")
	}
}
