"""Launchpad benchmark / fault-injection harness (stdlib only)."""
import json, os, subprocess, sys, time, threading, urllib.request, urllib.error, statistics, signal
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime

S = os.path.dirname(os.path.abspath(__file__))
API = "http://127.0.0.1:8081"
TOKEN = "bench-token-0123456789abcdef"
ENV = dict(os.environ,
           DATABASE_URL="postgres://launchpad:launchpad_dev@localhost:5432/launchpad_bench?sslmode=disable",
           REDIS_ADDR="localhost:6380",
           LAUNCHPAD_DEPLOY_TOKEN=TOKEN, LAUNCHPAD_JOB_LEASE="10s")
if not ENV.get("DOCKER_HOST"):
    ENV["DOCKER_HOST"] = subprocess.run(["docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"],
                                        capture_output=True, text=True).stdout.strip() or "unix:///var/run/docker.sock"
procs = {"api": None, "workers": []}


def sh(cmd, check=False):
    r = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    if check and r.returncode:
        raise RuntimeError(r.stderr)
    return r.stdout.strip()


def psql(q):
    return sh(f"docker exec launchpad-postgres psql -U launchpad -d launchpad_bench -At -c {json.dumps(q)}")


def redis(cmd):
    return sh(f"docker exec lp-bench-redis redis-cli {cmd}")


def req(method, path, body=None, auth=True, timeout=30):
    data = json.dumps(body).encode() if body is not None else None
    r = urllib.request.Request(API + path, data=data, method=method)
    if auth:
        r.add_header("Authorization", "Bearer " + TOKEN)
    if data:
        r.add_header("Content-Type", "application/json")
    t = time.perf_counter()
    try:
        with urllib.request.urlopen(r, timeout=timeout) as resp:
            out = resp.read()
            return resp.status, (json.loads(out) if out.strip() else None), time.perf_counter() - t
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode().strip(), time.perf_counter() - t


def start_api():
    os.makedirs(f"{S}/logs", exist_ok=True)
    log = open(f"{S}/logs/api.log", "a")
    procs["api"] = subprocess.Popen([f"{S}/bin/api"], env=ENV, stdout=log, stderr=log)
    for _ in range(100):
        try:
            if req("GET", "/health", auth=False)[0] == 200:
                return
        except Exception:
            pass
        time.sleep(0.1)
    raise RuntimeError("api did not start")


def start_workers(n):
    for i in range(n):
        log = open(f"{S}/logs/worker-{len(procs['workers'])}.log", "a")
        procs["workers"].append(subprocess.Popen([os.environ.get("WORKER_BIN", f"{S}/bin/worker")], env=ENV, stdout=log, stderr=log))


def stop_workers(sig=signal.SIGTERM):
    for p in procs["workers"]:
        if p.poll() is None:
            p.send_signal(sig)
    for p in procs["workers"]:
        try:
            p.wait(10)
        except subprocess.TimeoutExpired:
            p.kill()
    procs["workers"] = []


def stop_all():
    stop_workers()
    if procs["api"]:
        procs["api"].terminate(); procs["api"].wait()


def reset():
    """Remove containers belonging to bench jobs, wipe bench tables + stream."""
    jobs = set(psql("select id from deployment_jobs").split())
    cids = [c for v in containers_for(jobs).values() for c, _ in v] if jobs else []
    for i in range(0, len(cids), 50):
        sh("docker rm -f " + " ".join(cids[i:i + 50]))
    psql("truncate deployment_jobs, releases, applications cascade")
    redis("DEL launchpad:deployments")


def containers_for(job_ids):
    """job_id -> list of (container id, state) for every container labelled with that job."""
    out = sh("docker ps -a --filter label=launchpad.managed=true --format '{{.ID}} {{.State}} {{.Label \"launchpad.job_id\"}}'")
    m = {}
    for line in out.splitlines():
        parts = line.split()
        if len(parts) == 3 and parts[2] in job_ids:
            m.setdefault(parts[2], []).append((parts[0], parts[1]))
    return m


def reachable(job_id, timeout=3):
    r = urllib.request.Request("http://127.0.0.1:8000/")
    r.add_header("Host", f"deploy-{job_id}.localhost")
    try:
        with urllib.request.urlopen(r, timeout=timeout) as resp:
            return resp.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception:
        return 0


