#Requires -Version 7.4
$ErrorActionPreference = 'Stop'
& python "$PSScriptRoot/bootstrap.py" @args
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
