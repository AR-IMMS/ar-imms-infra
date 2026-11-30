#Requires -Version 7.4
$ErrorActionPreference = 'Stop'
& python "$PSScriptRoot/setup-infra.py" @args
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
