#Requires -Version 7.4
# Real Smallstep acceptance smoke test; isolated temporary tree.
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path "$PSScriptRoot/../..").Path
Import-Module "$root/pki/lib/Common.psm1"
Assert-PkiTools -Provision
$temp = Join-Path ([IO.Path]::GetTempPath()) ('ar-imms-pki-test-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $temp
try {
    Protect-PkiDirectory $temp
    Copy-Item -LiteralPath "$root/pki" -Destination "$temp/pki" -Recurse
    $password = Join-Path $temp 'root.pass'
    [IO.File]::WriteAllText($password,[Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(32)))
    foreach ($topology in @('single','dual','three')) {
        & "$temp/pki/provision.ps1" -Topology $topology -PasswordFile $password
        & "$temp/pki/validate.ps1" -Topology $topology -PasswordFile $password
        $output = Get-PkiOutput "$temp/pki" $topology
        $before = (Get-ChildItem -LiteralPath $output -Recurse -File | Sort-Object FullName | Get-FileHash | ForEach-Object Hash) -join ','
        & "$temp/pki/provision.ps1" -Topology $topology -PasswordFile $password
        $after = (Get-ChildItem -LiteralPath $output -Recurse -File | Sort-Object FullName | Get-FileHash | ForEach-Object Hash) -join ','
        if ($before -cne $after) { throw 'Repeat provision changed certificate material.' }
        if ($topology -ne 'single') {
            $null = & openssl verify -trusted "$output/ca/client/root.crt" "$output/fleet/server.crt" 2>$null
            if ($LASTEXITCODE -eq 0) { throw 'Client CA accepted for server.' }
        }
        if ($topology -eq 'three') {
            $null = & openssl verify -trusted "$output/ca/fleet/root.crt" "$output/ingress/server.crt" 2>$null
            if ($LASTEXITCODE -eq 0) { throw 'Fleet CA accepted for Ingress.' }
        }
        Write-Host "PASS: $topology real issuance and idempotency"
    }
} finally { Remove-Item -LiteralPath $temp -Recurse -Force }
