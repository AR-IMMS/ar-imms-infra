Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
Import-Module "$PSScriptRoot/Common.psm1"
function Assert-Pair {
    param([string]$Base,[string]$PasswordFile,[long]$WarningHours,[Collections.Generic.HashSet[string]]$Seen)
    Assert-PrivateFile "$Base.key"
    $cert = Get-Item -LiteralPath "$Base.crt" -ErrorAction Stop
    if ($cert.PSIsContainer -or ($cert.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw "Unsafe certificate: $Base" }
    $certPub = (Invoke-Native openssl @('x509','-in',"$Base.crt",'-noout','-pubkey')) -join "`n"
    $passin = 'pass:'
    if ($PasswordFile) {
        # Accept encrypted PKCS#8 or encrypted traditional PEM, never plaintext.
        $encrypted = (Select-String -LiteralPath "$Base.key" -Pattern '^-----BEGIN ENCRYPTED PRIVATE KEY-----','^Proc-Type: 4,ENCRYPTED' -Quiet)
        if (-not $encrypted) { throw "Root key is not encrypted: $Base" }
        $passin = "file:$PasswordFile"
    }
    $keyPub = (Invoke-Native openssl @('pkey','-in',"$Base.key",'-passin',$passin,'-pubout')) -join "`n"
    if ($certPub -cne $keyPub) { throw "Key mismatch: $Base" }
    if (-not $Seen.Add($certPub)) { throw "Reused public key: $Base" }
    $null = Invoke-Native openssl @('x509','-in',"$Base.crt",'-checkend',([string]($WarningHours*3600)),'-noout')
}
function Assert-Subject {
    param([string]$Path,[string]$CN)
    $actual = Invoke-Native openssl @('x509','-in',$Path,'-noout','-subject','-nameopt','RFC2253')
    if ($actual -cne "subject=CN=$CN") { throw "Unexpected subject: $Path" }
}
function Get-ExtensionValue {
    param([string]$Path,[string]$Extension)
    ((Invoke-Native openssl @('x509','-in',$Path,'-noout','-ext',$Extension) | Select-Object -Skip 1) -join '') -replace '\s',''
}
function Assert-PkiTree {
    param([string]$Directory,$Plan,[string]$Topology,[string]$PasswordFile)
    if (Get-ChildItem -LiteralPath $Directory -Recurse -Force | Where-Object { $_.Attributes -band [IO.FileAttributes]::ReparsePoint } | Select-Object -First 1) { throw "Reparse points are not allowed in PKI output." }
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    foreach ($name in $Plan.roots) {
        $base = Get-RootBase $Directory $name $Topology
        Assert-Pair $base $PasswordFile $Plan.renewalWarningHours $seen
        Assert-Subject "$base.crt" "AR-IMMS $name Root CA"
        if ((Get-ExtensionValue "$base.crt" 'basicConstraints') -cne 'CA:TRUE,pathlen:0') { throw "Invalid root constraints: $base" }
        if ((Get-ExtensionValue "$base.crt" 'keyUsage') -cne 'CertificateSign,CRLSign') { throw "Invalid root key usage: $base" }
        $null = Invoke-Native openssl @('verify','-trusted',"$base.crt",'-check_ss_sig',"$base.crt")
    }
    foreach ($identity in $Plan.identities) {
        $base = Join-Path $Directory $identity.path
        $issuer = Get-RootBase $Directory $identity.issuer $Topology
        Assert-Pair $base '' $Plan.renewalWarningHours $seen
        Assert-Subject "$base.crt" $identity.commonName
        if ((Get-ExtensionValue "$base.crt" 'basicConstraints') -cne 'CA:FALSE') { throw "Invalid leaf constraints: $base" }
        if ((Get-ExtensionValue "$base.crt" 'keyUsage') -cne 'DigitalSignature') { throw "Invalid leaf key usage: $base" }
        $purpose = if ($identity.role -eq 'server') { 'sslserver' } else { 'sslclient' }
        $eku = if ($identity.role -eq 'server') { 'TLSWebServerAuthentication' } else { 'TLSWebClientAuthentication' }
        if ((Get-ExtensionValue "$base.crt" 'extendedKeyUsage') -cne $eku) { throw "Incorrect EKU: $base" }
        $null = Invoke-Native openssl @('verify','-trusted',"$issuer.crt",'-purpose',$purpose,"$base.crt")
        $sanLines = Invoke-Native openssl @('x509','-in',"$base.crt",'-noout','-ext','subjectAltName') | Select-Object -Skip 1
        $actual = @(($sanLines -join '') -split ',' | ForEach-Object { $_.Trim().ToLowerInvariant() } | Where-Object { $_ } | Sort-Object)
        $expected = @(foreach ($san in $identity.sans) {
            if ($san -match '^\d+(\.\d+){3}$') { "ip address:$san" } else { "dns:$($san.ToLowerInvariant())" }
        }) | Sort-Object
        if (($actual -join ',') -cne ($expected -join ',')) { throw "SAN set mismatch: $base" }
        Write-Host "PASS $($identity.commonName) ($($identity.role))"
    }
}
Export-ModuleMember -Function Assert-PkiTree
