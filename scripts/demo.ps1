<#
.SYNOPSIS
  Controller script for the AR-IMMS real mini-chaos 5-7 minute demo stack.
.DESCRIPTION
  Manages edge-probe (edge-worker, edge-gateway, edge-loadgen) + toxiproxy wired
  into the local AR-IMMS observability stack (otel-gateway -> Tempo/Prometheus/Loki
  -> Grafana -> core-backend). Never prints tokens or passwords.
.EXAMPLE
  .\scripts\demo.ps1 up
  .\scripts\demo.ps1 start-disk
  .\scripts\demo.ps1 status
  .\scripts\demo.ps1 recover
  .\scripts\demo.ps1 start-spike
  .\scripts\demo.ps1 start-netlag
  .\scripts\demo.ps1 reset
  .\scripts\demo.ps1 down
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0, Mandatory = $true)]
    [ValidateSet('up', 'down', 'status', 'start-spike', 'start-disk', 'start-netlag', 'recover', 'reset')]
    [string]$Action,

    [string]$CoreUrl = 'http://127.0.0.1:18080',
    [string]$GrafanaUrl = 'http://127.0.0.1:13000',
    [string]$ChaosUrl = 'http://127.0.0.1:19091',
    [string]$GatewayUrl = 'http://127.0.0.1:18085',
    [string]$LoadgenUrl = 'http://127.0.0.1:18095',
    [string]$ToxiproxyUrl = 'http://127.0.0.1:18474',
    [string]$HostName = 'srv-api-prod-01',
    [string]$AdminEmail = 'it-admin@example.test',
    [string]$AdminPassword = 'itadmin@12121',
    [switch]$CleanWindows
)

$ErrorActionPreference = 'Stop'

$InfraRoot = Resolve-Path (Join-Path $PSScriptRoot '..')
$DeployDir = Join-Path $InfraRoot 'deploy'
$EnvFile = Join-Path $DeployDir '.env'
$TicketEnvFile = Join-Path $DeployDir 'env\ticket.env'
$ProjectName = 'ar-imms'

function Read-EnvValue {
    param([string]$Path, [string]$Key)
    if (-not (Test-Path $Path)) { return '' }
    foreach ($line in Get-Content -Path $Path -ErrorAction SilentlyContinue) {
        if ($line -match "^\s*$([regex]::Escape($Key))=(.*)$") {
            return $Matches[1].Trim().Trim('"').Trim("'")
        }
    }
    return ''
}

function Get-CoreToken {
    $body = @{ identifier = $AdminEmail; password = $AdminPassword } | ConvertTo-Json -Compress
    $resp = Invoke-RestMethod -Method Post -Uri "$CoreUrl/api/v1/auth/login" -ContentType 'application/json' -Body $body -TimeoutSec 15
    if ($resp.data -and $resp.data.access_token) { return [string]$resp.data.access_token }
    if ($resp.access_token) { return [string]$resp.access_token }
    throw "Unable to extract access_token from $CoreUrl/api/v1/auth/login"
}

function Resolve-DemoAsset {
    param([string]$Token, [string]$PreferredName)
    $headers = @{ Authorization = "Bearer $Token" }
    $resp = Invoke-RestMethod -Method Get -Uri "$CoreUrl/api/v1/asset-topology/assets?page_size=50" -Headers $headers -TimeoutSec 15
    $assets = @($resp.data)
    if ($assets.Count -eq 0) {
        throw "No assets found in core-backend topology ($CoreUrl)."
    }
    $target = $assets | Where-Object { $_.lifecycle_state -eq 'ACTIVE' -and $_.name -eq $PreferredName } | Select-Object -First 1
    if (-not $target) {
        $target = $assets | Where-Object { $_.lifecycle_state -eq 'ACTIVE' } | Select-Object -First 1
    }
    if (-not $target) {
        $target = $assets | Select-Object -First 1
    }
    return $target
}

