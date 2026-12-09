import subprocess, lp
from lp import req, psql
lp.start_api()
try:
    for rows in (100, 1000, 10000):
        lp.reset()
        psql(f"insert into applications (id,name) select gen_random_uuid(), 'a'||g from generate_series(1,{rows}) g")
        for c in (1, 10, 50, 100):
            r = subprocess.run([f"{lp.S}/bin/loadgen","-name",f"GET /applications ({rows} rows)","-u",lp.API+"/applications","-c",str(c),"-d","8s"],capture_output=True,text=True)
            print(r.stdout.strip(), flush=True)
    lp.reset()
finally:
    lp.stop_all()
