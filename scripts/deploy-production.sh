#!/usr/bin/env bash
# Trigger one Git-backed Coolify application and verify its deployment.
set -euo pipefail
: "${COOLIFY_URL:?Missing Coolify base URL}"
: "${COOLIFY_RESOURCE_UUID:?Missing resource UUID}"
: "${COOLIFY_TOKEN:?Missing API token}"
: "${EXPECTED_COMMIT:?Missing expected Infra commit}"
if [[ "${SKIP_CORE_READY_CHECK:-false}" != "true" ]]; then
  : "${CORE_READY_URL:?Missing Core readiness URL}"
fi
base=${COOLIFY_URL%/}
[[ $base =~ ^https?://[^/]+$ ]] || { echo 'Invalid Coolify base URL' >&2; exit 1; }
[[ $COOLIFY_RESOURCE_UUID =~ ^[a-zA-Z0-9-]+$ ]] || exit 1
[[ $EXPECTED_COMMIT =~ ^[0-9a-f]{40}$ ]] || exit 1
api() {
  curl --silent --show-error --fail --connect-timeout 10 --max-time 30 \
    -H "Authorization: Bearer $COOLIFY_TOKEN" -H 'Accept: application/json' "$@"
}
# Do not retry POST: an ambiguous response might already have queued a deployment.
response=$(api -X POST "$base/api/v1/deploy?uuid=$COOLIFY_RESOURCE_UUID")
id=$(jq -er --arg resource "$COOLIFY_RESOURCE_UUID" '
  .deployments | select(length == 1) | .[0] |
  select(.resource_uuid == $resource) | .deployment_uuid |
  select(type == "string" and test("^[a-zA-Z0-9-]+$"))' <<< "$response")
printf 'Deployment UUID: %s\n' "$id"
for ((attempt=1; attempt<=120; attempt++)); do
  response=$(api "$base/api/v1/deployments/$id")
  status=$(jq -er '.status' <<< "$response")
  case "$status" in
    finished)
      actual=$(jq -er '.commit' <<< "$response")
      [[ $actual == "$EXPECTED_COMMIT" ]] || {
        echo 'Deployment commit differs from approved Infra revision; inspect Coolify.' >&2; exit 1;
      }
      if [[ "${SKIP_CORE_READY_CHECK:-false}" == "true" ]]; then
        echo 'Deployment finished; expected commit verified.'
        exit 0
      fi
      for ((probe=1; probe<=12; probe++)); do
        if curl --silent --show-error --fail --connect-timeout 5 --max-time 10 \
          "$CORE_READY_URL" | jq -e '.status == "ok"' >/dev/null; then
          echo 'Deployment finished; expected commit and Core readiness verified.'
          exit 0
        fi
        sleep 5
      done
      echo 'Core readiness failed; inspect deployment before rolling back.' >&2
      exit 1
      ;;
    queued|in_progress) sleep 10 ;;
    *) printf 'Deployment stopped or unknown status: %s\n' "$status" >&2; exit 1 ;;
  esac
done
echo 'Deployment polling timed out; deployment may still be running.' >&2
exit 1
