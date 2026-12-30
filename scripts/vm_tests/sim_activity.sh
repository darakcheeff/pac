#!/usr/bin/env bash
# Simulates noisy output followed by silence, plus OSC 133;D command completion events.
set -euo pipefail

mode="${1:-all}"

if [[ "$mode" == "silence" || "$mode" == "all" ]]; then
  for i in 1 2 3 4 5; do
    echo "SIM_LOG_LINE_$i $(date +%H:%M:%S)"
    sleep 0.4
  done
  echo "SIM_NOISE_DONE"
fi

if [[ "$mode" == "osc133_ok" || "$mode" == "all" ]]; then
  printf '\033]133;D;0\007'
  echo "SIM_OSC133_OK_SENT"
fi

if [[ "$mode" == "osc133_fail" || "$mode" == "all" ]]; then
  printf '\033]133;D;127\007'
  echo "SIM_OSC133_FAIL_SENT"
fi
