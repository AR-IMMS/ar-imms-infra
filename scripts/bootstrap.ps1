$ErrorActionPreference = 'Stop'

Import-Module "$PSScriptRoot/../pki/lib/Common.psm1" -Force

$stepVersion = '0.31.0'

if (-not (Get-Command step -CommandType Application -ErrorAction SilentlyContinue)) {
    Write-Host "Installing Smallstep CLI $stepVersion..."

    if (-not (Get-Command winget -ErrorAction SilentlyContinue)) {
        throw 'Winget is required to install Smallstep CLI.'
    }

    winget install `
        --id Smallstep.step `
        --exact `
        --version $stepVersion `
        --accept-package-agreements `
        --accept-source-agreements

    if ($LASTEXITCODE -ne 0) {
        throw 'Smallstep CLI installation failed.'
    }

    # Refresh PATH after installation.
    $env:Path = "$env:Path;" +
        [Environment]::GetEnvironmentVariable('Path', 'Machine') + ";" +
        [Environment]::GetEnvironmentVariable('Path', 'User')

    if (-not (Get-Command step -CommandType Application -ErrorAction SilentlyContinue)) {
        throw 'Smallstep installed but not found in PATH. Restart your terminal and rerun bootstrap.'
    }
}

step version

Write-Host 'Smallstep CLI is available.'