#!/bin/bash
# context-update: install the release named in instance metadata.
#
#   context-release = "version=<V> sha256=<64 hex>"   (written by the release job)
#   release-repo    = "projects/P/locations/L/repositories/R"  (Terraform)
#
# The artefact is downloaded with the VM's own identity (artifactregistry.reader
# on that one repository), its SHA-256 is verified BEFORE anything is switched,
# and only then does /opt/context/current move and the units restart. A failed
# check leaves the running version in place. Rollback is a metadata change to
# an earlier version. The newest three versions are kept (current + previous two).
#
# Nothing here is a secret. The access token is held in a shell variable and
# passed to curl on stdin, never on a command line, in a file, or in a log.
#
# The functions can be sourced and overridden: the test in internal/fit runs
# apply_release with fetch_artifact and restart_units replaced.
set -euo pipefail

ROOT=/opt/context
KEEP=3
FAIL_BACKOFF_MIN=30
VERSION=""
SHA=""

log() { echo "$*" >&2; }

meta() {
  curl -fsS --max-time 5 -H "Metadata-Flavor: Google" \
    "http://metadata.google.internal/computeMetadata/v1/$1"
}

# read_release sets VERSION and SHA. Returns 3 when nothing is published, 1
# when the metadata is malformed.
read_release() {
  local raw
  raw=$(meta instance/attributes/context-release 2>/dev/null) || raw=""
  raw=${raw//[[:space:]]/ }
  if [[ -z "${raw// /}" || "${raw// /}" == none ]]; then
    log "release_none"
    return 3
  fi
  VERSION=$(sed -n 's/.*\bversion=\([^[:space:]]*\).*/\1/p' <<<"$raw")
  SHA=$(sed -n 's/.*\bsha256=\([^[:space:]]*\).*/\1/p' <<<"$raw")
  if [[ ! "$VERSION" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ || ! "$SHA" =~ ^[0-9a-f]{64}$ ]]; then
    log "release_metadata_invalid"
    return 1
  fi
}

fetch_artifact() { # fetch_artifact VERSION DEST
  local version=$1 dest=$2 repo token url
  repo=$(meta instance/attributes/release-repo) || return 1
  [[ "$repo" =~ ^projects/[a-z][a-z0-9-]{4,60}/locations/[a-z0-9-]+/repositories/[a-z0-9-]+$ ]] || return 1
  token=$(meta instance/service-accounts/default/token | sed -n 's/.*"access_token" *: *"\([^"]*\)".*/\1/p')
  [[ -n "$token" ]] || return 1
  url="https://artifactregistry.googleapis.com/download/v1/${repo}/files/context:${version}:context-${version}-linux-amd64:download?alt=media"
  printf 'header = "Authorization: Bearer %s"\n' "$token" |
    curl -fsS --max-time 150 --max-filesize 268435456 -K - -o "$dest" "$url"
}

restart_units() {
  systemctl restart context-worker.service
}

units_active() {
  systemctl is-active --quiet context-worker.service
}

sha_ok() { # sha_ok FILE WANT
  [[ -f "$1" ]] && [[ "$(sha256sum "$1" | awk '{print $1}')" == "$2" ]]
}

prune() {
  local cur n=0 d
  cur=$(basename "$(readlink "$ROOT/current")")
  # newest activation first; touch at activation keeps this in order
  while IFS= read -r d; do
    d=$(basename "$d")
    [[ "$d" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ && "$d" != current ]] || continue
    n=$((n + 1))
    if (( n > KEEP )) && [[ "$d" != "$cur" ]]; then
      log "release_pruned version=$d"
      rm -rf -- "${ROOT:?}/$d"
    fi
  done < <(ls -1dt "$ROOT"/*/ 2>/dev/null || true)
}

apply_release() {
  read_release || return $?
  local dir="$ROOT/$VERSION" cur="" tmp failed
  [[ -L "$ROOT/current" ]] && cur=$(basename "$(readlink "$ROOT/current")")

  if [[ "$cur" == "$VERSION" ]] && sha_ok "$dir/context" "$SHA"; then
    return 0
  fi

  if ! sha_ok "$dir/context" "$SHA"; then
    failed="$ROOT/.failed-$VERSION-${SHA:0:12}"
    if [[ -n "$(find "$failed" -mmin "-$FAIL_BACKOFF_MIN" 2>/dev/null)" ]]; then
      log "release_verify_failed version=$VERSION (backing off)"
      return 1
    fi
    tmp=$(mktemp -d "$ROOT/.incoming.XXXXXX")
    if ! fetch_artifact "$VERSION" "$tmp/context"; then
      rm -rf -- "$tmp"; : > "$failed"
      log "release_fetch_failed version=$VERSION"
      return 1
    fi
    if ! sha_ok "$tmp/context" "$SHA"; then
      rm -rf -- "$tmp"; : > "$failed"
      log "release_verify_failed version=$VERSION"
      return 1
    fi
    printf '%s  context\n' "$SHA" > "$tmp/context.sha256"
    chmod 0755 "$tmp" "$tmp/context"
    rm -rf -- "$dir"
    mv -T -- "$tmp" "$dir"
    rm -f -- "$failed"
  fi

  touch "$dir"
  ln -sfn "$VERSION" "$ROOT/current.new"
  mv -T -- "$ROOT/current.new" "$ROOT/current"
  log "release_switched version=$VERSION from=${cur:-none}"
  restart_units
  prune
  if ! units_active; then
    log "release_units_not_active version=$VERSION"
    return 1
  fi
}

main() {
  install -d -m 0755 "$ROOT"
  find "$ROOT" -maxdepth 1 -name '.incoming.*' -mmin +10 -exec rm -rf -- {} + 2>/dev/null || true
  local rc=0
  apply_release || rc=$?
  exit "$rc"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
