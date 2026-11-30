# Run in the current PowerShell session. Do not print or commit generated keys.
# Reuse existing session keys; use separately managed persistent secrets for deployment.
$ErrorActionPreference = 'Stop'
foreach ($name in @('FLEET_ENROLLMENT_EVENT_KEY', 'FLEET_OPERATION_SUBMISSION_KEY')) {
    $value = [Environment]::GetEnvironmentVariable($name, 'Process')
    if ([string]::IsNullOrEmpty($value)) {
        $bytes = New-Object byte[] 32
        $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
        try { $rng.GetBytes($bytes) } finally { $rng.Dispose() }
        $value = [BitConverter]::ToString($bytes).Replace('-', '').ToLowerInvariant()
        [Environment]::SetEnvironmentVariable($name, $value, 'Process')
    }
    if ($value -notmatch '^[0-9a-fA-F]{64}$') { throw "Invalid isolated setting: $name" }
}
if ($env:FLEET_ENROLLMENT_EVENT_KEY -eq $env:FLEET_OPERATION_SUBMISSION_KEY) {
    throw 'Event and operation keys must be distinct.'
}
Write-Host 'Isolated Fleet event and operation keys are configured in this process.'
