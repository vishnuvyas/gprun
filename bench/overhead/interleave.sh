#!/bin/sh
# usage: interleave.sh [rounds]  -- runs L0 L1 L2b L2a per round, each under its own GPU-lock hold; logs in logs/
cd "$(dirname "$0")"
rounds=${1:-3}
r=1
while [ $r -le $rounds ]; do
  for l in L0 L1 L2b L2a; do
    OVH_DEPTH=4 OVH_LOSS_STRIDE=50 ./run.sh $l 200 > logs/r${r}_$l.txt 2>&1
  done
  r=$((r+1))
done
echo ALLDONE > logs/done
