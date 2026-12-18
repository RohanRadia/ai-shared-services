#!/usr/bin/env bash
# Usage: send-email.sh PAYLOAD.json --words "..." --words-at RFC3339 --position tNNN [--no-wait] [--timings FILE]
exec python3 "$(dirname "$(readlink -f "$0")")/send_email.py" "$@"
