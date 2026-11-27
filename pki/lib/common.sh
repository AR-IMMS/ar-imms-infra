# Shared Linux helpers. Entry points set bash strict mode.
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
require_tool() { command -v "$1" >/dev/null 2>&1 || fail "Missing tool: $1"; }
check_tools() {
    local version
    require_tool jq; require_tool openssl
    version=$(openssl version)
    [[ $version == 'OpenSSL [34].'* ]] || fail 'OpenSSL 3.x or 4.x required'
    if [[ ${1:-} == provision ]]; then
        require_tool step
        version=$(step version)
        [[ $version =~ (^|[[:space:]/])0\.31\.0([[:space:]]|$) ]] || fail 'Expected Smallstep CLI 0.31.0'
    fi
}
# All paths are relative to a trusted checkout, not to the invoking shell.
parse_options() {
    CONFIG="$PKI_DIR/config.example.json"; TOPOLOGY=single; PASSWORD_FILE=
    while (($#)); do
        [[ $# -ge 2 ]] || fail "Missing value for $1"
        case "$1" in
            --config) CONFIG=$2;; --topology) TOPOLOGY=$2;; --password-file) PASSWORD_FILE=$2;;
            *) fail "Unknown option: $1";;
        esac
        shift 2
    done
    case "$TOPOLOGY" in single) OUTPUT="$PKI_DIR/../generated/pki";; dual|three) OUTPUT="$PKI_DIR/../generated/pki-$TOPOLOGY";; *) fail 'Topology must be single, dual or three';; esac
    [[ -f $CONFIG ]] || fail 'Config file not found'
    [[ -n $PASSWORD_FILE && -f $PASSWORD_FILE && ! -L $PASSWORD_FILE ]] || fail 'Supply a regular --password-file'
    [[ $(stat -c '%a' "$PASSWORD_FILE") =~ ^[46]00$ && -O $PASSWORD_FILE ]] || fail 'Password file must be owned by you, mode 400 or 600'
    [[ -s $PASSWORD_FILE ]] || fail 'Password file is empty'
    PASSWORD_FILE=$(realpath -- "$PASSWORD_FILE")
    PLAN=$(jq -ce --arg topology "$TOPOLOGY" -f "$PKI_DIR/lib/config.jq" "$CONFIG") || fail 'Invalid configuration'
}
root_base() {
    if [[ $TOPOLOGY == single ]]; then printf '%s/ca/root' "$1"; else printf '%s/ca/%s/root' "$1" "$2"; fi
}
