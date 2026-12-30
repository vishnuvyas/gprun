#!/bin/sh
# usage: gpulock.sh <cmd...> -- take the shared GPU lock (bench/.gpu-lock of the main checkout), retry every 30 s,
# run the command, release the lock (also on interrupt). Never leaves the lock held.
lock=${GPU_LOCK:-/Users/Vishnu/programs/misc/cambia_analysis/gpurun/bench/.gpu-lock}
until mkdir "$lock" 2>/dev/null; do echo "gpu lock held, waiting 30 s..." >&2; sleep 30; done
trap 'rmdir "$lock" 2>/dev/null' EXIT INT TERM
"$@"
