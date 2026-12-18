#!/usr/bin/env bash
# Usage: cancel.sh <draft_id> [reason]
exec python3 "$(dirname "$(readlink -f "$0")")/cancel.py" "$@"
