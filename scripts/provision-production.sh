#!/usr/bin/env bash
# Run as root on the deployment host from a trusted infra checkout.
set -euo pipefail
umask 077
export LC_ALL=C
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
base=/opt/ar-imms
secrets=$base/secrets
issuer=$base/issuer
runtime=$base/pki
image=docker.restate.dev/restatedev/restate:1.8.1-hotfix.3
fail() { echo "ERROR: $*" >&2; exit 1; }
[[ $EUID == 0 ]] || fail 'Run with sudo bash scripts/provision-production.sh'
for tool in openssl jq step docker flock; do command -v "$tool" >/dev/null || fail "Missing tool: $tool"; done
install -d -m 700 "$base" "$secrets" "$issuer" "$runtime"
exec 9>"$base/.provision.lock"
flock -n 9 || fail 'Another provisioning process is running'
# Keep issuance material outside the checkout and runtime mounts.
if [[ ! -d $issuer/pki ]]; then
  [[ ! -e $issuer/generated && ! -e $secrets/ca.password ]] || fail 'Incomplete issuer; reconcile manually'
  [[ -z $(find "$runtime" -type f -print -quit) ]] || fail 'Existing runtime PKI requires original issuer'
  cp -R "$root/pki" "$issuer/pki"
  openssl rand -hex 32 > "$secrets/ca.password"
fi
[[ -s $secrets/ca.password ]] || fail 'Restore original CA password'
if [[ ! -d $issuer/generated/pki-three ]]; then
  [[ -z $(find "$runtime" -type f -print -quit) ]] || fail 'Restore original issuer PKI'
fi
pki_config=$issuer/pki-config.json
[[ -f $pki_config ]] || pki_config=$issuer/pki/config.example.json
bash "$issuer/pki/provision.sh" --topology three --config "$pki_config" --password-file "$secrets/ca.password"
issued=$issuer/generated/pki-three
for path in \
  core/client.crt core/client.key \
  fleet/server.crt fleet/server.key \
  ingress/server.crt ingress/server.key \
  ingress/client.crt ingress/client.key \
  ca/fleet/root.crt ca/ingress/root.crt ca/client/root.crt
do
  dest=$runtime/$path
  install -d -m 700 "$(dirname "$dest")"
  if [[ -e $dest ]]; then
    cmp -s "$issued/$path" "$dest" || fail "Runtime PKI differs: $path"
  else
    install -m 400 -o 65532 -g 65532 "$issued/$path" "$dest"
  fi
  chown 65532:65532 "$dest"
  chmod 400 "$dest"
done
# Generate a single atomic bundle; never replace it on rerun.
bundle=$secrets/generated
if [[ ! -d $bundle ]]; then
  [[ ! -e $secrets/restate-signing-key.pem && ! -e $secrets/generated.env ]] || fail 'Restore original secret bundle before retry'
  stage=$(mktemp -d "$secrets/.keys.XXXXXXXX")
  trap 'rm -rf -- "$stage"' EXIT
  openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$stage/iam-private.pem" 2>/dev/null
  openssl pkey -in "$stage/iam-private.pem" -pubout -out "$stage/iam-public.pem"
  openssl genpkey -algorithm ED25519 -out "$stage/restate.pem"
  for key in IAM_BROWSER_CSRF_SECRET AGENT_ENROLLMENT_RECOVERY_KEY FLEET_ENROLLMENT_ENCRYPTION_KEY; do
    openssl rand -base64 32 > "$stage/$key"
  done
  for key in FLEET_ENROLLMENT_EVENT_KEY FLEET_OPERATION_SUBMISSION_KEY IAM_BOOTSTRAP_PASSWORD; do
    openssl rand -hex 32 > "$stage/$key"
  done
  mv -T "$stage" "$bundle"
  trap - EXIT
