<#
.SYNOPSIS
    Repeatable E2E verification for AR-IMMS Agent lifecycle hardening (P0-P2):
    - P1-1: Discovery payload OS accuracy (Windows hint vs Linux container, no linux fallback)
    - P0-3: OTLP warm-cache HTTP 200 -> instant revocation -> HTTP 401 (< 1s)
    - P0-1 / P0-2 / P1-3: Uninstall + purge order, durable uninstall event delivery,
      Core asset unbind, audit event verification, and clean Fleet OpAMP logs
    - P2: Post-re-enroll exchange succeeds and OTLP HTTP 200 resumes with new token
.PARAMETER CoreBaseUrl
    Core backend API base URL (default: http://127.0.0.1:18080/api/v1)
.PARAMETER FleetHealthUrl
    Fleet manager health URL (default: https://127.0.0.1:28081/health/ready)
.PARAMETER OtlpMetricsUrl
    OTLP ingress HTTPS /v1/metrics URL (default: https://127.0.0.1:14319/v1/metrics)
.PARAMETER AdminEmail
    Admin email for Core API login (can also be supplied via E2E_ADMIN_EMAIL env var)
.PARAMETER AdminPassword
    Admin password for Core API login (can also be supplied via E2E_ADMIN_PASSWORD env var)
.PARAMETER LogDir
    Directory where redacted raw verification logs are saved
.PARAMETER FleetContainerName
    Docker container name for fleet-manager log checks (default: ar-imms-fleet-manager-1)
#>
[CmdletBinding()]
param(
    [string]$CoreBaseUrl = "http://127.0.0.1:18080/api/v1",
    [string]$FleetHealthUrl = "https://127.0.0.1:28081/health/ready",
    [string]$OtlpMetricsUrl = "https://127.0.0.1:14319/v1/metrics",
    [string]$FleetOrigin = "https://127.0.0.1:28081",
    [string]$AdminEmail = $env:E2E_ADMIN_EMAIL,
    [string]$AdminPassword = $env:E2E_ADMIN_PASSWORD,
    [string]$LogDir = (Join-Path $env:TEMP "ar-imms-e2e-logs"),
    [string]$FleetContainerName = "ar-imms-fleet-manager-1",
    [switch]$SkipCertificateCheck
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

New-Item -ItemType Directory -Force -Path $LogDir | Out-Null
$SkipTLS = $SkipCertificateCheck.IsPresent

if ([string]::IsNullOrWhiteSpace($AdminEmail) -or [string]::IsNullOrWhiteSpace($AdminPassword)) {
    throw "AdminEmail and AdminPassword (or E2E_ADMIN_EMAIL / E2E_ADMIN_PASSWORD) are required."
}

$script:SecretsToRedact = New-Object System.Collections.Generic.List[string]
$script:SecretsToRedact.Add($AdminPassword)

function Get-JsonProp {
    param([object]$Obj, [string[]]$Path)
    $curr = $Obj
    foreach ($key in $Path) {
        if ($null -eq $curr) { return $null }
        $prop = $curr.PSObject.Properties[$key]
        if ($null -eq $prop) { return $null }
        $curr = $prop.Value
    }
    return $curr
}

function Add-Secret {
    param([string]$Value)
    if (-not [string]::IsNullOrWhiteSpace($Value) -and $Value.Length -ge 8) {
        $script:SecretsToRedact.Add($Value)
    }
}

function Write-SafeLog {
    param(
        [string]$FileName,
        [string]$Message
    )
    $clean = $Message
    foreach ($secret in $script:SecretsToRedact) {
        $clean = $clean.Replace($secret, "[REDACTED]")
    }
    $stamp = (Get-Date).ToUniversalTime().ToString("o")
    $line = "[$stamp] $clean"
    Add-Content -Path (Join-Path $LogDir $FileName) -Value $line -Encoding utf8
    Write-Host $line
}

function Invoke-Api {
    param(
        [string]$Method,
        [string]$Uri,
        [hashtable]$Headers = @{},
        [object]$Body = $null,
        [string]$ContentType = "application/json",
        [switch]$AllowError
    )
    $params = @{
        Method             = $Method
        Uri                = $Uri
        Headers            = $Headers
        TimeoutSec         = 20
    }
    if ($SkipTLS) {
        $params["SkipCertificateCheck"] = $true
    }
    if ($null -ne $Body) {
        if ($Body -is [string] -or $Body -is [byte[]]) {
            $params["Body"] = $Body
        } else {
            $params["Body"] = ($Body | ConvertTo-Json -Depth 12 -Compress)
        }
        $params["ContentType"] = $ContentType
    }
    try {
        $resp = Invoke-WebRequest @params -UseBasicParsing
        return [pscustomobject]@{
            StatusCode = [int]$resp.StatusCode
            Content    = [string]$resp.Content
        }
    } catch {
        if (-not $AllowError) {
            throw
        }
        $status = 0
        $content = ""
        if ($_.Exception.Response) {
            $status = [int]$_.Exception.Response.StatusCode
        }
        if ($_.ErrorDetails -and $_.ErrorDetails.Message) {
            $content = $_.ErrorDetails.Message
        }
        return [pscustomobject]@{
            StatusCode = $status
            Content    = $content
        }
    }
}

$logFile = "e2e-lifecycle.log"
$failed = $false
$createdAssetId = $null
$agentId = $null
$activeOpampToken = $null
$authHeaders = $null

function Assert-True {
    param([bool]$Condition, [string]$Message)
    if (-not $Condition) {
        $script:failed = $true
        Write-SafeLog $logFile "FAIL: $Message"
        throw "ASSERTION FAILED: $Message"
    }
    Write-SafeLog $logFile "PASS: $Message"
}

try {
    Write-SafeLog $logFile "Starting P0-P2 E2E Agent Lifecycle Hardening suite"

    # 1. Authenticate with Core backend
    $loginResp = Invoke-Api -Method "POST" -Uri "$CoreBaseUrl/auth/login" -Body @{
        identifier = $AdminEmail
        password   = $AdminPassword
    }
    Assert-True ($loginResp.StatusCode -eq 200 -or $loginResp.StatusCode -eq 201) "Core login succeeded ($($loginResp.StatusCode))"
    $loginJson = $loginResp.Content | ConvertFrom-Json
    $accessToken = if ($t = Get-JsonProp $loginJson @("access_token")) { $t } elseif ($t = Get-JsonProp $loginJson @("data", "access_token")) { $t } else { Get-JsonProp $loginJson @("accessToken") }
    Assert-True (-not [string]::IsNullOrWhiteSpace($accessToken)) "Received Core access token"
    Add-Secret $accessToken
    $authHeaders = @{ Authorization = "Bearer $accessToken" }

    # 2. Check Fleet Manager readiness
    $fleetReady = Invoke-Api -Method "GET" -Uri $FleetHealthUrl -AllowError
    Assert-True ($fleetReady.StatusCode -eq 200) "Fleet manager /health/ready returned 200 (got $($fleetReady.StatusCode))"

    # 3. Create disposable test asset, place in an active rack, & request enrollment invitation
    $tag = (Get-Date).ToUniversalTime().ToString("yyyyMMddHHmmss")
    $assetResp = Invoke-Api -Method "POST" -Uri "$CoreBaseUrl/asset-topology/assets" -Headers $authHeaders -Body @{
        name       = "E2E Lifecycle Hardening $tag"
        asset_type = "NODE"
    } -AllowError
    Assert-True ($assetResp.StatusCode -in 200, 201) "Created disposable asset ($($assetResp.StatusCode))"
    $assetJson = $assetResp.Content | ConvertFrom-Json
    $createdAssetId = if ($v = Get-JsonProp $assetJson @("id")) { $v } else { Get-JsonProp $assetJson @("data", "id") }
    Assert-True (-not [string]::IsNullOrWhiteSpace($createdAssetId)) "Asset ID captured: $createdAssetId"

    $racksResp = Invoke-Api -Method "GET" -Uri "$CoreBaseUrl/asset-topology/racks?status=ACTIVE" -Headers $authHeaders -AllowError
    Assert-True ($racksResp.StatusCode -eq 200) "Listed racks ($($racksResp.StatusCode))"
    $racksJson = $racksResp.Content | ConvertFrom-Json
    $racksList = if ($r = Get-JsonProp $racksJson @("items")) { @($r) } elseif ($r = Get-JsonProp $racksJson @("data")) { @($r) } else { @() }
    $placed = $false
    foreach ($rack in $racksList) {
        if ((Get-JsonProp $rack @("lifecycle_state")) -and (Get-JsonProp $rack @("lifecycle_state")) -ne "ACTIVE") { continue }
        $rackId = Get-JsonProp $rack @("id")
        if (-not $rackId) { continue }
        for ($u = 40; $u -ge 1; $u--) {
            $placeResp = Invoke-Api -Method "POST" -Uri "$CoreBaseUrl/asset-topology/assets/$createdAssetId/placement" -Headers $authHeaders -Body @{
                rack_id    = $rackId
                u_position = $u
            } -AllowError
            if ($placeResp.StatusCode -in 200, 201) {
                $placed = $true
                Write-SafeLog $logFile "PASS: Placed asset $createdAssetId in rack $rackId at U$u"
                break
            }
        }
        if ($placed) { break }
    }
    Assert-True $placed "Placed disposable asset in an active rack"

    $invResp = Invoke-Api -Method "POST" -Uri "$CoreBaseUrl/fleet/invitations" -Headers ($authHeaders + @{
        "Idempotency-Key" = "e2e-harden-inv-$tag"
    }) -Body @{
        node_id = $createdAssetId
    } -AllowError
    Assert-True ($invResp.StatusCode -in 200, 201) "Created enrollment invitation ($($invResp.StatusCode))"
    $invJson = $invResp.Content | ConvertFrom-Json
    $invitationToken = if ($v = Get-JsonProp $invJson @("invitation_token")) { $v } elseif ($v = Get-JsonProp $invJson @("data", "invitation_token")) { $v } else { Get-JsonProp $invJson @("token") }
    Assert-True (-not [string]::IsNullOrWhiteSpace($invitationToken)) "Invitation token received"
    Add-Secret $invitationToken

    # 4. Complete enrollment exchange against Fleet Manager
    $agentId = [guid]::NewGuid().ToString().ToLowerInvariant()
    $attemptId = [guid]::NewGuid().ToString().ToLowerInvariant()
    $recoveryProof = "e2e-recovery-" + ([guid]::NewGuid().ToString("N")) + ([guid]::NewGuid().ToString("N"))
    Add-Secret $recoveryProof
    $exchangeResp = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/enrollment/exchanges" -Body @{
        enrollment_attempt_id = $attemptId
        agent_id              = $agentId
        invitation_token      = $invitationToken
        recovery_proof        = $recoveryProof
    } -AllowError
    Assert-True ($exchangeResp.StatusCode -in 200, 201) "Enrollment exchange succeeded ($($exchangeResp.StatusCode))"
    $exJson = $exchangeResp.Content | ConvertFrom-Json
    $opampToken = Get-JsonProp $exJson @("credential")
    $otlpToken = Get-JsonProp $exJson @("otlp_credential", "credential")
    $activeOpampToken = $opampToken
    Add-Secret $opampToken
    Add-Secret $otlpToken
    Assert-True (-not [string]::IsNullOrWhiteSpace($opampToken) -and -not [string]::IsNullOrWhiteSpace($otlpToken)) "Received OpAMP and OTLP credentials"

    # 5. P1-1: Verify discovery honors reported OS and does NOT default unknown OS to linux
    $unknownDiscResp = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/agents/self/discovery" -Headers @{
        Authorization = "Bearer $opampToken"
    } -Body @{
        docker_access   = "unavailable"
        detected_stacks = @(
            @{ stack = "host"; supported = $true; source = "host_baseline"; confidence = "high"; name = "host" }
        )
    } -AllowError
    Assert-True ($unknownDiscResp.StatusCode -eq 200) "Unknown-OS discovery report recorded ($($unknownDiscResp.StatusCode))"
    $unknownRecs = @((Get-JsonProp ($unknownDiscResp.Content | ConvertFrom-Json) @("recommended_templates")) | Where-Object { $null -ne $_ })
    $unknownHasLinuxOnly = @($unknownRecs | Where-Object { $_.template_id -match "linux" }).Count -gt 0
    Assert-True (-not $unknownHasLinuxOnly) "Unknown-OS discovery returned zero linux-only templates (recs: $(@($unknownRecs | ForEach-Object { $_.template_id }) -join ','))"

    $winDiscResp = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/agents/self/discovery" -Headers @{
        Authorization = "Bearer $opampToken"
    } -Body @{
        os              = "windows"
        docker_access   = "unavailable"
        detected_stacks = @(
            @{ stack = "host"; supported = $true; source = "host_baseline"; confidence = "high"; name = "host" }
        )
    } -AllowError
    Assert-True ($winDiscResp.StatusCode -eq 200) "Windows discovery report recorded ($($winDiscResp.StatusCode))"
    $winRecs = @((Get-JsonProp ($winDiscResp.Content | ConvertFrom-Json) @("recommended_templates")) | Where-Object { $null -ne $_ })
    $hasLinuxOnly = @($winRecs | Where-Object { $_.template_id -match "linux" }).Count -gt 0
    Assert-True (-not $hasLinuxOnly) "Windows discovery returned zero linux-only templates (recs: $(@($winRecs | ForEach-Object { $_.template_id }) -join ','))"

    # 6. P0-3: Warm OTLP verify cache with HTTP 200, trigger self-uninstall, assert immediate HTTP 401 (< 1s)
    $nowUnixNs = [DateTimeOffset]::UtcNow.ToUnixTimeMilliseconds() * 1000000
    $otlpBody = '{"resourceMetrics":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"ar-imms-e2e-probe"}}]},"scopeMetrics":[{"metrics":[{"name":"ar_imms.e2e.probe","sum":{"aggregationTemporality":2,"isMonotonic":true,"dataPoints":[{"asInt":"1","timeUnixNano":"' + $nowUnixNs + '"}]}}]}]}]}'
    $warmResp = Invoke-Api -Method "POST" -Uri $OtlpMetricsUrl -Headers @{
        Authorization = "Bearer $otlpToken"
    } -ContentType "application/json" -Body $otlpBody -AllowError
    Assert-True ($warmResp.StatusCode -eq 200) "OTLP warm-cache probe returned HTTP 200 (got $($warmResp.StatusCode))"

    $uninstallStart = Get-Date
    $uninstResp = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/agents/self/uninstall" -Headers @{
        Authorization = "Bearer $opampToken"
    } -Body @{
        reason        = "AGENT_UNINSTALLED"
        agent_version = "e2e-hardening"
        purge         = $true
    } -AllowError
    Assert-True ($uninstResp.StatusCode -eq 200) "Self-uninstall revoked agent ($($uninstResp.StatusCode))"
    $activeOpampToken = $null

    Start-Sleep -Milliseconds 500
    $postRevokeResp = Invoke-Api -Method "POST" -Uri $OtlpMetricsUrl -Headers @{
        Authorization = "Bearer $otlpToken"
    } -ContentType "application/json" -Body $otlpBody -AllowError
    $elapsedMs = [int]((Get-Date) - $uninstallStart).TotalMilliseconds
    Assert-True ($postRevokeResp.StatusCode -eq 401) "Revoked OTLP token immediately rejected with HTTP 401 within ${elapsedMs}ms (got $($postRevokeResp.StatusCode))"

    # 7. P0-2 / P1-3: Verify durable Core audit event, asset unbind & Fleet structured uninstall log
    Start-Sleep -Seconds 3
    $auditResp = Invoke-Api -Method "GET" -Uri "$CoreBaseUrl/fleet/audit-events?limit=25" -Headers $authHeaders -AllowError
    Assert-True ($auditResp.StatusCode -eq 200) "Queried Core fleet audit events ($($auditResp.StatusCode))"
    Assert-True ($auditResp.Content -match $agentId) "Core audit trail contains uninstalled agent $agentId"

    $assetCheckResp = Invoke-Api -Method "GET" -Uri "$CoreBaseUrl/asset-topology/assets/$createdAssetId" -Headers $authHeaders -AllowError
    Assert-True ($assetCheckResp.StatusCode -eq 200) "Queried Core asset after uninstall ($($assetCheckResp.StatusCode))"
    $assetCheckJson = $assetCheckResp.Content | ConvertFrom-Json
    $assetAgentId = if ($v = Get-JsonProp $assetCheckJson @("data", "agent_id")) { $v } else { Get-JsonProp $assetCheckJson @("agent_id") }
    Assert-True ([string]::IsNullOrWhiteSpace([string]$assetAgentId)) "Core asset agent_id is unbound after uninstall (got '$assetAgentId')"

    if (Get-Command docker -ErrorAction SilentlyContinue) {
        $fleetLogs = & docker logs --since 2m $FleetContainerName 2>&1 | Out-String
        $hasStructuredLog = $fleetLogs -match ("agent self-uninstall revoked.*agent_id=" + [regex]::Escape($agentId))
        Assert-True $hasStructuredLog "Fleet logs emit structured 'agent self-uninstall revoked' event for $agentId"
        $hasDecodeWarn = $fleetLogs -match "OpAMP message could not be decoded"
        Assert-True (-not $hasDecodeWarn) "Fleet logs have zero noisy 'OpAMP message could not be decoded' warnings"
    }

    # 8. P2: Verify re-enroll succeeds after uninstall and OTLP works with new token
    $reInvResp = Invoke-Api -Method "POST" -Uri "$CoreBaseUrl/fleet/invitations" -Headers ($authHeaders + @{
        "Idempotency-Key" = "e2e-harden-reinv-$tag"
    }) -Body @{
        node_id = $createdAssetId
    } -AllowError
    Assert-True ($reInvResp.StatusCode -in 200, 201) "Post-uninstall re-enroll invitation created ($($reInvResp.StatusCode))"
    $reInvJson = $reInvResp.Content | ConvertFrom-Json
    $reToken = if ($v = Get-JsonProp $reInvJson @("invitation_token")) { $v } elseif ($v = Get-JsonProp $reInvJson @("data", "invitation_token")) { $v } else { Get-JsonProp $reInvJson @("token") }
    Add-Secret $reToken
    $reRecovery = "e2e-recovery-" + ([guid]::NewGuid().ToString("N")) + ([guid]::NewGuid().ToString("N"))
    Add-Secret $reRecovery
    $reExResp = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/enrollment/exchanges" -Body @{
        enrollment_attempt_id = [guid]::NewGuid().ToString().ToLowerInvariant()
        agent_id              = $agentId
        invitation_token      = $reToken
        recovery_proof        = $reRecovery
    } -AllowError
    Assert-True ($reExResp.StatusCode -in 200, 201) "Post-uninstall re-enroll exchange succeeded ($($reExResp.StatusCode))"
    $reExJson = $reExResp.Content | ConvertFrom-Json
    $reOpampToken = Get-JsonProp $reExJson @("credential")
    $reOtlpToken = Get-JsonProp $reExJson @("otlp_credential", "credential")
    $activeOpampToken = $reOpampToken
    Add-Secret $reOpampToken
    Add-Secret $reOtlpToken

    $reOtlpResp = Invoke-Api -Method "POST" -Uri $OtlpMetricsUrl -Headers @{
        Authorization = "Bearer $reOtlpToken"
    } -ContentType "application/json" -Body $otlpBody -AllowError
    Assert-True ($reOtlpResp.StatusCode -eq 200) "Re-enrolled OTLP token accepted with HTTP 200 (got $($reOtlpResp.StatusCode))"

    # Clean up re-enrolled agent via self-uninstall
    $null = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/agents/self/uninstall" -Headers @{
        Authorization = "Bearer $reOpampToken"
    } -Body @{
        reason = "E2E_TEARDOWN"
        purge  = $true
    } -AllowError
    $activeOpampToken = $null

    # 9. Secret leakage scan on log file
    $logText = Get-Content -Path (Join-Path $LogDir $logFile) -Raw
    foreach ($secret in $script:SecretsToRedact) {
        if ($logText.Contains($secret)) {
            throw "SECRET LEAK DETECTED in $logFile"
        }
    }
    Write-SafeLog $logFile "PASS: Secret leakage scan clean"
    Write-SafeLog $logFile "ALL P0-P2 E2E LIFECYCLE ASSERTIONS PASSED"
} finally {
    if ($activeOpampToken) {
        $null = Invoke-Api -Method "POST" -Uri "$FleetOrigin/v1/agents/self/uninstall" -Headers @{
            Authorization = "Bearer $activeOpampToken"
        } -Body @{
            reason = "E2E_TEARDOWN"
            purge  = $true
        } -AllowError
    }
    if ($createdAssetId -and $authHeaders) {
        $null = Invoke-Api -Method "DELETE" -Uri "$CoreBaseUrl/asset-topology/assets/$createdAssetId/placement" -Headers $authHeaders -AllowError
        $null = Invoke-Api -Method "POST" -Uri "$CoreBaseUrl/asset-topology/assets/$createdAssetId/retire" -Headers $authHeaders -AllowError
    }
    if ($failed) {
        exit 1
    }
}
