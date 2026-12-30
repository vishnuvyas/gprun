#!/bin/bash
# usage: lock.sh cmd...   (takes GPU lock, runs cmd, always releases)
L=/Users/Vishnu/programs/misc/cambia_analysis/gpurun/bench/.gpu-lock
until mkdir "$L" 2>/dev/null; do sleep 30; done
trap 'rmdir "$L"' EXIT
"$@"