fi
for file in iam-private.pem iam-public.pem restate.pem IAM_BROWSER_CSRF_SECRET AGENT_ENROLLMENT_RECOVERY_KEY FLEET_ENROLLMENT_ENCRYPTION_KEY FLEET_ENROLLMENT_EVENT_KEY FLEET_OPERATION_SUBMISSION_KEY IAM_BOOTSTRAP_PASSWORD; do
  [[ -s $bundle/$file ]] || fail "Restore missing bundle file: $file"
done
openssl pkey -in "$bundle/iam-private.pem" -check -noout >/dev/null
openssl pkey -in "$bundle/restate.pem" -check -noout >/dev/null
cmp -s <(openssl pkey -in "$bundle/iam-private.pem" -pubout) "$bundle/iam-public.pem" || fail 'JWT key pair mismatch'
docker pull "$image" >/dev/null
# Resolve the image's actual runtime identity (named users also supported).
uid=$(docker run --rm --entrypoint id "$image" -u)
gid=$(docker run --rm --entrypoint id "$image" -g)
[[ $uid =~ ^[0-9]+$ && $gid =~ ^[0-9]+$ ]] || fail 'Cannot resolve Restate runtime user'
signing=$secrets/restate-signing-key.pem
if [[ -e $signing ]]; then
  cmp -s "$bundle/restate.pem" "$signing" || fail 'Restate signing key differs'
else
  install -m 400 "$bundle/restate.pem" "$signing"
fi
chown "$uid:$gid" "$signing"
chmod 400 "$signing"
# Discover identity using the same startup-log contract as local bootstrap.
container=$(docker create --network none -e RESTATE_NODE_NAME=ar-imms-provision -e RESTATE_CONFIG=/etc/restate/restate.toml --mount "type=bind,src=$root/configs/restate/restate.toml,dst=/etc/restate/restate.toml,readonly" --mount "type=bind,src=$signing,dst=/run/restate/signing-key.pem,readonly" "$image")
trap 'docker rm -fv "$container" >/dev/null 2>&1 || true' EXIT
docker start "$container" >/dev/null
identity=
for ((i=0;i<60;i++)); do
  keys=$(docker logs "$container" 2>&1 | grep -oE 'publickeyv1_[A-Za-z0-9]+' | sort -u || true)
  if [[ -n $keys ]]; then
    [[ $keys != *$'\n'* ]] || fail 'Ambiguous Restate identity'
    identity=$keys; break
  fi
  sleep 2
done
[[ -n $identity ]] || fail 'Restate identity not discovered; inspect temporary container startup configuration'
docker rm -fv "$container" >/dev/null
trap - EXIT
# Dotenv output is protected; PEM uses quoted multiline values.
output=$secrets/generated.env
tmp=$(mktemp "$secrets/.env.XXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT
{
  for key in IAM_BROWSER_CSRF_SECRET AGENT_ENROLLMENT_RECOVERY_KEY FLEET_ENROLLMENT_ENCRYPTION_KEY FLEET_ENROLLMENT_EVENT_KEY FLEET_OPERATION_SUBMISSION_KEY IAM_BOOTSTRAP_PASSWORD; do
    printf '%s=%s\n' "$key" "$(cat "$bundle/$key")"
  done
  printf 'IAM_JWT_PRIVATE_KEY="%s"\n' "$(cat "$bundle/iam-private.pem")"
  printf 'IAM_JWT_PUBLIC_KEY="%s"\n' "$(cat "$bundle/iam-public.pem")"
  printf 'RESTATE_IDENTITY_KEYS=%s\n' "$identity"
} > "$tmp"
if [[ -e $output ]]; then
  cmp -s "$tmp" "$output" || fail 'Existing generated.env differs; reconcile manually'
else
  mv -T "$tmp" "$output"
fi
printf 'Provisioned runtime PKI and generated environment: %s\n' "$output"
printf 'No secrets printed. Supply Atlas URIs, frontend origins, bootstrap email and planned OpAMP URL in Coolify.\n'
