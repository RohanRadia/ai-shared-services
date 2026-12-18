#!/usr/bin/env bash
# Usage: status.sh <draft_id>
exec python3 "$(dirname "$(readlink -f "$0")")/status.py" "$@"
