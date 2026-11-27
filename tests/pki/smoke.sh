#!/usr/bin/env bash
# Real Smallstep acceptance smoke test. Uses isolated temporary PKI, never repo state.
set -euo pipefail
umask 077
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf -- "$TMP"' EXIT
cp -R "$ROOT/pki" "$TMP/"
openssl rand -hex 32 > "$TMP/root.pass"
for topology in single dual three; do
    args=(--topology "$topology" --password-file "$TMP/root.pass")
    bash "$TMP/pki/provision.sh" "${args[@]}"
    bash "$TMP/pki/validate.sh" "${args[@]}"
    output="$TMP/generated/pki"; [[ $topology == single ]] || output+="-$topology"
    before=$(find "$output" -type f -print0 | sort -z | xargs -0 sha256sum)
    bash "$TMP/pki/provision.sh" "${args[@]}"
    after=$(find "$output" -type f -print0 | sort -z | xargs -0 sha256sum)
    [[ $before == "$after" ]] || { echo 'FAIL: repeat provision changed material'; exit 1; }
    if [[ $topology != single ]]; then
        if openssl verify -trusted "$output/ca/client/root.crt" "$output/fleet/server.crt" >/dev/null 2>&1; then
            echo 'FAIL: client CA accepted for server'; exit 1
        fi
    fi
    if [[ $topology == three ]]; then
        if openssl verify -trusted "$output/ca/fleet/root.crt" "$output/ingress/server.crt" >/dev/null 2>&1; then
            echo 'FAIL: Fleet CA accepted for Ingress'; exit 1
        fi
    fi
    echo "PASS: $topology real issuance and idempotency"
done
