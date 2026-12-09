#!/bin/bash
cd "$(dirname "$0")"
B=$PWD/bin
# bin/worker-old: worker built from before the lease fix (for the before/after comparison)
echo '{"phase":"OLD worker"}'
WORKER_BIN=$B/worker-old RECOVERY_WAIT=45 python3 faults.py crash:3 redis_flush 2>>faults.err
echo '{"phase":"NEW worker"}'
WORKER_BIN=$B/worker-new RECOVERY_WAIT=90 python3 faults.py crash:5 redis_outage redis_flush missed_notifications:20 dup_notifications:10:5 dup_notifications:50:5 dup_notifications:100:10 api_races:100 failure_paths 2>>faults.err
echo '{"phase":"NEW worker scaling check"}'
for c in "50 1" "50 4" "50 16"; do set -- $c; WORKER_BIN=$B/worker-new python3 lp.py deploy $1 $2 new-${1}x${2} 2 2>>faults.err | grep '^{'; done
echo '{"phase":"done"}'
