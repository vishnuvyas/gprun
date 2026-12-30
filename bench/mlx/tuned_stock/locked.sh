#!/bin/bash
# usage: locked.sh cmd... ; holds GPU lock only for the command
L=/Users/Vishnu/programs/misc/cambia_analysis/gpurun/bench/.gpu-lock
until mkdir "$L" 2>/dev/null; do sleep 30; done
trap 'rmdir "$L"' EXIT
"$@"
