# OpenSSL provides independent certificate, key and chain checks.
check_pair() {
    local base=$1 password=${2:-} cert_pub key_pub mode
    [[ -f $base.crt && -f $base.key && ! -L $base.crt && ! -L $base.key ]] || fail "Missing/unsafe pair: $base"
    mode=$(stat -c '%a' "$base.key")
    [[ $mode =~ ^[46]00$ && -O $base.key ]] || fail "Unsafe key permissions: $base"
    cert_pub=$(openssl x509 -in "$base.crt" -noout -pubkey) || fail "Invalid certificate: $base"
    if [[ -n $password ]]; then
        if openssl pkey -in "$base.key" -passin pass: -noout >/dev/null 2>&1; then fail "Root key not password protected: $base"; fi
        key_pub=$(openssl pkey -in "$base.key" -passin "file:$password" -pubout) || fail "Invalid root key: $base"
    else
        key_pub=$(openssl pkey -in "$base.key" -passin pass: -pubout) || fail "Invalid leaf key: $base"
    fi
    [[ $cert_pub == "$key_pub" ]] || fail "Key mismatch: $base"
    local fingerprint
    fingerprint=$(printf '%s' "$cert_pub" | openssl dgst -sha256)
    [[ ! ${SEEN_KEYS[$fingerprint]+yes} ]] || fail "Reused key: $base"
    SEEN_KEYS[$fingerprint]=1
    openssl x509 -in "$base.crt" -checkend "$((WARNING_HOURS * 3600))" -noout >/dev/null || fail "Expired or renewal required: $base"
}
check_subject() {
    local actual
    actual=$(openssl x509 -in "$1" -noout -subject -nameopt RFC2253)
    [[ $actual == "subject=CN=$2" ]] || fail "Unexpected subject: $1"
}
ext_value() { openssl x509 -in "$1" -noout -ext "$2" | sed '1d' | tr -d '[:space:]'; }
validate_tree() {
    local dir=$1 name base identity role issuer cn san expected actual purpose
    local -A SEEN_KEYS=()
    [[ -z $(find "$dir" -type l -print -quit) ]] || fail "Symlinks are not allowed in PKI output"
    WARNING_HOURS=$(jq -r .renewalWarningHours <<<"$PLAN")
    while IFS= read -r name; do
        base=$(root_base "$dir" "$name")
        check_pair "$base" "$PASSWORD_FILE"
        check_subject "$base.crt" "AR-IMMS $name Root CA"
        [[ $(ext_value "$base.crt" basicConstraints) == CA:TRUE,pathlen:0 ]] || fail "Invalid root constraints: $base"
        [[ $(ext_value "$base.crt" keyUsage) == CertificateSign,CRLSign ]] || fail "Invalid root key usage: $base"
        openssl verify -trusted "$base.crt" -check_ss_sig "$base.crt" >/dev/null || fail "Invalid self-signed root: $base"
    done < <(jq -r '.roots[]' <<<"$PLAN")
    while IFS= read -r identity; do
        base="$dir/$(jq -r .path <<<"$identity")"
        issuer=$(root_base "$dir" "$(jq -r .issuer <<<"$identity")")
        role=$(jq -r .role <<<"$identity"); cn=$(jq -r .commonName <<<"$identity")
        check_pair "$base"; check_subject "$base.crt" "$cn"
        [[ $(ext_value "$base.crt" basicConstraints) == CA:FALSE ]] || fail "Invalid leaf constraints: $base"
        [[ $(ext_value "$base.crt" keyUsage) == DigitalSignature ]] || fail "Invalid leaf key usage: $base"
        if [[ $role == server ]]; then
            purpose=sslserver; expected=TLSWebServerAuthentication
        else
            purpose=sslclient; expected=TLSWebClientAuthentication
        fi
        [[ $(ext_value "$base.crt" extendedKeyUsage) == "$expected" ]] || fail "Incorrect EKU: $base"
        openssl verify -trusted "$issuer.crt" -purpose "$purpose" "$base.crt" >/dev/null || fail "Invalid chain or purpose: $base"
        # Verify exact configured SAN set (DNS case-insensitive; IP normalized by OpenSSL).
        actual=$(openssl x509 -in "$base.crt" -noout -ext subjectAltName 2>/dev/null | sed '1d' | tr ',' '\n' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//' | tr '[:upper:]' '[:lower:]' | sort)
        expected=$(jq -r '.sans[]' <<<"$identity" | while IFS= read -r san; do
            if [[ $san == *:* ]]; then
                # IPv6 textual normalization is not implemented in this baseline.
                fail 'IPv6 SANs are not supported by this validation baseline'
            elif [[ $san =~ ^[0-9]+(\.[0-9]+){3}$ ]]; then printf 'ip address:%s\n' "$san"; else printf 'dns:%s\n' "$san"; fi
        done | tr '[:upper:]' '[:lower:]' | sort) || fail 'Invalid SAN configuration'
        [[ $actual == "$expected" ]] || fail "SAN set mismatch: $base"
        printf 'PASS %s (%s)\n' "$cn" "$role"
    done < <(jq -c '.identities[]' <<<"$PLAN")
}
