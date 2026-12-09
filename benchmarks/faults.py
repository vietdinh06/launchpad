import json, random, signal, sys, time, uuid
from concurrent.futures import ThreadPoolExecutor
import lp, os
RECOVERY_WAIT = int(os.environ.get("RECOVERY_WAIT", "90"))
from lp import psql, redis, req, sh, make_release, submit, wait_terminal, job_rows, containers_for, reachable, pct


def out(d):
    print(json.dumps(d), flush=True)


def status_counts(ids):
    rows = job_rows(ids)
    c = {}
    for r in rows.values():
        c[r["status"]] = c.get(r["status"], 0) + 1
    return c, rows


def wait_for(pred, timeout=60, poll=0.05):
    t = time.time()
    while time.time() - t < timeout:
        v = pred()
        if v:
            return v
        time.sleep(poll)
    return None


# ---------- A. worker crash ----------
def crash_trial(sig, n_jobs=10):
    lp.reset()
    lp.start_workers(1)
    victim = lp.procs["workers"][0]
    time.sleep(1)
    _, rel = make_release(f"crash-{uuid.uuid4().hex[:8]}")
    ids = [submit(rel["id"])[1]["id"] for _ in range(n_jobs)]
    # wait for a job to be running, then kill at a random point inside its ~2.3s window
    running = wait_for(lambda: psql("select id from deployment_jobs where status='running' limit 1"), 30)
    time.sleep(random.uniform(0, 2.0))
    in_flight = psql("select id from deployment_jobs where status='running'").split()
    t_kill = time.time()
    victim.send_signal(sig)
    victim.wait(15)
    lp.procs["workers"] = []
    after_kill_containers = containers_for(set(in_flight))
    post_kill_status, _ = status_counts(in_flight)
    # replacement worker; wait for every job, including the in-flight one
    lp.start_workers(1)
    rows, done = wait_terminal(ids, timeout=RECOVERY_WAIT)
    lp.stop_workers()
    others = [i for i in ids if i not in in_flight]
    recov = [rows[i]["updated"] - t_kill for i in in_flight if rows[i]["status"] in ("succeeded", "failed")]
    final_counts, final_rows = status_counts(ids)
    cmap = containers_for(set(ids))
    orphans = [i for i in ids if final_rows[i]["status"] != "succeeded" and any(s == "running" for _, s in cmap.get(i, []))]
    stuck = [i for i in ids if final_rows[i]["status"] in ("running", "pending")]
    return dict(signal=sig.name, in_flight_at_kill=len(in_flight), in_flight_status_after_kill=post_kill_status,
                in_flight_container_existed=sum(1 for i in in_flight if i in after_kill_containers),
                in_flight_succeeded=sum(1 for i in in_flight if final_rows[i]["status"] == "succeeded"),
                in_flight_recovery_s=[round(x, 1) for x in recov],
                other_jobs=len(others), other_jobs_completed=sum(1 for i in others if final_rows[i]["status"] == "succeeded"),
                final=final_counts, stuck_jobs=len(stuck), orphan_running_containers=len(orphans),
                dup_containers=sum(1 for v in cmap.values() if len(v) > 1),
                in_flight_errors=[final_rows[i]["error"][:80] for i in in_flight])


def crash(trials):
    for sig in (signal.SIGKILL, signal.SIGTERM):
        agg = dict(trials=0, in_flight=0, in_flight_succeeded=0, stuck=0, orphans=0, recovered_others=0, others=0, dups=0, drain=[])
        for t in range(trials):
            r = crash_trial(sig)
            out(dict(test="crash_trial", **r))
            agg["trials"] += 1; agg["in_flight"] += r["in_flight_at_kill"]; agg["stuck"] += r["stuck_jobs"]
            agg["orphans"] += r["orphan_running_containers"]; agg["others"] += r["other_jobs"]
            agg["recovered_others"] += r["other_jobs_completed"]; agg["dups"] += r["dup_containers"]
            agg["in_flight_succeeded"] += r["in_flight_succeeded"]; agg["drain"] += r["in_flight_recovery_s"]
        agg["recovery_p50_s"] = pct(agg["drain"], 50); agg["recovery_max_s"] = max(agg["drain"]) if agg["drain"] else None; del agg["drain"]
        out(dict(test="crash_summary", signal=sig.name, **agg))


