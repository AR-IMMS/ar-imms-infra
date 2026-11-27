Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
Import-Module "$PSScriptRoot/Common.psm1"
function New-PkiRoot {
    param([string]$Base,[string]$Name,[long]$Hours,[string]$PasswordFile,[string]$PkiDirectory)
    $null = New-Item -ItemType Directory -Force -Path (Split-Path $Base)
    Invoke-Native step @('certificate','create',"AR-IMMS $Name Root CA","$Base.crt","$Base.key",'--template',"$PkiDirectory/profiles/root.json",'--kty','EC','--curve','P-256','--not-after',"${Hours}h",'--password-file',$PasswordFile)
}
function New-PkiLeaf {
    param([string]$Directory,$Identity,[long]$Hours,[string]$PasswordFile,[string]$PkiDirectory,[string]$Topology)
    $base = Join-Path $Directory $Identity.path
    $issuer = Get-RootBase $Directory $Identity.issuer $Topology
    $null = New-Item -ItemType Directory -Force -Path (Split-Path $base)
    $argsList = @('certificate','create',$Identity.commonName,"$base.crt","$base.key",'--template',"$PkiDirectory/profiles/$($Identity.role).json",'--ca',"$issuer.crt",'--ca-key',"$issuer.key",'--ca-password-file',$PasswordFile,'--kty','EC','--curve','P-256','--not-after',"${Hours}h",'--no-password','--insecure')
    foreach ($san in $Identity.sans) { $argsList += @('--san',$san) }
    Invoke-Native step $argsList
}
Export-ModuleMember -Function New-PkiRoot,New-PkiLeaf
