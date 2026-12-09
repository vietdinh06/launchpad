# Benchmarks and fault injection

Scripts that drive the real API and worker binaries against PostgreSQL, Redis, Docker and Traefik, and measure throughput, recovery and API latency. Python scripts use the standard library only; `loadgen/` is a small Go HTTP load generator.

## Setup

They use an isolated database and Redis so development data is untouched.

```bash
docker compose up -d                       # postgres, redis, traefik (:8000)
docker exec launchpad-postgres psql -U launchpad -d postgres -c "create database launchpad_bench"
for f in ../migrations/*.sql; do docker exec -i launchpad-postgres psql -q -U launchpad -d launchpad_bench < "$f"; done
docker run -d --name lp-bench-redis -p 127.0.0.1:6380:6379 redis:7-alpine redis-server --appendonly yes
docker pull nginx:alpine

mkdir -p bin
go build -o bin/api ../cmd/api
go build -o bin/worker ../cmd/worker
(cd loadgen && go build -o ../bin/loadgen .)
```

The deployed workload is `nginx:alpine` (cached locally). The API listens on `:8081`, so stop any running API first. Workers use `LAUNCHPAD_JOB_LEASE=10s`.

## Running

| Command | What it measures |
| --- | --- |
| `python3 lp.py deploy <jobs> <workers> <label> <repeats>` | Submits all deployments concurrently; reports throughput, queued-to-finished latency, duplicate containers (counted in Docker) and HTTP reachability through Traefik |
| `python3 faults.py crash:5` | Kills a worker mid-deploy with SIGKILL and SIGTERM; checks the interrupted job recovers with no orphaned or duplicate container |
| `python3 faults.py redis_outage redis_flush` | Stops Redis while jobs are submitted / wipes Redis data |
| `python3 faults.py missed_notifications:20` | Jobs inserted with no Redis message; time until a worker picks them up |
| `python3 faults.py dup_notifications:100:10` | 10 notifications per job, 8 workers started at once |
| `python3 faults.py api_races:100 failure_paths` | Concurrent release versioning, duplicate app names, failing deploys, validation |
| `python3 apiload.py 1 10 50 100 200` | Requests/s and latency percentiles per endpoint and concurrency level |
| `python3 listload.py` | `GET /applications` at fixed table sizes |

`runfaults.sh` runs the full fault suite. For the before/after comparison it expects `bin/worker-old` (built from before the lease change) and `bin/worker-new`.

Raw output of the runs summarized below is in `results/`.

## Results (2026-12-08)

Apple M4 (10 cores, 16 GB), Docker 29.8.1 (8 GB VM), PostgreSQL 16, Redis 7, Traefik v3.6. Single machine; image cached. Medians of 3 runs.

### Worker scaling

| Jobs | Workers | Deploys/min | p50 latency | Speedup |
| --- | --- | --- | --- | --- |
| 50 | 1 | 28.2 | — | 1.0× |
| 50 | 2 | 55.5 | — | 2.0× |
| 50 | 4 | 105.8 | — | 3.8× |
| 50 | 8 | 181.3 | — | 6.4× |
| 50 | 16 | 321.7 | 5.7 s | 11.4× |
| 100 | 16 | 303.9 | 9.5 s | 10.8× |
| 200 | 16 | 321.8 | 18.9 s | 11.4× |

1,350 deployments in total: all succeeded, 0 jobs with more than one container, all returned HTTP 200 through Traefik. A single worker is bounded by the executor's fixed 2 s health-check wait (~2.2 s per deploy). Throughput levels off near 320/min at 16 workers.

### Fault injection

| Scenario | Before lease change | After |
| --- | --- | --- |
| Worker SIGKILL mid-deploy | 0/3 recovered, 3 stuck `running`, 3 orphaned containers | 5/5 recovered (~22 s), 0 orphans |
| Worker SIGTERM mid-deploy | 0/3 succeeded (marked failed, container left running) | 5/5 succeeded within 1.9 s |
| Redis stopped while 20 jobs submitted | — | 20/20 deployed via PostgreSQL scan |
| Redis data wiped | 10/10 deployed; consumer group never recreated | 10/10 deployed; group recreated |
| 20 jobs with no Redis message | — | 20/20 picked up, p50 0.98 s, max 2.2 s |
| 1,300 notifications for 160 jobs, 8 workers | — | 160 containers, 0 duplicates, 0 unacknowledged |
| 100 concurrent releases on one app | — | versions 1..100, no gaps or repeats |
| 100 concurrent apps with one name | — | 1 created, 99 × 409 |

### API (10 s per level, 0% errors)

| Endpoint | Concurrency | Requests/s | p95 |
| --- | --- | --- | --- |
| `GET /deployments/{id}` | 50 | 15,254 | 3.8 ms |
| `GET /applications/{id}` | 100 | 15,623 | 7.2 ms |
| `POST /releases/{id}/deployments` | 100 | 7,381 | 16.2 ms |
| `POST /applications` | 100 | 9,556 | 11.9 ms |
| `POST /applications/{id}/releases` (one app) | 100 | 1,327 | 85.0 ms |
| `GET /applications`, 100 rows | 100 | 10,858 | 12.0 ms |
| `GET /applications`, 10,000 rows | 100 | 308 | 365 ms |

### Known gaps found

- A deploy with the wrong container port is marked `succeeded` but serves 502 (health check is "container running", not HTTP).
- Images are never pulled; only locally present images deploy.
- With Redis down, `POST` deployments take ~1.75 s (Redis client retries) instead of ~15 ms.
- `GET /applications` and release listing are unpaginated.