function Ensure-DemoAssetMetadata {
    param([string]$Token, [object]$Asset)
    $headers = @{ Authorization = "Bearer $Token" }
    $assetId = [string]$Asset.id

    $qrCode = ''
    try {
        $qrResp = Invoke-RestMethod -Method Get -Uri "$CoreUrl/api/v1/asset-topology/assets/$assetId/qr" -Headers $headers -TimeoutSec 10
        $qrData = if ($qrResp.data) { $qrResp.data } else { $qrResp }
        $qrCode = [string]($qrData.qr_code ?? $qrData.qr_value ?? $qrData.code ?? '')
    } catch {
        $status = $null
        if ($_.Exception.Response) { $status = [int]$_.Exception.Response.StatusCode }
        if ($status -eq 404) {
            try {
                $qrResp = Invoke-RestMethod -Method Post -Uri "$CoreUrl/api/v1/asset-topology/assets/$assetId/qr" -Headers $headers -ContentType 'application/json' -Body '{}' -TimeoutSec 10
                $qrData = if ($qrResp.data) { $qrResp.data } else { $qrResp }
                $qrCode = [string]($qrData.qr_code ?? $qrData.qr_value ?? $qrData.code ?? '')
                Write-Host "[QR] Assigned opaque QR mapping for $($Asset.name)"
            } catch {
                Write-Warning "[QR] Could not assign QR mapping for $assetId`: $($_.Exception.Message)"
            }
        }
    }

    try {
        $js = "const r = db.asset_topology_assets.updateOne({ id: '$assetId', 'labels.node_id': { `$exists: false } }, { `$set: { 'labels.node_id': '$assetId' } }); print(r.modifiedCount);"
        $mod = & docker exec ar-imms-mongodb-1 mongosh --quiet "mongodb://127.0.0.1:27017/ar_imms_core" --eval $js 2>$null
        if ($mod -and $mod.Trim() -eq '1') {
            Write-Host "[Asset] Set labels.node_id=$assetId on $($Asset.name)"
        }
    } catch {
        Write-Warning "[Asset] Could not ensure labels.node_id via mongosh: $($_.Exception.Message)"
    }
    return $qrCode
}

function Get-GrafanaHeaders {
    $token = Read-EnvValue -Path $EnvFile -Key 'GRAFANA_API_TOKEN'
    if ($token) {
        return @{ Authorization = "Bearer $token"; Accept = 'application/json'; 'X-Disable-Provenance' = 'true' }
    }
    $user = Read-EnvValue -Path $EnvFile -Key 'GRAFANA_ADMIN_USER'
    if (-not $user) { $user = 'admin' }
    $pass = Read-EnvValue -Path $EnvFile -Key 'GRAFANA_ADMIN_PASSWORD'
    if (-not $pass) {
        $pass = $env:GRAFANA_ADMIN_PASSWORD
    }
    $bytes = [System.Text.Encoding]::UTF8.GetBytes("${user}:${pass}")
    $b64 = [Convert]::ToBase64String($bytes)
    return @{ Authorization = "Basic $b64"; Accept = 'application/json'; 'X-Disable-Provenance' = 'true' }
}

function Ensure-GrafanaFolder {
    param([hashtable]$Headers, [string]$Title)
    $rawFolders = (Invoke-WebRequest -Method Get -Uri "$GrafanaUrl/api/folders" -Headers $Headers -TimeoutSec 15 -UseBasicParsing).Content
    $folders = @($rawFolders | ConvertFrom-Json)
    $found = $folders | Where-Object { $_.title -eq $Title } | Select-Object -First 1
    if ($found -and $found.uid) { return [string]$found.uid }
    $created = Invoke-RestMethod -Method Post -Uri "$GrafanaUrl/api/folders" -Headers $Headers -ContentType 'application/json' -Body (@{ title = $Title } | ConvertTo-Json -Compress) -TimeoutSec 15
    return [string]$created.uid
}

