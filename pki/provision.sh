#!/usr/bin/env bash
set -euo pipefail
umask 077
export LC_ALL=C
PKI_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
source "$PKI_DIR/lib/common.sh"
source "$PKI_DIR/lib/issue.sh"
source "$PKI_DIR/lib/validate.sh"
check_tools provision
parse_options "$@"
if [[ -e $OUTPUT || -L $OUTPUT ]]; then
    [[ -d $OUTPUT && ! -L $OUTPUT ]] || fail 'Unsafe output path'
    validate_tree "$OUTPUT"
    printf 'Existing PKI validated; no changes made.\n'
    exit 0
fi
mkdir -p -- "$(dirname "$OUTPUT")"
[[ ! -L $(dirname "$OUTPUT") ]] || fail 'Unsafe generated directory'
STAGE=$(mktemp -d "$(dirname "$OUTPUT")/.pki-stage.XXXXXXXX")
trap 'rm -rf -- "$STAGE"' EXIT
while IFS= read -r name; do issue_root "$(root_base "$STAGE" "$name")" "$name" "$(jq -r .rootValidityHours <<<"$PLAN")"; done < <(jq -r '.roots[]' <<<"$PLAN")
while IFS= read -r identity; do issue_leaf "$STAGE" "$identity" "$(jq -r .leafValidityHours <<<"$PLAN")"; done < <(jq -c '.identities[]' <<<"$PLAN")
validate_tree "$STAGE"
# GNU mv: never overwrite a concurrent publisher; stage remains if skipped.
mv -T --no-clobber -- "$STAGE" "$OUTPUT"
[[ ! -e $STAGE ]] || fail 'Output already published by another process'
printf 'PKI created: %s\n' "$OUTPUT"