def stuck_forever():
    """Leave a crashed job and watch a healthy worker for 60s: does it ever reclaim it?"""
    r = crash_trial(signal.SIGKILL, n_jobs=2)
    lp.start_workers(2)
    time.sleep(60)
    c = psql("select status, count(*) from deployment_jobs group by 1")
    lp.stop_workers()
    out(dict(test="stuck_after_60s_with_2_healthy_workers", statuses=c))
    # manual retry: flip stuck job back to pending -> does redeploy succeed?
    stuck = psql("select id from deployment_jobs where status='running'").split()
    if stuck:
        psql(f"update deployment_jobs set status='pending' where id='{stuck[0]}'")
        lp.start_workers(1)
        rows, _ = wait_terminal([stuck[0]], 30)
        lp.stop_workers()
        out(dict(test="manual_retry_of_crashed_job", result=rows[stuck[0]]["status"], error=rows[stuck[0]]["error"][:160]))


# ---------- B. redis ----------
def redis_outage(n_jobs=20, workers=2):
    lp.reset()
    lp.start_workers(workers)
    time.sleep(1.5)
    _, rel = make_release(f"redis-{uuid.uuid4().hex[:8]}")
    sh("docker stop lp-bench-redis")
    t0 = time.time()
    with ThreadPoolExecutor(n_jobs) as ex:
        res = list(ex.map(lambda _: submit(rel["id"]), range(n_jobs)))
    codes = {}
    for s, *_ in res: codes[s] = codes.get(s, 0) + 1
    ids = [j["id"] for s, j, _ in res if s == 201]
    rows, done = wait_terminal(ids, timeout=180)
    t_done = max(r["updated"] for r in rows.values()) - t0
    succ = sum(1 for r in rows.values() if r["status"] == "succeeded")
    sh("docker start lp-bench-redis"); time.sleep(2)
    # after restart: new jobs flow again?
    res2 = [submit(rel["id"]) for _ in range(5)]
    ids2 = [j["id"] for s, j, _ in res2 if s == 201]
    rows2, _ = wait_terminal(ids2, 60)
    lp.stop_workers()
    lats = [l for *_, l in res]
    out(dict(test="redis_outage", jobs=n_jobs, workers=workers, api_status_codes=codes,
             submit_p50_ms=round(pct(lats, 50) * 1000), submit_max_ms=round(max(lats) * 1000),
             succeeded_during_outage=succ, all_done=done, time_to_drain_s=round(t_done, 1),
             post_restart_succeeded=sum(1 for r in rows2.values() if r["status"] == "succeeded"), post_restart_jobs=len(ids2)))


def redis_flush(workers=2):
    """Redis loses all data (restart without persistence): consumer group is gone."""
    lp.reset()
    lp.start_workers(workers)
    time.sleep(1.5)
    redis("FLUSHALL")
    _, rel = make_release(f"flush-{uuid.uuid4().hex[:8]}")
    t0 = time.time()
    ids = [submit(rel["id"])[1]["id"] for _ in range(10)]
    rows, done = wait_terminal(ids, 120)
    lp.stop_workers()
    nogroup = int(sh(f"grep -c NOGROUP {lp.S}/logs/worker-*.log | awk -F: '{{s+=$2}} END {{print s}}'") or 0)
    out(dict(test="redis_flushall", jobs=10, succeeded=sum(1 for r in rows.values() if r["status"] == "succeeded"),
             drain_s=round(max(r["updated"] for r in rows.values()) - t0, 1), nogroup_log_lines_total=nogroup))


