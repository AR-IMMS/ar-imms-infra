#!/usr/bin/env bash
# Reissue only fleet/server and ingress/server leaf certs with Tailscale SANs.
# Preserves existing Root CAs, client certs/keys, and secrets under /opt/ar-imms.
set -euo pipefail
umask 077
export LC_ALL=C

base=/opt/ar-imms
secrets=$base/secrets
issuer=$base/issuer
runtime=$base/pki
issued=$issuer/generated/pki-three

fail() { echo "ERROR: $*" >&2; exit 1; }
[[ $EUID == 0 ]] || fail 'Run as root (sudo bash scripts/reissue-tailscale-server-certs.sh ...)'
for tool in openssl jq step flock; do
  command -v "$tool" >/dev/null || fail "Missing tool: $tool"
done

tailscale_host=
tailscale_ip=
while (($#)); do
  case "$1" in
    --tailscale-host)
      [[ $# -ge 2 ]] || fail 'Missing value for --tailscale-host'
      tailscale_host=$2
      shift 2
      ;;
    --tailscale-ip)
      [[ $# -ge 2 ]] || fail 'Missing value for --tailscale-ip'
      tailscale_ip=$2
      shift 2
      ;;
    -h|--help)
      cat <<'EOF'
Usage: sudo bash scripts/reissue-tailscale-server-certs.sh [--tailscale-host <fqdn>] [--tailscale-ip <ipv4>]

Reissues fleet/server.{crt,key} and ingress/server.{crt,key} using the existing
three-root PKI CA in /opt/ar-imms/issuer so remote telemetry agents can verify
TLS over Tailscale without changing CAs or client certificates.
EOF
      exit 0
      ;;
    *)
      fail "Unknown option: $1"
      ;;
  esac
done

[[ -n $tailscale_host || -n $tailscale_ip ]] || fail 'Provide at least --tailscale-host or --tailscale-ip'
if [[ -n $tailscale_host && ! $tailscale_host =~ ^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$ ]]; then
  fail "Invalid --tailscale-host: $tailscale_host"
fi
if [[ -n $tailscale_ip && ! $tailscale_ip =~ ^[0-9]+(\.[0-9]+){3}$ ]]; then
  fail "Invalid IPv4 --tailscale-ip: $tailscale_ip"
fi

[[ -d $issued ]] || fail "Missing existing issued PKI: $issued (run scripts/provision-production.sh first)"
[[ -s $secrets/ca.password ]] || fail "Missing CA password file: $secrets/ca.password"
[[ -f $issuer/pki/profiles/server.json ]] || fail "Missing server profile: $issuer/pki/profiles/server.json"

install -d -m 700 "$base" "$runtime"
exec 9>"$base/.provision.lock"
flock -n 9 || fail 'Another provisioning process is running'

src_config=$issuer/pki-config.json
[[ -f $src_config ]] || src_config=$issuer/pki/config.example.json
[[ -f $src_config ]] || fail "Missing PKI config: $src_config"

leaf_hours=$(jq -r '.leafValidityHours' "$src_config")
fleet_cn=$(jq -r '.identities.fleetServer.commonName' "$src_config")
ingress_cn=$(jq -r '.identities.ingressServer.commonName' "$src_config")

extra_sans_json='[]'
if [[ -n $tailscale_host ]]; then
  extra_sans_json=$(jq -c --arg v "$tailscale_host" '. + [$v]' <<<"$extra_sans_json")
fi
if [[ -n $tailscale_ip ]]; then
  extra_sans_json=$(jq -c --arg v "$tailscale_ip" '. + [$v]' <<<"$extra_sans_json")
fi

# Deduplicate case-insensitively while preserving existing SAN order.
updated_config=$(jq -e --argjson extra "$extra_sans_json" '
  def merge_sans($existing):
    reduce ($existing + $extra)[] as $s ([];
      if any(.[]; ascii_downcase == ($s | ascii_downcase)) then . else . + [$s] end
    );
  .identities.fleetServer.sans = merge_sans(.identities.fleetServer.sans) |
  .identities.ingressServer.sans = merge_sans(.identities.ingressServer.sans)
' "$src_config") || fail 'Failed to compute updated PKI config'

stage=$(mktemp -d "$issuer/.reissue-stage.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT

reissue_one() {
  local name=$1 ca_name=$2 cn=$3 sans_jq=$4
  local ca_crt=$issued/ca/$ca_name/root.crt
  local ca_key=$issued/ca/$ca_name/root.key
  local out_dir=$stage/$name
  local -a san_args=()
  local san

  [[ -f $ca_crt && -f $ca_key ]] || fail "Missing $ca_name CA files in $issued"
  mkdir -p -- "$out_dir"
  while IFS= read -r san; do
    san_args+=(--san "$san")
  done < <(jq -r "$sans_jq" <<<"$updated_config")

  step certificate create "$cn" "$out_dir/server.crt" "$out_dir/server.key" \
    --template "$issuer/pki/profiles/server.json" \
    --ca "$ca_crt" \
    --ca-key "$ca_key" \
    --ca-password-file "$secrets/ca.password" \
    --kty EC --curve P-256 --not-after "${leaf_hours}h" \
    --no-password --insecure "${san_args[@]}"

  openssl verify -trusted "$ca_crt" -purpose sslserver "$out_dir/server.crt" >/dev/null \
    || fail "Certificate verification failed for $name/server.crt"
}

reissue_one fleet fleet "$fleet_cn" '.identities.fleetServer.sans[]'
reissue_one ingress ingress "$ingress_cn" '.identities.ingressServer.sans[]'

printf '%s\n' "$updated_config" > "$stage/pki-config.json"

for name in fleet ingress; do
  install -d -m 700 "$issued/$name"
  mv -f "$stage/$name/server.crt" "$issued/$name/server.crt"
  mv -f "$stage/$name/server.key" "$issued/$name/server.key"
  chmod 600 "$issued/$name/server.key"
done
mv -f "$stage/pki-config.json" "$issuer/pki-config.json"

for path in \
  core/client.crt core/client.key \
  fleet/server.crt fleet/server.key \
  ingress/server.crt ingress/server.key \
  ingress/client.crt ingress/client.key \
  ca/fleet/root.crt ca/ingress/root.crt ca/client/root.crt
do
  dest=$runtime/$path
  install -d -m 700 "$(dirname "$dest")"
  install -m 400 -o 65532 -g 65532 "$issued/$path" "$dest"
done

echo "Reissued fleet and ingress server certificates with Tailscale SANs."
echo "--- fleet/server.crt SANs ---"
openssl x509 -in "$runtime/fleet/server.crt" -noout -ext subjectAltName
echo "--- ingress/server.crt SANs ---"
openssl x509 -in "$runtime/ingress/server.crt" -noout -ext subjectAltName
echo
echo "Copy ONLY these two public CA certificates (never .key files) to each rack node:"
echo "  - $runtime/ca/fleet/root.crt"
echo "  - $runtime/ca/ingress/root.crt"
