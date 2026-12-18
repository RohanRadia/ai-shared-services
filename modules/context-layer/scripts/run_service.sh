#!/usr/bin/env bash
# Helpers for reading a Cloud Run service description.
# gcloud's JSON nests the container under spec.template.spec, not spec.template.
# shellcheck shell=bash

# parse_run_service reads one service JSON document on stdin.
# Line 1 is the image from spec.template.spec.containers[0].
# Line 2 is "yes" when that container's env references database-url-mcp.
parse_run_service() {
  python3 -c '
import json, sys
doc = json.load(sys.stdin)
spec = doc.get("spec") or {}
template = spec.get("template") or {}
nested = template.get("spec") or {}
containers = nested.get("containers") or []
image = ""
env = []
if containers:
    image = containers[0].get("image") or ""
    env = containers[0].get("env") or []

def refs(value):
    if isinstance(value, dict):
        for key, item in value.items():
            if key in ("secret", "name") and item == "database-url-mcp":
                return True
            if refs(item):
                return True
        return False
    if isinstance(value, list):
        return any(refs(item) for item in value)
    return False

print(image)
print("yes" if refs(env) else "no")
'
}

# decide_cutover prints phase1, steady, or empty-image.
# exists is yes/no, has_mcp is yes/no.
decide_cutover() {
  local exists="$1"
  local image="$2"
  local has_mcp="$3"
  if [[ "${exists}" == "yes" && -z "${image}" ]]; then
    echo "empty-image"
    return
  fi
  if [[ "${has_mcp}" == "yes" ]]; then
    echo "steady"
    return
  fi
  echo "phase1"
}
