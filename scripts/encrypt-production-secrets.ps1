Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$SopsConfigPath = Join-Path $RepoRoot '.sops.yaml'
$ExampleFile = Join-Path $RepoRoot 'deploy\secrets\production.example.yaml'
$PlainFile = Join-Path $RepoRoot 'deploy\secrets\production.yaml'
$EncryptedRelPath = 'deploy/secrets/production.enc.yaml'
$PlainRelPath = 'deploy/secrets/production.yaml'
$EncryptedFile = Join-Path $RepoRoot 'deploy\secrets\production.enc.yaml'

Push-Location $RepoRoot
try {
    foreach ($tool in @('sops', 'python')) {
        if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) {
            throw "Missing required command '$tool' in PATH."
        }
    }

    if (-not (Test-Path $SopsConfigPath)) {
        throw "Missing .sops.yaml at $SopsConfigPath"
    }

    $sopsConfig = Get-Content -Path $SopsConfigPath -Raw -Encoding UTF8
    if ($sopsConfig -match 'age1REPLACE_WITH_YOUR_AGE_PUBLIC_KEY') {
        Write-Error "'.sops.yaml' still contains the placeholder age public key. Replace it with your 'age1...' public key first."
        exit 1
    }

    if (-not (Test-Path $PlainFile)) {
        if (-not (Test-Path $ExampleFile)) {
            throw "Missing template file at $ExampleFile"
        }
        Copy-Item -Path $ExampleFile -Destination $PlainFile
        Write-Error "Created '$PlainRelPath' from template. Fill in your real Coolify values there, then re-run '.\scripts\encrypt-production-secrets.ps1'."
        exit 1
    }

    $placeholderKeys = [System.Collections.Generic.List[string]]::new()
    $currentKey = $null
    foreach ($line in (Get-Content -Path $PlainFile -Encoding UTF8)) {
        if ($line -match '^\s*#' -or $line -match '^\s*$') {
            continue
        }
        if ($line -match '^([A-Z][A-Z0-9_]*):') {
            $currentKey = $Matches[1]
        }
        if ($line -match 'REPLACE_') {
            $keyName = if ($currentKey) { $currentKey } else { '<unknown>' }
            if (-not $placeholderKeys.Contains($keyName)) {
                $placeholderKeys.Add($keyName)
            }
        }
    }

    if ($placeholderKeys.Count -gt 0) {
        Write-Error ("Unreplaced 'REPLACE_' placeholders remain in '$PlainRelPath' for keys: " + ($placeholderKeys -join ', ') + '. Fill in real values before encrypting.')
        exit 1
    }

    Write-Host "Encrypting $PlainRelPath -> $EncryptedRelPath ..."
    & sops encrypt --filename-override $EncryptedRelPath --output $EncryptedRelPath $PlainRelPath
    if ($LASTEXITCODE -ne 0) {
        throw "sops encrypt failed with exit code $LASTEXITCODE."
    }

    Write-Host "Verifying decryption and Coolify payload format (dry-run)..."
    $decryptedJson = & sops decrypt --output-type json $EncryptedRelPath
    if ($LASTEXITCODE -ne 0) {
        throw "sops decrypt failed with exit code $LASTEXITCODE."
    }

    $decryptedJson | & python scripts/sync-coolify-envs.py --stdin --dry-run
    if ($LASTEXITCODE -ne 0) {
        throw "sync-coolify-envs.py --dry-run failed with exit code $LASTEXITCODE."
    }

    Remove-Item -Path $PlainFile -Force
    Write-Host "Done: '$EncryptedRelPath' encrypted and verified, and plaintext '$PlainRelPath' was removed."
}
finally {
    Pop-Location
}
