"""API load test: seed data, then hit each endpoint at increasing concurrency."""
import json, subprocess, sys
import lp
from lp import req, psql

LG = f"{lp.S}/bin/loadgen"


def run(name, method, path, conc, dur="10s", body="", auth=True):
    cmd = [LG, "-name", name, "-m", method, "-u", lp.API + path, "-c", str(conc), "-d", dur]
    if body:
        cmd += ["-b", body]
    if auth:
        cmd += ["-t", lp.TOKEN]
    r = subprocess.run(cmd, capture_output=True, text=True)
    print(r.stdout.strip(), flush=True)


lp.start_api()
try:
    lp.reset()
    # seed: 100 apps, one with 50 releases, 200 deployment jobs (no workers -> stay pending)
    apps = [req("POST", "/applications", {"name": f"seed-{i}"})[1] for i in range(100)]
    app = apps[0]
    rels = [req("POST", f"/applications/{app['id']}/releases", {"image_ref": "nginx:alpine"})[1] for _ in range(50)]
    jobs = [req("POST", f"/releases/{rels[0]['id']}/deployments", {})[1] for _ in range(200)]
    conc_levels = [int(c) for c in sys.argv[1:]] or [1, 10, 50, 100, 200]
    for c in conc_levels:
        run("GET /health", "GET", "/health", c, auth=False)
        run("GET /applications (100 rows)", "GET", "/applications", c, auth=False)
        run("GET /applications/{id}", "GET", f"/applications/{app['id']}", c, auth=False)
        run("GET /applications/{id}/releases (50 rows)", "GET", f"/applications/{app['id']}/releases", c, auth=False)
        run("GET /deployments/{id}", "GET", f"/deployments/{jobs[0]['id']}", c, auth=False)
        run("POST /applications", "POST", "/applications", c, body='{"name":"lg-%s-{n}"}' % c)
        run("POST releases (same app, row lock)", "POST", f"/applications/{app['id']}/releases", c, body='{"image_ref":"nginx:alpine"}')
        run("POST deployments (PG insert + XADD)", "POST", f"/releases/{rels[0]['id']}/deployments", c, body='{}')
        run("POST /applications bad token (auth reject)", "POST", "/applications", c, body='{"name":"x"}', auth=False)
    print(json.dumps({"rows_after": psql("select (select count(*) from applications),(select count(*) from releases),(select count(*) from deployment_jobs)")}))
    lp.reset()
finally:
    lp.stop_all()
