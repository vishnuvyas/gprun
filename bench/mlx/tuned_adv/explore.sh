#!/bin/bash
# usage: explore.sh "args" ... ; runs each 150-step config under one lock hold
cd "$(dirname "$0")"
for cfg in "$@"; do
  echo "== $cfg"
  ../.venv/bin/python train.py --steps 150 $cfg 2>&1 | grep -E '"(ms_per_step|tokens_per_s|peak_mem_gb)"|Error|error|^step 100 |^step 149'
done
