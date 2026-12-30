#!/bin/bash
# Full 1000-step runs for every reported variant. Run as: ./lock.sh ./run_final.sh   (holds GPU lock ~20 min)
cd "$(dirname "$0")"
PY=../.venv/bin/python
run() { n=$1; shift; $PY train.py "$@" --out res_$n.json > log_$n.txt 2>&1; }
run fp32_async        --dtype fp32 --async
run fp32_gelu         --dtype fp32 --async --kernels gelu
run fp32_gelu_ce      --dtype fp32 --async --kernels gelu,ce
run bf16              --dtype bf16 --async
run bf16_gelu         --dtype bf16 --async --kernels gelu
run bf16_gelu_ce      --dtype bf16 --async --kernels gelu,ce
run fp16_gelu_ce      --dtype fp16 --async --kernels gelu,ce
