# Run only after the isolated deployment is rebuilt and registered.
param([string]$CoreRoot = (Join-Path $PSScriptRoot '../../../core-backend'))
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
foreach ($name in @('DURABILITY_TEST_ENABLED', 'DURABILITY_FLEET_API_ENABLED', 'DURABILITY_CRASH_TEST_ENABLED')) {
    if ([Environment]::GetEnvironmentVariable($name, 'Process') -ne 'true') {
        throw "Explicit isolated test opt-in required: $name"
    }
}
foreach ($name in @('DURABILITY_CORE_TOKEN', 'DURABILITY_READONLY_TOKEN', 'FLEET_ENROLLMENT_EVENT_KEY', 'DURABILITY_FLEET_CA_FILE')) {
    if ([string]::IsNullOrWhiteSpace([Environment]::GetEnvironmentVariable($name, 'Process'))) {
        throw "Missing test setting: $name"
    }
}
$fleet = @(docker ps --filter 'label=com.docker.compose.project=ar-imms-durability' --filter 'label=com.docker.compose.service=fleet-manager' --format '{{.ID}}')
if ($LASTEXITCODE -ne 0 -or $fleet.Count -ne 1 -or $fleet[0] -notmatch '^[a-f0-9]{12,64}$') { throw 'Expected one running isolated Fleet.' }
$image = docker inspect --format '{{.Config.Image}}' $fleet[0]
if ($LASTEXITCODE -ne 0 -or $image -ne 'ar-imms-local/fleet-manager:durability-faults') { throw 'Isolated fault image required.' }
$root = (Resolve-Path -LiteralPath $CoreRoot).Path
Push-Location $root
try {
    foreach ($suite in @('fleet-api', 'fm11b-recovery', 'fm11b-boundaries')) {
        Write-Host "RUN: $suite"
        & pnpm exec ts-node -r tsconfig-paths/register "test/integration/fleet-durability/$suite.ts"
        if ($LASTEXITCODE -ne 0) { throw "Suite failed: $suite. Preserve isolated volumes and inspect the last fixture." }
    }
    Write-Host 'FM11-B P0 batch PASS; pause visibility and real journal expiration deferred.'
} finally { Pop-Location }