# ---------- C. duplicate notifications ----------
def dup_notifications(n_jobs, copies, workers=8):
    lp.reset()
    _, rel = make_release(f"dup-{uuid.uuid4().hex[:8]}")
    # workers not running: jobs pile up pending, API XADDs once each
    with ThreadPoolExecutor(min(n_jobs, 32)) as ex:
        ids = [j["id"] for s, j, _ in ex.map(lambda _: submit(rel["id"]), range(n_jobs))]
    # ensure group exists, then add copies-1 extra notifications per job, interleaved
    redis("XGROUP CREATE launchpad:deployments launchpad-workers 0 MKSTREAM")
    pipe = "\n".join(f"XADD launchpad:deployments * job_id {i}" for _ in range(copies - 1) for i in ids)
    with open(f"{lp.S}/dup_cmds.txt", "w") as f:
        f.write(pipe + "\n")
    sh(f"docker exec -i lp-bench-redis redis-cli < {lp.S}/dup_cmds.txt > /dev/null")
    xlen = redis("XLEN launchpad:deployments")
    t0 = time.time()
    lp.start_workers(workers)  # all start simultaneously -> max contention
    rows, done = wait_terminal(ids, 600)
    time.sleep(3)
    pending = redis("XPENDING launchpad:deployments launchpad-workers").splitlines()
    lp.stop_workers()
    cmap = containers_for(set(ids))
    out(dict(test="duplicate_notifications", jobs=n_jobs, notifications_per_job=copies, total_notifications=int(xlen),
             workers=workers, succeeded=sum(1 for r in rows.values() if r["status"] == "succeeded"),
             failed=sum(1 for r in rows.values() if r["status"] == "failed"),
             containers=sum(len(v) for v in cmap.values()), jobs_with_dup_containers=sum(1 for v in cmap.values() if len(v) > 1),
             jobs_with_zero_containers=n_jobs - len(cmap), unacked_messages=pending[0] if pending else None,
             makespan_s=round(max(r["updated"] for r in rows.values()) - t0, 1)))


# ---------- missed notification ----------
def missed_notifications(n=20):
    """Jobs inserted straight into Postgres with NO Redis message; measure pickup latency by an idle worker."""
    lp.reset()
    _, rel = make_release(f"missed-{uuid.uuid4().hex[:8]}")
    lp.start_workers(1)
    time.sleep(2)
    lats = []
    ids = []
    for _ in range(n):
        jid = str(uuid.uuid4())
        t0 = time.time()
        psql(f"insert into deployment_jobs (id, release_id) values ('{jid}', '{rel['id']}')")
        st = wait_for(lambda: psql(f"select status from deployment_jobs where id='{jid}' and status <> 'pending'"), 30, 0.02)
        lats.append(time.time() - t0)
        ids.append(jid)
        wait_terminal([jid], 30)
        time.sleep(random.uniform(0, 2))  # random phase vs worker's 2s block loop
    rows, _ = wait_terminal(ids, 60)
    lp.stop_workers()
    out(dict(test="missed_notification_recovery", jobs=n, recovered=sum(1 for r in rows.values() if r["status"] == "succeeded"),
             pickup_p50_s=round(pct(lats, 50), 2), pickup_p95_s=round(pct(lats, 95), 2), pickup_max_s=round(max(lats), 2)))


# ---------- D. API concurrency correctness ----------
def api_races(n=100):
    lp.reset()
    s, app, _ = req("POST", "/applications", {"name": "race-app"})
    with ThreadPoolExecutor(n) as ex:
        res = list(ex.map(lambda _: req("POST", f"/applications/{app['id']}/releases", {"image_ref": "nginx:alpine"}), range(n)))
    codes = {}
    for s, *_ in res: codes[s] = codes.get(s, 0) + 1
    versions = sorted(b["version"] for s, b, _ in res if s == 201)
    out(dict(test="concurrent_release_versioning", requests=n, status_codes=codes,
             unique_versions=len(set(versions)), contiguous=versions == list(range(1, len(versions) + 1)),
             p50_ms=round(pct([l for *_, l in res], 50) * 1000, 1), p95_ms=round(pct([l for *_, l in res], 95) * 1000, 1)))
    with ThreadPoolExecutor(n) as ex:
        res = list(ex.map(lambda _: req("POST", "/applications", {"name": "same-name"}), range(n)))
    codes = {}
    for s, *_ in res: codes[s] = codes.get(s, 0) + 1
    out(dict(test="concurrent_duplicate_app_name", requests=n, status_codes=codes))