function Sync-DemoGrafanaRules {
    $headers = Get-GrafanaHeaders
    $folderUid = Ensure-GrafanaFolder -Headers $headers -Title 'AR-IMMS Alerts'
    $groupName = 'ar-imms-baseline-rules'
    $rawRules = (Invoke-WebRequest -Method Get -Uri "$GrafanaUrl/api/v1/provisioning/alert-rules" -Headers $headers -TimeoutSec 15 -UseBasicParsing).Content
    $existing = @($rawRules | ConvertFrom-Json)
    $byUid = @{}
    foreach ($item in $existing) {
        if ($item.uid) { $byUid[$item.uid] = $item }
    }

    $enospcUid = 'arimms_storage_disk_enospc'
    $enospcPayload = [ordered]@{
        uid          = $enospcUid
        orgID        = 1
        folderUID    = $folderUid
        ruleGroup    = $groupName
        title        = 'Storage Disk Space Exhausted (ENOSPC)'
        condition    = 'C'
        for          = '20s'
        noDataState  = 'OK'
        execErrState = 'OK'
        isPaused     = $false
        labels       = @{ signal_class = 'log'; severity = 'critical' }
        annotations  = @{ summary = 'Storage disk space exhausted (ENOSPC) on {{ $labels.host_name }} ({{ $labels.service_name }})' }
        data         = @(
            @{
                refId             = 'A'
                relativeTimeRange = @{ from = 60; to = 0 }
                datasourceUid     = 'loki'
                model             = @{
                    expr      = 'sum by (node_id, service_name, host_name) (count_over_time({service_name=~".+", host_name=~".+"} |~ "(?i)(no space left on device|enospc|read-only file system)" [45s]))'
                    queryType = 'instant'
                    refId     = 'A'
                }
            },
            @{
                refId             = 'B'
                relativeTimeRange = @{ from = 60; to = 0 }
                datasourceUid     = '__expr__'
                model             = @{
                    type       = 'reduce'
                    expression = 'A'
                    reducer    = 'last'
                    settings   = @{ mode = 'dropNN' }
                    refId      = 'B'
                }
            },
            @{
                refId             = 'C'
                relativeTimeRange = @{ from = 60; to = 0 }
                datasourceUid     = '__expr__'
                model             = @{
                    type       = 'threshold'
                    expression = 'B'
                    conditions = @(@{ evaluator = @{ type = 'gt'; params = @(2) } })
                    refId      = 'C'
                }
            }
        )
    }

    if (-not $byUid.ContainsKey($enospcUid)) {
        Invoke-RestMethod -Method Post -Uri "$GrafanaUrl/api/v1/provisioning/alert-rules" -Headers $headers -ContentType 'application/json' -Body ($enospcPayload | ConvertTo-Json -Depth 12) -TimeoutSec 15 | Out-Null
        Write-Host "[Grafana] Seeded rule $enospcUid (for=20s, noDataState=OK)"
    } else {
        $cur = $byUid[$enospcUid]
        if ($cur.provenance -ne 'file') {
            Invoke-RestMethod -Method Put -Uri "$GrafanaUrl/api/v1/provisioning/alert-rules/$enospcUid" -Headers $headers -ContentType 'application/json' -Body ($enospcPayload | ConvertTo-Json -Depth 12) -TimeoutSec 15 | Out-Null
            Write-Host "[Grafana] Updated rule $enospcUid (for=20s, noDataState=OK)"
        }
    }

    $fastRules = @('arimms_service_error_rate_high', 'arimms_service_latency_p95_high', 'arimms_service_error_log_burst')
    foreach ($uid in $fastRules) {
        if (-not $byUid.ContainsKey($uid)) { continue }
        $r = $byUid[$uid]
        if ($r.provenance -eq 'file') {
            Write-Warning "[Grafana] Rule $uid has provenance=file; skipping fast demo tuning."
            continue
        }
        $payload = [ordered]@{
            uid          = $r.uid
            orgID        = $r.orgID
            folderUID    = $r.folderUID
            ruleGroup    = $r.ruleGroup
            title        = $r.title
            condition    = $r.condition
            data         = $r.data
            noDataState  = 'OK'
            execErrState = 'OK'
            for          = '20s'
            annotations  = $r.annotations
            labels       = $r.labels
            isPaused     = [bool]$r.isPaused
        }
        if ($r.keep_firing_for) { $payload['keep_firing_for'] = $r.keep_firing_for }
        Invoke-RestMethod -Method Put -Uri "$GrafanaUrl/api/v1/provisioning/alert-rules/$uid" -Headers $headers -ContentType 'application/json' -Body ($payload | ConvertTo-Json -Depth 12) -TimeoutSec 15 | Out-Null
        Write-Host "[Grafana] Tuned $uid -> for=20s, noDataState=OK"
    }

    $encFolder = [uri]::EscapeDataString($folderUid)
    $encGroup = [uri]::EscapeDataString($groupName)
    $groupUri = "$GrafanaUrl/api/v1/provisioning/folder/$encFolder/rule-groups/$encGroup"
    $group = Invoke-RestMethod -Method Get -Uri $groupUri -Headers $headers -TimeoutSec 15
    if ([int]$group.interval -ne 20) {
        $group.interval = 20
        try {
            Invoke-RestMethod -Method Put -Uri $groupUri -Headers $headers -ContentType 'application/json' -Body ($group | ConvertTo-Json -Depth 12) -TimeoutSec 15 | Out-Null
            Write-Host "[Grafana] Group $groupName evaluation interval set to 20s"
        } catch {
            Write-Warning "[Grafana] Could not change group interval for $groupName (keeping existing interval): $($_.Exception.Message)"
        }
    }
}

