# Provision local TA1 credentials once. Existing secrets are preserved; no
# private values are printed or written to a tracked file.
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path "$PSScriptRoot\..\..").Path
$encoding = [Text.UTF8Encoding]::new($false)

foreach ($name in @('durability', 'fleet.durability', 'core.durability')) {
    $relative = "deploy/env/$name.env"
    & git -C $root check-ignore --quiet -- $relative
    if ($LASTEXITCODE -ne 0) { throw "Ignore $relative before provisioning." }
    $path = Join-Path $root $relative
    if (-not (Test-Path -LiteralPath $path)) {
        Copy-Item -LiteralPath "$path.example" -Destination $path
    }
}

& "$PSScriptRoot\generate-signing-key.ps1"

$fleetPath = Join-Path $root 'deploy/env/fleet.durability.env'
$fleet = [IO.File]::ReadAllText($fleetPath)
$entries = [regex]::Matches($fleet, '(?m)^FLEET_ENROLLMENT_ENCRYPTION_KEY=([^\r\n]*)')
if ($entries.Count -ne 1) { throw 'Expected exactly one Fleet encryption key setting.' }
if ([string]::IsNullOrWhiteSpace($entries[0].Groups[1].Value)) {
    $bytes = New-Object byte[] 32
    $rng = [Security.Cryptography.RandomNumberGenerator]::Create()
    try { $rng.GetBytes($bytes) } finally { $rng.Dispose() }
    $key = [Convert]::ToBase64String($bytes)
    $fleet = [regex]::Replace($fleet, '(?m)^FLEET_ENROLLMENT_ENCRYPTION_KEY=[^\r\n]*', "FLEET_ENROLLMENT_ENCRYPTION_KEY=$key")
    [IO.File]::WriteAllText($fleetPath, $fleet, $encoding)
}

$corePath = Join-Path $root 'deploy/env/core.durability.env'
$core = [IO.File]::ReadAllText($corePath)
$privateCount = [regex]::Matches($core, '(?m)^IAM_JWT_PRIVATE_KEY=').Count
$publicCount = [regex]::Matches($core, '(?m)^IAM_JWT_PUBLIC_KEY=').Count
if ($privateCount -ne $publicCount -or $privateCount -gt 1) {
    throw 'Incomplete or duplicated test IAM key pair; reconcile before continuing.'
}
if ($privateCount -eq 0) {
    # .NET RSA exports PEM in memory. Requires PowerShell 7.2+.
    $rsa = [Security.Cryptography.RSA]::Create()
    try {
        $rsa.KeySize = 2048
        $private = $rsa.ExportPkcs8PrivateKeyPem() -replace '\r?\n', '\n'
        $public = $rsa.ExportSubjectPublicKeyInfoPem() -replace '\r?\n', '\n'
        $core += "`nIAM_JWT_PRIVATE_KEY=`"$private`"`nIAM_JWT_PUBLIC_KEY=`"$public`"`n"
        [IO.File]::WriteAllText($corePath, $core, $encoding)
    } finally {
        $rsa.Dispose()
    }
}
Write-Host 'TA1 environment files are ready. Configure the isolated Restate public key after bootstrap.'
