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
Import-Module "$PSScriptRoot/lib/Validation.psm1"
Assert-PkiTools
Assert-PrivateFile $PasswordFile
$PasswordFile = (Resolve-Path -LiteralPath $PasswordFile).Path
$plan = Read-PkiPlan $Config $Topology
$output = Get-PkiOutput $PSScriptRoot $Topology
$item = Get-Item -LiteralPath $output -ErrorAction Stop
if (-not $item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'Unsafe output path.' }
Assert-PkiTree $output $plan $Topology $PasswordFile
Write-Host 'All PKI checks passed.'
