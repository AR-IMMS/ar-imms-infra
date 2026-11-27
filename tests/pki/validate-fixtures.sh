#!/usr/bin/env bash
# Independent OpenSSL fixture test of Linux validator; NOT a Smallstep issuance test.
set -euo pipefail
umask 077
export LC_ALL=C
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf -- "$TMP"' EXIT
cp -R "$ROOT/pki" "$TMP/"
PKI_DIR="$TMP/pki"
source "$PKI_DIR/lib/common.sh"
printf '%s\n' 'fixture-only-password' > "$TMP/root.pass"
for topology in single dual three; do
    parse_options --topology "$topology" --password-file "$TMP/root.pass"
    while IFS= read -r name; do
        base=$(root_base "$OUTPUT" "$name")
        mkdir -p "$(dirname "$base")"
        openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha256 -days 3650 \
            -subj "/CN=AR-IMMS $name Root CA" -keyout "$base.key" -out "$base.crt" \
            -passout "file:$PASSWORD_FILE" -addext 'basicConstraints=critical,CA:TRUE,pathlen:0' \
            -addext 'keyUsage=critical,keyCertSign,cRLSign' >/dev/null 2>&1
    done < <(jq -r '.roots[]' <<<"$PLAN")
    while IFS= read -r identity; do
        base="$OUTPUT/$(jq -r .path <<<"$identity")"
        issuer=$(root_base "$OUTPUT" "$(jq -r .issuer <<<"$identity")")
        cn=$(jq -r .commonName <<<"$identity")
        role=$(jq -r .role <<<"$identity")
        mkdir -p "$(dirname "$base")"
        openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -subj "/CN=$cn" -keyout "$base.key" -out "$TMP/leaf.csr" >/dev/null 2>&1
        printf 'basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=%sAuth\n' "$role" > "$TMP/leaf.ext"
        if [[ $role == server ]]; then
            sans=$(jq -r '.sans | map(if test("^[0-9]+(\\.[0-9]+){3}$") then "IP:"+. else "DNS:"+. end) | join(",")' <<<"$identity")
            printf 'subjectAltName=%s\n' "$sans" >> "$TMP/leaf.ext"
        fi
        openssl x509 -req -in "$TMP/leaf.csr" -CA "$issuer.crt" -CAkey "$issuer.key" -passin "file:$PASSWORD_FILE" -set_serial "0x$(openssl rand -hex 16)" -days 90 -extfile "$TMP/leaf.ext" -out "$base.crt" >/dev/null 2>&1
    done < <(jq -c '.identities[]' <<<"$PLAN")
    bash "$PKI_DIR/validate.sh" --topology "$topology" --password-file "$PASSWORD_FILE"
    # Negative case: a wrong private key cannot validate.
    cp "$OUTPUT/fleet/server.key" "$TMP/backup.key"
    cp "$OUTPUT/core/client.key" "$OUTPUT/fleet/server.key"
    if bash "$PKI_DIR/validate.sh" --topology "$topology" --password-file "$PASSWORD_FILE" >"$TMP/error" 2>&1; then
        echo 'FAIL: mismatched key accepted'; exit 1
    fi
    grep -q 'Key mismatch' "$TMP/error"
    mv "$TMP/backup.key" "$OUTPUT/fleet/server.key"
    # Negative case: a changed configured SAN must not validate.
    jq '.identities.fleetServer.sans += ["other.example"]' "$PKI_DIR/config.example.json" > "$TMP/bad.json"
    if bash "$PKI_DIR/validate.sh" --topology "$topology" --password-file "$PASSWORD_FILE" --config "$TMP/bad.json" >"$TMP/error" 2>&1; then
        echo 'FAIL: changed SAN accepted'; exit 1
    fi
    grep -q 'SAN set mismatch' "$TMP/error"
    if [[ $topology != single ]]; then
        # Client root cannot establish trust in Fleet server (actual chain check).
        if openssl verify -trusted "$OUTPUT/ca/client/root.crt" "$OUTPUT/fleet/server.crt" >/dev/null 2>&1; then
            echo 'FAIL: incorrect root accepted'; exit 1
        fi
    fi
    echo "PASS: $topology fixtures and negative checks"
done
