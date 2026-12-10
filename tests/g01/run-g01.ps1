#Requires -Version 7.4
#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [string]$ProjectsRoot = (Split-Path -Parent (Split-Path -Parent (Split-Path -Parent $PSScriptRoot))),
    [string]$Identifier,
    [string]$ReuseTestNode,
    [switch]$UseExistingStack,
    [switch]$AllowNativeMutations,
    [switch]$KeepEnvironment,
    [switch]$SkipQualityGates,
    [string]$EvidenceRoot = (Join-Path $env:LOCALAPPDATA 'AR-IMMS\G01-Evidence')
)
$ErrorActionPreference = 'Stop'
if (-not $AllowNativeMutations) { throw 'Use -AllowNativeMutations on a disposable local test host only.' }
$runner = @('-u', (Join-Path $PSScriptRoot 'run.py'), '--projects-root', (Resolve-Path -LiteralPath $ProjectsRoot).Path, '--evidence-root', $EvidenceRoot, '--allow-native-mutations')
if ($Identifier) { $runner += @('--identifier', $Identifier) }
if ($ReuseTestNode) { $runner += @('--reuse-test-node', $ReuseTestNode) }
if ($UseExistingStack) { $runner += '--use-existing-stack' }
if ($KeepEnvironment) { $runner += '--keep-environment' }
if ($SkipQualityGates) { $runner += '--skip-quality-gates' }
& python @runner
exit $LASTEXITCODE