function Invoke-DemoCompose {
    param([string[]]$ComposeArgs)
    $cmdArgs = @('compose', '--project-name', $ProjectName, '--env-file', $EnvFile)
    if (Test-Path $TicketEnvFile) {
        $cmdArgs += @('--env-file', $TicketEnvFile)
    }
    $cmdArgs += @(
        '-f', (Join-Path $DeployDir 'compose.yaml'),
        '-f', (Join-Path $DeployDir 'compose.local.yaml'),
        '-f', (Join-Path $DeployDir 'compose.demo.yaml')
    )
    $cmdArgs += $ComposeArgs
    & docker @cmdArgs
    if ($LASTEXITCODE -ne 0) {
        throw "docker compose exited with code $LASTEXITCODE"
    }
}

$ToxiproxyHeaders = @{ 'User-Agent' = 'ar-imms-demo/1.0' }

function Wait-HttpOk {
    param([string]$Name, [string]$Url, [int]$TimeoutSeconds = 60, [hashtable]$Headers = @{})
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        try {
            $resp = Invoke-WebRequest -Method Get -Uri $Url -Headers $Headers -TimeoutSec 5 -UseBasicParsing
            if ($resp.StatusCode -ge 200 -and $resp.StatusCode -lt 300) {
                Write-Host "[OK] $Name -> $Url"
                return
            }
        } catch {
            Start-Sleep -Seconds 2
        }
    }
    throw "Timed out waiting for $Name ($Url)"
}

function Set-LoadgenProfile {
    param([hashtable]$Profile)
    $body = $Profile | ConvertTo-Json -Compress
    Invoke-RestMethod -Method Put -Uri "$LoadgenUrl/control/profile" -ContentType 'application/json' -Body $body -TimeoutSec 10 | Out-Null
}

function Invoke-Recover {
    foreach ($hook in @('disk', 'latency', 'memory-leak')) {
        try {
            Invoke-RestMethod -Method Delete -Uri "$ChaosUrl/chaos/$hook" -TimeoutSec 10 | Out-Null
        } catch {
            Write-Warning "Could not clear chaos hook '$hook': $($_.Exception.Message)"
        }
    }
    try {
        $toxics = @(Invoke-RestMethod -Method Get -Uri "$ToxiproxyUrl/proxies/edge-worker/toxics" -Headers $ToxiproxyHeaders -TimeoutSec 10)
        foreach ($t in $toxics) {
            if ($t.name) {
                Invoke-RestMethod -Method Delete -Uri "$ToxiproxyUrl/proxies/edge-worker/toxics/$($t.name)" -Headers $ToxiproxyHeaders -TimeoutSec 10 | Out-Null
            }
        }
    } catch {
        Write-Warning "Could not clear toxiproxy toxics: $($_.Exception.Message)"
    }
    try {
        Invoke-RestMethod -Method Delete -Uri "$LoadgenUrl/control/profile" -TimeoutSec 10 | Out-Null
    } catch {
        Write-Warning "Could not reset loadgen profile: $($_.Exception.Message)"
    }
    Write-Host "[RECOVER] All chaos hooks, toxiproxy toxics, and loadgen overrides cleared."
    Write-Host "          Telemetry is returning to healthy baseline (2 RPS, 0% fail)."
    Write-Host "          Grafana demo alerts auto-resolve within ~30-60s."
}

