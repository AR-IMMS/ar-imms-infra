<#
.SYNOPSIS
Uploads an ar-imms-otelcol binary to MinIO (local dev) and prints its SHA-256,
byte size, object key, and PackageRelease JSON seed entry.
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$FilePath,

    [Parameter(Mandatory = $true)]
    [string]$Version,

    [Parameter(Mandatory = $true)]
    [ValidateSet("linux", "windows")]
    [string]$OS,

    [Parameter(Mandatory = $true)]
    [ValidateSet("amd64", "arm64")]
    [string]$Arch,

    [string]$Bucket = "ar-imms-artifacts",
    [string]$Endpoint = "http://127.0.0.1:9000",
    [string]$AccessKey = "minioadmin",
    [string]$SecretKey = "minioadmin",
    [string]$DockerNetwork = "ar-imms_application",
    [switch]$SkipUpload
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$resolved = (Resolve-Path -LiteralPath $FilePath).Path
$fileInfo = Get-Item -LiteralPath $resolved
$sha256 = (Get-FileHash -LiteralPath $resolved -Algorithm SHA256).Hash.ToLowerInvariant()
$sizeBytes = [int64]$fileInfo.Length
$fileName = $fileInfo.Name
$objectKey = "packages/ar-imms-otelcol/$Version/$OS/$Arch/$fileName"

if (-not $SkipUpload) {
    $mcCmd = Get-Command mc -ErrorAction SilentlyContinue
    if ($null -ne $mcCmd) {
        & mc alias set ar-imms-local $Endpoint $AccessKey $SecretKey | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "mc alias set failed with exit code $LASTEXITCODE" }
        & mc mb --ignore-existing "ar-imms-local/$Bucket" | Out-Null
        & mc anonymous set none "ar-imms-local/$Bucket" | Out-Null
        & mc cp $resolved "ar-imms-local/$Bucket/$objectKey"
        if ($LASTEXITCODE -ne 0) { throw "mc cp failed with exit code $LASTEXITCODE" }
    }
    else {
        $dir = Split-Path -Parent $resolved
        $dockerEndpoint = $Endpoint -replace "127\.0\.0\.1|localhost", "minio"
        $script = @(
            "mc alias set ar-imms-local '$dockerEndpoint' '$AccessKey' '$SecretKey'"
            "mc mb --ignore-existing 'ar-imms-local/$Bucket'"
            "mc anonymous set none 'ar-imms-local/$Bucket'"
            "mc cp '/upload/$fileName' 'ar-imms-local/$Bucket/$objectKey'"
        ) -join " && "
        & docker run --rm --network $DockerNetwork -v "${dir}:/upload:ro" --entrypoint /bin/sh minio/mc:latest -c $script
        if ($LASTEXITCODE -ne 0) { throw "docker minio/mc upload failed with exit code $LASTEXITCODE" }
    }
}

$releaseEntry = [ordered]@{
    package_name = "ar-imms-otelcol"
    version      = $Version
    os           = $OS
    arch         = $Arch
    object_key   = $objectKey
    sha256       = $sha256
    size_bytes   = $sizeBytes
    created_at   = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
}

Write-Host ""
Write-Host "Artifact Key : $objectKey"
Write-Host "SHA-256      : $sha256"
Write-Host "Size (bytes) : $sizeBytes"
Write-Host ""
Write-Host "PackageRelease JSON entry (for FLEET_PACKAGE_RELEASES_JSON / FLEET_PACKAGE_RELEASES_FILE):"
Write-Output (ConvertTo-Json -InputObject @($releaseEntry) -Depth 4)
