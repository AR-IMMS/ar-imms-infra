param(
    [switch]$KeepRunning
)

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
$ComposeFile = Join-Path $RepoRoot "deploy\compose.discovery-bench.yaml"
$AgentRoot = Join-Path (Split-Path -Parent $RepoRoot) "telemetry-agent"

Write-Host "Validating $ComposeFile..."
docker compose -f $ComposeFile config -q
if ($LASTEXITCODE -ne 0) {
    throw "docker compose config validation failed"
}

Write-Host "Starting discovery bench stack (waiting for healthchecks)..."
docker compose -f $ComposeFile up -d --wait
if ($LASTEXITCODE -ne 0) {
    throw "Failed to start discovery bench stack"
}

try {
    docker compose -f $ComposeFile ps
    if (Test-Path $AgentRoot) {
        Write-Host "Running telemetry-agent discovery tests..."
        Push-Location $AgentRoot
        try {
            go test -v ./internal/identity/discovery/...
            if ($LASTEXITCODE -ne 0) {
                throw "telemetry-agent discovery tests failed"
            }
        } finally {
            Pop-Location
        }
    }
} finally {
    if (-not $KeepRunning) {
        Write-Host "Stopping discovery bench stack..."
        docker compose -f $ComposeFile down -v
    }
}
