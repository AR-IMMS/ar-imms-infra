#Requires -Version 7.4
#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$AgentRepo,
    [string]$Identifier,
    [string]$ReplaceTestNode,
    [switch]$AllowNativeMutations
)
$ErrorActionPreference = 'Stop'
if (-not $AllowNativeMutations) {
    throw 'Explicit -AllowNativeMutations is required for native install and business mutations.'
}
$runnerArgs = @((Join-Path $PSScriptRoot 'run.py'), '--agent-repo',
    (Resolve-Path -LiteralPath $AgentRepo).Path, '--allow-native-mutations')
if ($Identifier) { $runnerArgs += @('--identifier', $Identifier) }
if ($ReplaceTestNode) { $runnerArgs += @('--replace-test-node', $ReplaceTestNode) }
& python @runnerArgs
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
