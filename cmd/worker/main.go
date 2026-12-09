package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moby/moby/client"
	"github.com/redis/go-redis/v9"

	"launchpad/internal/deployment"
	"launchpad/internal/jobs"
	dockerruntime "launchpad/internal/runtime/docker"
)

const (
	streamName = "launchpad:deployments"
	groupName  = "launchpad-workers"
)

type Worker struct {
	jobs     *jobs.Store
	queue    *redis.Client
	executor *deployment.Executor
	consumer string
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer stop()

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return fmt.Errorf("DATABASE_URL is not set")
	}

	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := db.Ping(ctx); err != nil {
		return fmt.Errorf("PostgreSQL: %w", err)
	}

	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}

	queue := redis.NewClient(&redis.Options{
		Addr: redisAddr,
	})
	defer queue.Close()

	dockerClient, err := client.New(client.FromEnv)
	if err != nil {
		return err
	}
	defer dockerClient.Close()

	store := jobs.NewStore(db)
	if v := os.Getenv("LAUNCHPAD_JOB_LEASE"); v != "" {
		lease, err := time.ParseDuration(v)
		if err != nil || lease < time.Second {
			return fmt.Errorf("invalid LAUNCHPAD_JOB_LEASE %q", v)
		}
		store.Lease = lease
	}

	worker := &Worker{
		jobs:     store,
		queue:    queue,
		executor: deployment.NewExecutor(dockerruntime.New(dockerClient)),
		consumer: uuid.NewString(),
	}

	worker.ensureGroup(ctx)

	log.Printf("Launchpad deployment worker %s started (lease %s)",
		worker.consumer, store.Lease)

	return worker.loop(ctx)
}

func (w *Worker) ensureGroup(ctx context.Context) {
	err := w.queue.XGroupCreateMkStream(
		ctx, streamName, groupName, "0",
	).Err()

	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		log.Printf("Redis group setup: %v", err)
	}
}

func (w *Worker) loop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}

		// PostgreSQL is the source of truth: recover abandoned and
		// un-notified jobs on every pass, whether or not Redis works.
		w.reconcile(ctx)

		streams, err := w.queue.XReadGroup(
			ctx,
			&redis.XReadGroupArgs{
				Group:    groupName,
				Consumer: w.consumer,
				Streams:  []string{streamName, ">"},
				Count:    10,
				Block:    2 * time.Second,
			},
		).Result()

		if errors.Is(err, redis.Nil) {
			continue
		}

		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			log.Printf("Redis read: %v", err)

			// Redis restarted without its data: the group is gone.
			if strings.Contains(err.Error(), "NOGROUP") {
				w.ensureGroup(ctx)
			}

			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
			continue
		}

		for _, stream := range streams {
			for _, message := range stream.Messages {
				jobID, ok := message.Values["job_id"].(string)

				if !ok {
					log.Printf("invalid message: %s", message.ID)
					// Skip poison messages.
					_ = w.ack(ctx, message.ID)
					continue
				}

				if err := w.process(ctx, jobID); err != nil {
					log.Printf("process job %s: %v", jobID, err)
					// Leave unacknowledged; the PostgreSQL scan retries.
					continue
				}

				if err := w.ack(ctx, message.ID); err != nil {
					log.Printf("ack message: %v", err)
				}
			}
		}
	}
}

func (w *Worker) ack(ctx context.Context, messageID string) error {
	return w.queue.XAck(
		ctx,
		streamName,
		groupName,
		messageID,
	).Err()
}

func (w *Worker) reconcile(ctx context.Context) {
	requeued, failed, err := w.jobs.ReclaimExpired(ctx)
	if err != nil {
		log.Printf("reclaim expired jobs: %v", err)
	} else if requeued+failed > 0 {
		log.Printf("reclaimed expired jobs: %d requeued, %d failed",
			requeued, failed)
	}

	ids, err := w.jobs.PendingIDs(ctx, 20)
	if err != nil {
		log.Printf("scan pending jobs: %v", err)
		return
	}

	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := w.process(ctx, id); err != nil {
			log.Printf("reconcile job %s: %v", id, err)
		}
	}
}

func (w *Worker) process(ctx context.Context, jobID string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	req, attempt, ok, err := w.jobs.Claim(ctx, jobID, w.consumer)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	req.HostPort = 0
	req.NetworkName = "launchpad-proxy"
	req.Hostname = "deploy-" + req.JobID + ".localhost"

	log.Printf("Deploying job %s (attempt %d), image %s",
		jobID, attempt, req.ImageRef)

	// A shutdown signal must not abort a deployment halfway: finish the
	// job in hand (bounded by the timeout), then exit.
	deployCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), 2*time.Minute,
	)
	defer cancel()

	stopHeartbeat := w.heartbeat(deployCtx, cancel, jobID)
	instance, deployErr := w.executor.Execute(deployCtx, req)
	leaseLost := stopHeartbeat()

	if leaseLost {
		log.Printf("job %s: lease lost; leaving it to its new owner", jobID)
		return nil
	}

	status := jobs.StatusSucceeded
	var errorMessage *string
	var containerID *string

	if instance.ID != "" {
		containerID = &instance.ID
	}

	if deployErr != nil {
		status = jobs.StatusFailed
		message := deployErr.Error()
		errorMessage = &message
		log.Printf("Deployment %s failed: %v", jobID, deployErr)
	}

	finishCtx, finishCancel := context.WithTimeout(
		context.Background(), 5*time.Second,
	)
	defer finishCancel()

	err = w.jobs.Finish(finishCtx, jobID, w.consumer, status,
		containerID, errorMessage)
	if errors.Is(err, jobs.ErrLeaseLost) {
		log.Printf("job %s: lease lost before finish", jobID)
		return nil
	}
	if err != nil {
		return err
	}

	log.Printf("Job %s finished: %s", jobID, status)

	return nil
}

// heartbeat renews the job's lease until the returned stop function is
// called. If the lease is lost it cancels the deployment. stop reports
// whether the lease was lost.
func (w *Worker) heartbeat(ctx context.Context, cancel context.CancelFunc, jobID string) func() bool {
	done := make(chan struct{})
	var lost atomic.Bool
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(w.jobs.Lease / 3)
		defer ticker.Stop()

		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := w.jobs.Heartbeat(ctx, jobID, w.consumer)
				if errors.Is(err, jobs.ErrLeaseLost) {
					lost.Store(true)
					cancel()
					return
				}
				if err != nil {
					log.Printf("heartbeat job %s: %v", jobID, err)
				}
			}
		}
	}()

	return func() bool {
		close(done)
		wg.Wait()
		return lost.Load()
	}
}