switch ($Action) {
    'up' {
        $token = Get-CoreToken
        $asset = Resolve-DemoAsset -Token $token -PreferredName $HostName
        $env:DEMO_NODE_ID = [string]$asset.id
        $env:DEMO_HOST_NAME = [string]$asset.name
        Write-Host "[Asset] Linking demo workload to ACTIVE asset: $($asset.name) ($($asset.id))"
        $qrCode = Ensure-DemoAssetMetadata -Token $token -Asset $asset

        Invoke-DemoCompose @('up', '-d', '--build', 'toxiproxy', 'edge-worker', 'edge-gateway', 'edge-loadgen')
        Wait-HttpOk -Name 'edge-worker chaos' -Url "$ChaosUrl/healthz"
        Wait-HttpOk -Name 'edge-gateway' -Url "$GatewayUrl/healthz"
        Wait-HttpOk -Name 'edge-loadgen' -Url "$LoadgenUrl/healthz"
        Wait-HttpOk -Name 'toxiproxy' -Url "$ToxiproxyUrl/version" -Headers $ToxiproxyHeaders

        Sync-DemoGrafanaRules

        Write-Host ""
        Write-Host "Demo stack is ready!"
        Write-Host "  Target asset : $($asset.name) (node_id=$($asset.id))"
        if ($qrCode) { Write-Host "  Asset QR     : $qrCode" }
        Write-Host "  Core API     : $CoreUrl"
        Write-Host "  Grafana      : $GrafanaUrl"
        Write-Host "  Gateway      : $GatewayUrl"
        Write-Host "  Chaos hooks  : $ChaosUrl/chaos/state"
        Write-Host "  Loadgen ctrl : $LoadgenUrl/control/profile"
        Write-Host "  Toxiproxy    : $ToxiproxyUrl/proxies/edge-worker/toxics"
        Write-Host ""
        Write-Host "Next: .\scripts\demo.ps1 start-disk | start-spike | start-netlag | status | recover"
    }

    'start-spike' {
        Set-LoadgenProfile @{
            shape       = 'constant'
            base_rps    = 40
            concurrency = 32
            fail_rate   = 0.35
            ping_ratio  = 0
            ttl         = '10m'
        }
        Write-Host "[SPIKE] Flash Sale active: 40 RPS, concurrency=32, fail_rate=35% (TTL 10m)."
        Write-Host "        Expected Grafana alerts (~30-45s): arimms_service_error_rate_high, arimms_service_error_log_burst"
    }

    'start-disk' {
        $diskBody = @{ phase = 'fill'; ttl = '10m' } | ConvertTo-Json -Compress
        Invoke-RestMethod -Method Post -Uri "$ChaosUrl/chaos/disk" -ContentType 'application/json' -Body $diskBody -TimeoutSec 10 | Out-Null
        Set-LoadgenProfile @{
            shape       = 'constant'
            base_rps    = 5
            concurrency = 4
            fail_rate   = 0.0
            ping_ratio  = 0
            ttl         = '10m'
        }
        Write-Host "[DISK] Real kernel ENOSPC active on /sandbox/quota (8m tmpfs, TTL 10m) at 5 RPS."
        Write-Host "       Expected Grafana alerts (~30-45s): arimms_storage_disk_enospc (domain=storage), arimms_service_error_rate_high"
    }

    'start-netlag' {
        try {
            Invoke-RestMethod -Method Delete -Uri "$ToxiproxyUrl/proxies/edge-worker/toxics/demo-latency" -Headers $ToxiproxyHeaders -TimeoutSec 5 | Out-Null
        } catch {}
        $toxicBody = @{
            name       = 'demo-latency'
            type       = 'latency'
            stream     = 'downstream'
            toxicity   = 1.0
            attributes = @{ latency = 1200; jitter = 300 }
        } | ConvertTo-Json -Depth 5 -Compress
        Invoke-RestMethod -Method Post -Uri "$ToxiproxyUrl/proxies/edge-worker/toxics" -Headers $ToxiproxyHeaders -ContentType 'application/json' -Body $toxicBody -TimeoutSec 10 | Out-Null
        Set-LoadgenProfile @{
            shape       = 'constant'
            base_rps    = 10
            concurrency = 12
            fail_rate   = 0.0
            ping_ratio  = 0
            ttl         = '10m'
        }
        Write-Host "[NETLAG] Toxiproxy downstream latency active: 1200ms +/- 300ms at 10 RPS."
        Write-Host "         Expected Grafana alert (~30-45s): arimms_service_latency_p95_high"
    }

    'recover' {
        Invoke-Recover
    }

    'reset' {
        Invoke-Recover
        if ($CleanWindows) {
            $token = Get-CoreToken
            $headers = @{ Authorization = "Bearer $token" }
            $resp = Invoke-RestMethod -Method Get -Uri "$CoreUrl/api/v1/scheduling/windows?page_size=20" -Headers $headers -TimeoutSec 15
            $open = @($resp.data | Where-Object { $_.status -in @('SCHEDULED', 'ACTIVE') })
            foreach ($win in $open) {
                try {
                    Invoke-RestMethod -Method Post -Uri "$CoreUrl/api/v1/scheduling/windows/$($win.id)/cancel" -Headers $headers -ContentType 'application/json' -Body '{}' -TimeoutSec 10 | Out-Null
                    Write-Host "[RESET] Cancelled scheduling window $($win.id)"
                } catch {
                    Write-Warning "Could not cancel window $($win.id): $($_.Exception.Message)"
                }
            }
        }
        Write-Host "[RESET] Demo environment is clean and ready for the next run."
    }

    'status' {
        Write-Host "=== Edge-Worker Chaos State ==="
        try {
            $chaos = Invoke-RestMethod -Method Get -Uri "$ChaosUrl/chaos/state" -TimeoutSec 5
            $chaos | ConvertTo-Json -Depth 5
        } catch { Write-Host "  (unreachable: $($_.Exception.Message))" }

        Write-Host "`n=== Edge-Loadgen Active Profile ==="
        try {
            $prof = Invoke-RestMethod -Method Get -Uri "$LoadgenUrl/control/profile" -TimeoutSec 5
            $prof.active | ConvertTo-Json -Depth 4
        } catch { Write-Host "  (unreachable: $($_.Exception.Message))" }

        Write-Host "`n=== Toxiproxy Toxics (edge-worker) ==="
        try {
            $rawToxics = (Invoke-WebRequest -Method Get -Uri "$ToxiproxyUrl/proxies/edge-worker/toxics" -Headers $ToxiproxyHeaders -TimeoutSec 5 -UseBasicParsing).Content
            $toxics = $rawToxics | ConvertFrom-Json
            if (-not $toxics -or @($toxics).Count -eq 0) { Write-Host "  (none)" } else { $toxics | ConvertTo-Json -Depth 4 }
        } catch { Write-Host "  (unreachable: $($_.Exception.Message))" }

        Write-Host "`n=== Active Grafana Alerts ==="
        try {
            $rawAlerts = (Invoke-WebRequest -Method Get -Uri "$GrafanaUrl/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false" -TimeoutSec 10 -UseBasicParsing).Content
            $alerts = $rawAlerts | ConvertFrom-Json
            if (-not $alerts -or @($alerts).Count -eq 0) {
                Write-Host "  (no firing alerts)"
            } else {
                foreach ($a in @($alerts)) {
                    Write-Host "  - [$($a.status.state)] $($a.labels.alertname) host=$($a.labels.host_name) sev=$($a.labels.severity)"
                }
            }
        } catch { Write-Host "  (unreachable: $($_.Exception.Message))" }

        Write-Host "`n=== Latest 5 Core-Backend Incidents ==="
        try {
            $token = Get-CoreToken
            $headers = @{ Authorization = "Bearer $token" }
            $incResp = Invoke-RestMethod -Method Get -Uri "$CoreUrl/api/v1/incidents?page_size=5" -Headers $headers -TimeoutSec 10
            $items = @($incResp.data)
            if ($items.Count -eq 0) {
                Write-Host "  (none)"
            } else {
                foreach ($i in $items) {
                    $assetLabel = if ($i.root_asset_ref) { $i.root_asset_ref } else { 'unresolved' }
                    Write-Host "  - [$($i.status)] [$($i.severity)] $($i.incident_id) | $($i.title) | $assetLabel"
                }
            }
        } catch { Write-Host "  (unreachable: $($_.Exception.Message))" }
    }

    'down' {
        Invoke-DemoCompose @('stop', 'edge-loadgen', 'edge-gateway', 'toxiproxy', 'edge-worker')
        Invoke-DemoCompose @('rm', '-f', 'edge-loadgen', 'edge-gateway', 'toxiproxy', 'edge-worker')
        Write-Host "[DOWN] Demo containers stopped and removed (core AR-IMMS stack untouched)."
    }
}
