#!/bin/sh
# usage: locked.sh <cmd...>  -- take the shared GPU lock (retry every 30 s), run, release.
lock=$(cd "$(dirname "$0")/.." && pwd)/.gpu-lock
until mkdir "$lock" 2>/dev/null; do echo "gpu lock held, waiting..." >&2; sleep 30; done
trap 'rmdir "$lock"' EXIT INT TERM
"$@"
