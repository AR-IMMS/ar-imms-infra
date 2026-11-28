# Generates the Ed25519 identity used by Restate request signing.
# Existing private keys are never overwritten.

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$repoRoot = (Resolve-Path "$PSScriptRoot\..\..").Path
$outputDir = Join-Path $repoRoot "generated\restate"

$privateKey = Join-Path $outputDir "signing-key.pem"
$publicKey = Join-Path $outputDir "signing-public.pem"

if (-not (Get-Command openssl -ErrorAction SilentlyContinue)) {
    throw "OpenSSL is required."
}

New-Item `
    -ItemType Directory `
    -Path $outputDir `
    -Force | Out-Null

if (Test-Path $privateKey) {
    Write-Host "Existing signing identity preserved."
} else {
    & openssl genpkey `
        -algorithm ED25519 `
        -outform PEM `
        -out $privateKey

    if ($LASTEXITCODE -ne 0) {
        throw "Failed to generate Restate signing key."
    }
}

# Validate the private key before deriving the public key.
& openssl pkey -in $privateKey -check -noout

if ($LASTEXITCODE -ne 0) {
    throw "Invalid Restate signing key."
}

& openssl pkey `
    -in $privateKey `
    -pubout `
    -out $publicKey

if ($LASTEXITCODE -ne 0) {
    throw "Failed to derive the public key."
}

Write-Host "Restate signing identity is ready."
Write-Host "Private key: $privateKey"
Write-Host "Public key:  $publicKey"