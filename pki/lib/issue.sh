# Offline issuance only. Never overwrite an existing key or certificate.
issue_root() {
    local base=$1 name=$2 hours=$3
    mkdir -p -- "$(dirname "$base")"
    step certificate create "AR-IMMS $name Root CA" "$base.crt" "$base.key" \
        --template "$PKI_DIR/profiles/root.json" \
        --kty EC --curve P-256 --not-after "${hours}h" --password-file "$PASSWORD_FILE"
}
issue_leaf() {
    local dir=$1 identity=$2 hours=$3 base issuer role cn san
    local -a args=()
    base="$dir/$(jq -r .path <<<"$identity")"
    issuer=$(root_base "$dir" "$(jq -r .issuer <<<"$identity")")
    role=$(jq -r .role <<<"$identity"); cn=$(jq -r .commonName <<<"$identity")
    while IFS= read -r san; do args+=(--san "$san"); done < <(jq -r '.sans[]' <<<"$identity")
    mkdir -p -- "$(dirname "$base")"
    # Runtime services consume unencrypted leaf keys. The CA key stays encrypted.
    step certificate create "$cn" "$base.crt" "$base.key" \
        --template "$PKI_DIR/profiles/$role.json" --ca "$issuer.crt" --ca-key "$issuer.key" \
        --ca-password-file "$PASSWORD_FILE" --kty EC --curve P-256 --not-after "${hours}h" \
        --no-password --insecure "${args[@]}"
}