# ---------- E. failure paths & validation ----------
def failure_paths():
    lp.reset()
    lp.start_workers(1)
    time.sleep(1.5)
    cases = [("missing image (not pulled)", "traefik/whoami:v1.10.3", 80),
             ("container exits immediately", "hello-world:latest", 80),
             ("wrong container port", "nginx:alpine", 3000),
             ("healthy control", "nginx:alpine", 80)]
    for name, image, port in cases:
        _, rel = make_release(f"fp-{uuid.uuid4().hex[:8]}", image, port)
        s, job, _ = submit(rel["id"])
        rows, _ = wait_terminal([job["id"]], 60)
        r = rows[job["id"]]
        time.sleep(2)
        http = reachable(job["id"]) if r["status"] == "succeeded" else None
        api = req("GET", f"/deployments/{job['id']}", auth=False)[1]
        out(dict(test="failure_path", case=name, status=r["status"], seconds_to_terminal=round(r["updated"] - r["created"], 2),
                 http_via_proxy=http, error=r["error"][:140], api_url=api.get("url") if isinstance(api, dict) else None))
    lp.stop_workers()
    # validation / auth matrix
    s, app, _ = req("POST", "/applications", {"name": "val-app"})
    checks = [
        ("POST /applications no token", req("POST", "/applications", {"name": "x"}, auth=False)[0], 401),
        ("POST /applications empty name", req("POST", "/applications", {"name": "  "})[0], 400),
        ("POST /applications 64-char name", req("POST", "/applications", {"name": "a" * 64})[0], 400),
        ("POST /applications unknown field", req("POST", "/applications", {"name": "y", "evil": 1})[0], 400),
        ("POST /applications name w/ spaces+emoji", req("POST", "/applications", {"name": "my app 🚀"})[0], "400 expected for DNS-unsafe?"),
        ("POST release port 70000", req("POST", f"/applications/{app['id']}/releases", {"image_ref": "x", "container_port": 70000})[0], 400),
        ("POST release empty image", req("POST", f"/applications/{app['id']}/releases", {"image_ref": ""})[0], 400),
        ("POST release unknown app", req("POST", f"/applications/{uuid.uuid4()}/releases", {"image_ref": "x"})[0], 404),
        ("POST release bad uuid", req("POST", "/applications/not-a-uuid/releases", {"image_ref": "x"})[0], 400),
        ("POST deployment unknown release", req("POST", f"/releases/{uuid.uuid4()}/deployments", {})[0], 404),
        ("POST deployment no token", req("POST", f"/releases/{uuid.uuid4()}/deployments", {}, auth=False)[0], 401),
        ("GET /deployments bad uuid", req("GET", "/deployments/zzz", auth=False)[0], 400),
        ("GET /deployments unknown", req("GET", f"/deployments/{uuid.uuid4()}", auth=False)[0], 404),
        ("GET /applications no token (reads are public)", req("GET", "/applications", auth=False)[0], 200),
    ]
    for name, got, want in checks:
        out(dict(test="api_check", case=name, got=got, expected=want, ok=(got == want) if isinstance(want, int) else None))
    # list releases returns container_port?
    req("POST", f"/applications/{app['id']}/releases", {"image_ref": "nginx:alpine", "container_port": 8080})
    rel = req("GET", f"/applications/{app['id']}/releases", auth=False)[1][0]
    out(dict(test="api_check", case="GET releases echoes container_port=8080", got=rel.get("container_port"), expected=8080,
             ok=rel.get("container_port") == 8080))


if __name__ == "__main__":
    lp.start_api()
    try:
        for t in sys.argv[1:]:
            name, *args = t.split(":")
            globals()[name](*map(int, args))
        lp.reset()
    finally:
        lp.stop_all()
