# AR-IMMS infrastructure — Local PKI (Slice 01)

Initial implementation candidate, not an accepted slice. Offline Smallstep CLI issues certificates; OpenSSL independently validates the resulting artifacts. No CA server, application change, Docker Compose migration, or global trust-store import.

## Start here

Install Smallstep CLI **0.31.0** from the official release and verify its published checksum/signature before installing. See https://github.com/smallstep/cli/releases/tag/v0.31.0 and https://smallstep.com/docs/step-cli/installation/. `bootstrap` checks dependencies; it deliberately does not download or install software.

- Windows: PowerShell 7.4+, OpenSSL 3.x and `step` in PATH; a local NTFS checkout with ACL support. Use `pwsh`, not Windows PowerShell 5.1.
- Linux: Bash 4+, OpenSSL 3.x, jq 1.6+, GNU coreutils, `step` in PATH. `.sh` entry points are Bash scripts, not POSIX `sh` scripts. On Ubuntu, `sudo apt install jq openssl` supplies the validator dependencies; install `step` separately.
- Use a trusted local checkout owned by the provisioning operator. Do not run on a world-writable/shared workspace or with untrusted configuration/templates. No administrator privileges are needed for issuance itself.

### Windows (PowerShell 7.4+)

Create a dedicated password file **outside the repository**. Example below creates a new protected directory and prompts for a password. Do this once, and keep the password in a password manager; do not regenerate it on repeat runs. If the directory already exists, inspect its ACL before using it rather than rerunning this creation block.

```powershell
$secretDir = Join-Path $HOME 'ar-imms-pki-secrets'
New-Item -ItemType Directory -Path $secretDir -ErrorAction Stop
$sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
icacls $secretDir /inheritance:r /grant:r "*${sid}:(OI)(CI)F" '*S-1-5-18:(OI)(CI)F'
if ($LASTEXITCODE -ne 0) { throw 'ACL setup failed' }
$passFile = Join-Path $secretDir 'root.pass'
$secret = Read-Host 'New Local CA password (nonempty, no leading/trailing whitespace)' -AsSecureString
[IO.File]::WriteAllText($passFile,[Net.NetworkCredential]::new('', $secret).Password)
$secret.Dispose()
Remove-Variable secret
```

From repository root:

```powershell
.\scripts\bootstrap.ps1
.\pki\provision.ps1 -PasswordFile $passFile
.\pki\validate.ps1 -PasswordFile $passFile
```

For later sessions, set `$passFile = Join-Path $HOME 'ar-imms-pki-secrets/root.pass'`.

### Linux (Bash)

Create a password file once outside the repository. Run the following in Bash; the subshell stops if the secret directory already exists. Do not use `sh` to interpret the scripts.

```bash
(
  set -e
  umask 077
  mkdir -m 700 "$HOME/ar-imms-pki-secrets"
  read -r -s -p 'New Local CA password (nonempty, no surrounding whitespace): ' secret
  printf '\n'
  test -n "$secret"
  printf '%s\n' "$secret" > "$HOME/ar-imms-pki-secrets/root.pass"
  unset secret
)
```

```bash
pass_file="$HOME/ar-imms-pki-secrets/root.pass"
bash scripts/bootstrap.sh
bash pki/provision.sh --password-file "$pass_file"
bash pki/validate.sh --password-file "$pass_file"
```

A successful run prints four PASS lines; it does not establish a live TLS connection. Re-running with the same configuration validates existing material and preserves all keys. Partial, expired, near-expiry, inconsistent or invalid material fails closed. No overwrite or automatic root replacement. Back up keys and password separately; renewal/reissuance is a future controlled operation (see limitations).

## File responsibilities

```text
pki/
  config.example.json             CNs, SANs, validity, renewal threshold
  profiles/{root,server,client}.json  shared Smallstep Go templates
  lib/config.jq                  Linux configuration parsing / role mapping
  lib/common.sh                  tools, arguments, configuration and paths
  lib/issue.sh                   Smallstep calls
  lib/validate.sh                independent OpenSSL checks
  lib/Common.psm1                Windows equivalent of config/common
  lib/Issue.psm1                 Windows Smallstep calls
  lib/Validation.psm1            Windows OpenSSL checks
  provision.{sh,ps1}             staged issuance, validation, publish
  validate.{sh,ps1}              standalone validation
scripts/bootstrap.{sh,ps1}       tooling preflight
tests/pki/                     isolated tests
```

