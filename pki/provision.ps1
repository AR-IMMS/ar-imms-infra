#Requires -Version 7.4
[CmdletBinding()]
param(
    [string]$Config = "$PSScriptRoot/config.example.json",
    [ValidateSet('single','dual','three')][string]$Topology = 'single',
    [Parameter(Mandatory)][string]$PasswordFile
)
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
Import-Module "$PSScriptRoot/lib/Common.psm1"
Import-Module "$PSScriptRoot/lib/Issue.psm1"
Import-Module "$PSScriptRoot/lib/Validation.psm1"
Assert-PkiTools -Provision
Assert-PrivateFile $PasswordFile
$PasswordFile = (Resolve-Path -LiteralPath $PasswordFile).Path
if ((Get-Item -LiteralPath $PasswordFile).Length -eq 0) { throw 'Password file is empty.' }
$plan = Read-PkiPlan $Config $Topology
$output = Get-PkiOutput $PSScriptRoot $Topology
if (Test-Path -LiteralPath $output) {
    $item = Get-Item -LiteralPath $output
    if (-not $item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'Unsafe output path.' }
    Assert-PkiTree $output $plan $Topology $PasswordFile
    Write-Host 'Existing PKI validated; no changes made.'
    return
}
$parent = Split-Path $output
$null = New-Item -ItemType Directory -Force -Path $parent
if ((Get-Item -LiteralPath $parent).Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Unsafe generated directory.' }
$stage = Join-Path $parent ('.pki-stage.' + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $stage
try {
    Protect-PkiDirectory $stage
    foreach ($name in $plan.roots) {
        New-PkiRoot (Get-RootBase $stage $name $Topology) $name $plan.rootValidityHours $PasswordFile $PSScriptRoot
    }
    foreach ($identity in $plan.identities) {
        New-PkiLeaf $stage $identity $plan.leafValidityHours $PasswordFile $PSScriptRoot $Topology
    }
    Assert-PkiTree $stage $plan $Topology $PasswordFile
    # Directory.Move fails if another process has already published the target.
    [IO.Directory]::Move($stage,$output)
    Write-Host "PKI created: $output"
} finally {
    if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force }
}
