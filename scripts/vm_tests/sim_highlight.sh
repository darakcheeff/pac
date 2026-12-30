#!/usr/bin/env bash
# Simulates log output with ERROR/WARN/OK/IPv4 plus an alt-screen TUI block (vim/htop/agy).
set -euo pipefail

echo "2026-12-30 ERROR database unreachable at 192.168.10.55"
echo "2026-12-30 WARN high load on 10.20.30.40"
echo "2026-12-30 OK service ready"

# Enter alt-screen (like vim/htop/agy): output inside MUST NOT be altered by regex highlighter
printf '\033[?1049h'
printf 'TUI_RAW_ERROR_10.0.0.1_UNTOUCHED\n'
printf '\033[?1049l'

echo "2026-12-30 ERROR after leaving alt-screen"
