#!/bin/bash
# usage: run.sh <flags...> ; 150-step lock-protected exploration run
cd /Users/Vishnu/programs/misc/cambia_analysis/gpurun/bench/mlx
echo "== $*"; ./tuned_stock/locked.sh .venv/bin/python tuned_stock/train.py --steps ${STEPS:-150} --data ../data "$@" 2>&1 | grep -E "RESULT|rror|Trace"
