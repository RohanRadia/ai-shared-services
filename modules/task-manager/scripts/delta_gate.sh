#!/usr/bin/env bash
# delta_gate.sh - wrapper: fail open. Any crash/timeout of the gate = exit 10 with an unknown marker.
# Usage: delta_gate.sh [--sheet-modified T] | delta_gate.sh --commit [--cursor N] [--sheet-modified T] [--next-due X|none]
#        (--sheet-modified is information only: sheet edits never wake the gate)
#        delta_gate.sh --recheck --cursor N [--fetch] [--tail N] ...   (read-only mid-run re-check, see recheck.py; cursor is required, never 0)
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ " $* " == *" --recheck "* ]]; then
  ARGS=(); for a in "$@"; do [[ "$a" == "--recheck" ]] || ARGS+=("$a"); done
  OUT="$(timeout 90 python3 "$DIR/recheck.py" "${ARGS[@]}")"; RC=$?
  case "$RC" in
    0|2|10) printf '%s\n' "$OUT"; exit "$RC" ;;
    *) echo '{"mode": "recheck", "changed": true, "unknown": true, "error": "recheck crashed or timed out", "note": "fall back to changes_since by hand"}'; exit 10 ;;
  esac
fi
OUT="$(timeout 45 python3 "$DIR/delta_gate.py" "$@")"; RC=$?
case "$RC" in
  0|10) printf '%s\n' "$OUT"; exit "$RC" ;;
  2) printf '%s\n' "$OUT"; exit 2 ;;
  *) if [[ " $* " == *" --commit "* ]]; then echo '{"committed": false, "error": "gate crashed or timed out"}'; exit 2; fi
     echo "{\"changed\": true, \"reasons\": [\"unknown:gate\"], \"unknown\": [{\"source\": \"gate\", \"unknown\": true, \"error\": \"gate process failed or timed out (rc=$RC)\"}]}"; exit 10 ;;
esac
