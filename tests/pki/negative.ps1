#Requires -Version 7.4
# Windows PKI negative acceptance tests. Run from tests/pki/negative.ps1.
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$repo = (Resolve-Path "$PSScriptRoot/../..").Path
Import-Module "$repo/pki/lib/Common.psm1" -Force
Assert-PkiTools -Provision
$temp = Join-Path ([IO.Path]::GetTempPath()) ('ar-imms-pki-negative-' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $temp

function Get-TreeDigest([string]$Directory) {
    @(Get-ChildItem -LiteralPath $Directory -Recurse -File | Sort-Object FullName | ForEach-Object {
        "$([IO.Path]::GetRelativePath($Directory, $_.FullName)):$((Get-FileHash -LiteralPath $_.FullName).Hash)"
    }) -join "`n"
}

function Assert-Rejected([string]$Name, [scriptblock]$Action, [string]$Expected) {
    $failure = $null
    try { & $Action | Out-Host } catch { $failure = $_ }
    if ($null -eq $failure) { throw "FAIL $Name : operation unexpectedly succeeded." }
    if ($failure.Exception.Message -notmatch $Expected) {
        throw "FAIL $Name : unexpected rejection: $($failure.Exception.Message)"
    }
    Write-Host "PASS $Name : rejected as expected"
}

function Invoke-Case([string]$Name, [scriptblock]$Mutation, [string]$Expected) {
    # Restore the same known-good fixture before each test.
    if (Test-Path -LiteralPath $output) { Remove-Item -LiteralPath $output -Recurse -Force }
    Copy-Item -LiteralPath $baseline -Destination $output -Recurse
    & $validate -Topology three -PasswordFile $password | Out-Null
    & $Mutation
    Assert-Rejected $Name { & $validate -Topology three -PasswordFile $password } $Expected
}

function Replace-FleetLeaf([string]$Issuer, [string]$Role, [string[]]$Sans, [string]$CN, [string]$Lifetime = '2160h') {
    $base = Join-Path $output 'fleet/server'
    $ca = Join-Path $output "ca/$Issuer/root"
    Remove-Item -LiteralPath "$base.crt","$base.key" -Force
    $arguments = @('certificate','create',$CN,"$base.crt","$base.key",'--template',"$temp/pki/profiles/$Role.json",'--ca',"$ca.crt",'--ca-key',"$ca.key",'--ca-password-file',$password,'--kty','EC','--curve','P-256','--not-after',$Lifetime,'--no-password','--insecure')
    foreach ($san in $Sans) { $arguments += @('--san',$san) }
    Invoke-Native step $arguments | Out-Null
}

try {
    Protect-PkiDirectory $temp
    Copy-Item -LiteralPath "$repo/pki" -Destination "$temp/pki" -Recurse
    $password = Join-Path $temp 'root.pass'
    [IO.File]::WriteAllText($password,[Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(32)))
    $validate = "$temp/pki/validate.ps1"
    $provision = "$temp/pki/provision.ps1"
    & $provision -Topology three -PasswordFile $password
    & $validate -Topology three -PasswordFile $password
    $output = Get-PkiOutput "$temp/pki" three
    $baseline = Join-Path $temp 'baseline'
    Copy-Item -LiteralPath $output -Destination $baseline -Recurse
    $plan = Read-PkiPlan "$temp/pki/config.example.json" three
    $fleet = @($plan.identities | Where-Object { $_.id -eq 'fleetServer' })[0]
    $sans = [string[]]$fleet.sans
    $cn = [string]$fleet.commonName

    Invoke-Case 'N01 mismatched private key' {
        Copy-Item -LiteralPath "$output/ingress/server.key" -Destination "$output/fleet/server.key" -Force
    } 'Key mismatch:'
    Invoke-Case 'N02 wrong SAN' {
        Replace-FleetLeaf fleet server @('wrong.example.invalid') $cn
    } 'SAN set mismatch:'
    Invoke-Case 'N03 wrong CN' {
        Replace-FleetLeaf fleet server $sans 'wrong-identity'
    } 'Unexpected subject:'
    Invoke-Case 'N04 wrong EKU' {
        Replace-FleetLeaf fleet client @() $cn
    } 'Incorrect EKU:'
    Invoke-Case 'N05 wrong server issuer (Ingress CA)' {
        Replace-FleetLeaf ingress server $sans $cn
    } 'openssl failed \(exit [1-9][0-9]*\)'
    Invoke-Case 'N06 wrong server issuer (Client CA)' {
        Replace-FleetLeaf client server $sans $cn
    } 'openssl failed \(exit [1-9][0-9]*\)'
    Invoke-Case 'N07 renewal threshold (1h leaf)' {
        Replace-FleetLeaf fleet server $sans $cn '1h'
    } 'openssl failed \(exit [1-9][0-9]*\)'
    Invoke-Case 'N08 plaintext root key' {
        $base = "$output/ca/fleet/root"
        Invoke-Native openssl @('pkey','-in',"$base.key",'-passin',"file:$password",'-out',"$base.plain") | Out-Null
        Move-Item -LiteralPath "$base.plain" -Destination "$base.key" -Force
    } 'Root key is not encrypted:'

    # Refuse to replace damaged published PKI, even on repeat provision.
    Invoke-Case 'N09 damaged certificate' {
        [IO.File]::WriteAllText("$output/fleet/server.crt",'invalid certificate')
    } 'openssl failed \(exit [1-9][0-9]*\)'
    $before = Get-TreeDigest $output
    Assert-Rejected 'N10 repeat provision of damaged PKI' { & $provision -Topology three -PasswordFile $password } 'openssl failed \(exit [1-9][0-9]*\)'
    if ($before -cne (Get-TreeDigest $output)) { throw 'FAIL N10: damaged PKI was modified.' }
    Write-Host 'PASS N10: existing artifacts unchanged'

    Remove-Item -LiteralPath $output -Recurse -Force
    Copy-Item -LiteralPath $baseline -Destination $output -Recurse
    & $validate -Topology three -PasswordFile $password
    Write-Host 'PASS: all 10 negative cases; restored baseline valid.'
} finally {
    Remove-Item -LiteralPath $temp -Recurse -Force
}
