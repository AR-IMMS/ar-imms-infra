# Create an isolated local Restate signing identity, without rotating the
# normal deployment's identity or overwriting an existing test key.
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$root = (Resolve-Path "$PSScriptRoot\..\..").Path
$relativeKey = 'generated/restate/durability/signing-key.pem'
$keyPath = Join-Path $root $relativeKey

if (-not (Get-Command openssl -ErrorAction SilentlyContinue)) {
    throw 'OpenSSL is required.'
}

& git -C $root check-ignore --quiet -- $relativeKey
if ($LASTEXITCODE -ne 0) {
    throw 'Ignore generated/restate/ in Git before generating private keys.'
}

$directory = Split-Path -Parent $keyPath
New-Item -ItemType Directory -Path $directory -Force | Out-Null
if (-not (Test-Path -LiteralPath $keyPath)) {
    $temporary = Join-Path $directory ([Guid]::NewGuid().ToString() + '.tmp')
    try {
        & openssl genpkey -algorithm ED25519 -out $temporary
        if ($LASTEXITCODE -ne 0) { throw 'Failed to generate test signing key.' }
        Move-Item -LiteralPath $temporary -Destination $keyPath -ErrorAction Stop
    } finally {
        if (Test-Path -LiteralPath $temporary) {
            Remove-Item -LiteralPath $temporary -Force
        }
    }
}

& openssl pkey -in $keyPath -check -noout
if ($LASTEXITCODE -ne 0) { throw 'Invalid test signing key.' }
Write-Host 'Isolated Restate signing identity is ready.'