def make_release(name, image="nginx:alpine", port=80):
    s, app, _ = req("POST", "/applications", {"name": name})
    assert s == 201, (s, app)
    s, rel, _ = req("POST", f"/applications/{app['id']}/releases", {"image_ref": image, "container_port": port})
    assert s == 201, (s, rel)
    return app, rel


def submit(release_id):
    s, job, lat = req("POST", f"/releases/{release_id}/deployments", {})
    return s, job, lat


def job_rows(ids):
    q = ("select id, status, extract(epoch from created_at), extract(epoch from updated_at), coalesce(error_message,'') "
         "from deployment_jobs where id in (" + ",".join(f"'{i}'" for i in ids) + ")")
    rows = {}
    for line in psql(q).splitlines():
        i, st, c, u, err = line.split("|", 4)
        rows[i] = dict(status=st, created=float(c), updated=float(u), error=err)
    return rows


def wait_terminal(ids, timeout=600, poll=0.5):
    t0 = time.time()
    while time.time() - t0 < timeout:
        rows = job_rows(ids)
        if all(r["status"] in ("succeeded", "failed") for r in rows.values()) and len(rows) == len(ids):
            return rows, True
        time.sleep(poll)
    return job_rows(ids), False


def pct(xs, p):
    if not xs:
        return None
    xs = sorted(xs)
    k = (len(xs) - 1) * p / 100
    f = int(k); c = min(f + 1, len(xs) - 1)
    return xs[f] + (xs[c] - xs[f]) * (k - f)


def deploy_run(n_jobs, n_workers, label, concurrency=None, image="nginx:alpine", port=80, check_http=True):
    reset()
    start_workers(n_workers)
    time.sleep(1.5)  # workers connect + create group
    app, rel = make_release(f"bench-{label}-{int(time.time()*1000)}", image, port)
    t_submit = time.time()
    with ThreadPoolExecutor(concurrency or n_jobs) as ex:
        results = list(ex.map(lambda _: submit(rel["id"]), range(n_jobs)))
    submit_wall = time.time() - t_submit
    ok = [j for s, j, _ in results if s == 201]
    ids = [j["id"] for j in ok]
    rows, done = wait_terminal(ids)
    t_done = time.time()
    stop_workers()
    succ = [r for r in rows.values() if r["status"] == "succeeded"]
    fail = [r for r in rows.values() if r["status"] == "failed"]
    lat = [r["updated"] - r["created"] for r in succ]
    makespan = max(r["updated"] for r in rows.values()) - min(r["created"] for r in rows.values())
    cmap = containers_for(set(ids))
    dups = sum(1 for v in cmap.values() if len(v) > 1)
    running = sum(1 for v in cmap.values() for c in v if c[1] == "running")
    http_ok = None
    if check_http and succ:
        time.sleep(2)  # traefik provider refresh
        succ_ids = [i for i, r in rows.items() if r["status"] == "succeeded"]
        with ThreadPoolExecutor(32) as ex:
            codes = list(ex.map(reachable, succ_ids))
        http_ok = sum(1 for c in codes if c == 200)
    res = dict(label=label, jobs=n_jobs, workers=n_workers, accepted=len(ok),
               submit_p50_ms=round(pct([l for *_, l in results], 50) * 1000, 1),
               submit_p95_ms=round(pct([l for *_, l in results], 95) * 1000, 1),
               submit_wall_s=round(submit_wall, 2),
               succeeded=len(succ), failed=len(fail), all_terminal=done,
               makespan_s=round(makespan, 2), per_min=round(len(succ) / makespan * 60, 1),
               lat_p50_s=round(pct(lat, 50), 2) if lat else None, lat_p95_s=round(pct(lat, 95), 2) if lat else None,
               lat_max_s=round(max(lat), 2) if lat else None,
               containers=sum(len(v) for v in cmap.values()), running_containers=running,
               jobs_with_dup_containers=dups, http_200=http_ok,
               errors=sorted(set(r["error"][:120] for r in fail)))
    print(json.dumps(res), flush=True)
    return res


if __name__ == "__main__":
    start_api()
    try:
        mode = sys.argv[1]
        if mode == "deploy":
            # deploy <jobs> <workers> [label] [repeat]
            n, w = int(sys.argv[2]), int(sys.argv[3])
            label = sys.argv[4] if len(sys.argv) > 4 else f"{n}x{w}"
            for r in range(int(sys.argv[5]) if len(sys.argv) > 5 else 1):
                deploy_run(n, w, f"{label}-r{r}")
        reset()
    finally:
        stop_all()