The profiles are templates, not ordinary JSON until Smallstep renders them. `--insecure --no-password` is used only by the issuance CLI to create unencrypted service leaf keys, not to bypass TLS verification. CA keys are password protected. Linux staging uses umask 077, Windows staging restricts ACLs. Runtime distribution must copy/mount only the appropriate files with service-specific read permissions. Never mount the entire generated directory or the CA private key into an application.

## Configuration and topology

The default configuration is `pki/config.example.json`; copy it to ignored `pki/config.json` and supply `--config pki/config.json` (Linux) or `-Config pki/config.json` (Windows) to **both** provisioning and validation. Set actual DNS/IPv4 SANs and match Core/Ingress client CNs to Fleet's configured authorization identities. The defaults are based on the inspected loopback configuration; they are not a live environment audit. No wildcard/IPv6 SAN support in this baseline. Root validity 87600 hours (~10 years), leaf validity 2160 hours (90 days), renewal threshold 720 hours (30 days).

| Topology | Option | Output | Fleet server trust | Ingress server trust | Fleet client trust |
|---|---|---|---|---|---|
| single | `single` (default) | `generated/pki/` | `ca/root.crt` | `ca/root.crt` | `ca/root.crt` |
| dual | `dual` | `generated/pki-dual/` | `ca/server/root.crt` | `ca/server/root.crt` | `ca/client/root.crt` |
| three | `three` | `generated/pki-three/` | `ca/fleet/root.crt` | `ca/ingress/root.crt` | `ca/client/root.crt` |

Pass `--topology dual` or `-Topology dual` to both commands for the dual case. Similarly for three. Separate roots have independent key pairs. Synthetic dual/three CA material tests isolation, not real public-root production trust.

Each output has the following leaf paths:

| Identity | Certificate/key base | Role |
|---|---|---|
| Fleet server | `fleet/server` | serverAuth |
| OTLP ingress server | `ingress/server` | serverAuth |
| Core client | `core/client` | clientAuth |
| OTLP ingress client | `ingress/client` | clientAuth |

Each base has `.crt` and `.key`. Core receives Core client identity and Fleet server root; Fleet receives Fleet server identity and explicit client root; Ingress receives its two identities and Fleet server root; Agent receives Fleet server root and Ingress server root, never a private key from provisioning. The same root may appear in separate trust inputs locally, but never implicitly infer one trust role from another.

## Tests

Linux validator fixtures (independent OpenSSL issuance, no Smallstep required):

```bash
bash tests/pki/validate-fixtures.sh
```

Native Smallstep smoke tests on both platforms (temporary isolated output, no real credentials):

```bash
bash tests/pki/smoke.sh
```

```powershell
.\tests\pki\smoke.ps1
```

See `TEST-STATUS.md` for actual verification and pending work. Do not mark Slice 01 VERIFIED until the real smoke tests and independent review pass on both platforms.

## Limitations and follow-up

- No automatic leaf renewal, reissuance, root rotation, or repair of partial material. Existing valid material is validated, not reissued. Validity configuration controls **new issuance**; changing validity values does not renew or change existing certificates. SAN/CN/chain/usage mismatches cause validation failure. To change an existing deployment, design and review an explicit leaf-only replacement/rollback operation; do not delete the root as a workaround.
- The renewal threshold is a hard preflight failure, not merely informational. Issuer validity is checked at verification time; no live TLS handshake or application authorization tests in this slice.
- Password files must contain a nonempty single-line password without surrounding whitespace, readable only by the provisioning operator (and platform administration identities). This is local tooling, not a production secret store. Do not reuse test passwords for production.
- Tool installation is manual and Smallstep version is pinned; OpenSSL 3.x and jq 1.6+ are compatibility requirements, not exact artifact pins. CI, Pester, PSScriptAnalyzer and shell linting remain future quality gates. No changes to Core/Fleet/Agent or Compose have been made.
