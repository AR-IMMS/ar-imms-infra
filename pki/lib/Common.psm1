Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

function Invoke-Native {
    param([Parameter(Mandatory)][string]$Tool, [string[]]$Arguments)
    $result = & $Tool @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Tool failed (exit $LASTEXITCODE)." }
    $result
}
function Assert-PkiTools {
    param([switch]$Provision)

    if ($PSVersionTable.PSVersion -lt [version]'7.4') {
        throw 'PowerShell 7.4 or later is required.'
    }

    if (-not $IsWindows) {
        throw 'Use the .sh entry points on Linux.'
    }

    $null = Get-Command openssl -CommandType Application -ErrorAction Stop

    $opensslVersion = (Invoke-Native openssl @('version')) -join "`n"

    if ($opensslVersion -notmatch '^OpenSSL [34]\.') {
        throw "OpenSSL 3.x or 4.x required. Actual: $opensslVersion"
    }

    if ($Provision) {
        $null = Get-Command step -CommandType Application -ErrorAction Stop

        $stepVersion = (Invoke-Native step @('version')) -join "`n"

        if ($stepVersion -notmatch '^Smallstep CLI/0\.31\.0(\s|$)') {
            throw "Expected Smallstep CLI 0.31.0. Actual: $stepVersion"
        }
    }
}
function Assert-ExactKeys {
    param($Object, [string[]]$Expected)
    if ($Object -isnot [System.Collections.IDictionary] -or (($Object.Keys | Sort-Object) -join ',') -cne (($Expected | Sort-Object) -join ',')) { throw 'Unexpected or missing configuration properties.' }
}
function Read-PkiPlan {
    param([string]$Config, [ValidateSet('single','dual','three')][string]$Topology)
    $c = Get-Content -LiteralPath $Config -Raw | ConvertFrom-Json -AsHashtable
    Assert-ExactKeys $c @('rootValidityHours','leafValidityHours','renewalWarningHours','identities')
    foreach ($field in @('rootValidityHours','leafValidityHours','renewalWarningHours')) {
        $v = $c[$field]
        if (($v -isnot [long] -and $v -isnot [int]) -or $v -le 0 -or $v -gt 876000) { throw "Invalid $field." }
    }
    if ($c.rootValidityHours -le $c.leafValidityHours -or $c.leafValidityHours -le $c.renewalWarningHours) { throw 'Invalid validity ordering.' }
    Assert-ExactKeys $c.identities @('fleetServer','ingressServer','coreClient','ingressClient')
    $roles = @(
        @{ id='fleetServer'; path='fleet/server'; role='server'; issuer='fleet' },
        @{ id='ingressServer'; path='ingress/server'; role='server'; issuer='ingress' },
        @{ id='coreClient'; path='core/client'; role='client'; issuer='client' },
        @{ id='ingressClient'; path='ingress/client'; role='client'; issuer='client' }
    )
    foreach ($r in $roles) {
        $i = $c.identities[$r.id]
        Assert-ExactKeys $i @('commonName','sans')
        if ($i.commonName -isnot [string] -or $i.commonName -cnotmatch '^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$' -or $i.sans -isnot [array]) { throw "Invalid identity: $($r.id)." }
        if ($r.role -eq 'server' -and $i.sans.Count -eq 0) { throw 'Server SANs required.' }
        if ($r.role -eq 'client' -and $i.sans.Count -ne 0) { throw 'Client SANs are not used.' }
        foreach ($san in $i.sans) {
            if ($san -isnot [string] -or $san -cnotmatch '^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$') { throw 'Only DNS and IPv4 SANs are supported.' }
        }
        if (@($i.sans | Sort-Object -Unique).Count -ne $i.sans.Count) { throw 'Duplicate SANs.' }
        $r.commonName = $i.commonName; $r.sans = $i.sans
        if ($Topology -eq 'single') { $r.issuer = 'local' }
        elseif ($Topology -eq 'dual' -and $r.role -eq 'server') { $r.issuer = 'server' }
    }
    if ($c.identities.coreClient.commonName -ceq $c.identities.ingressClient.commonName) { throw 'Client identities must differ.' }
    $roots = switch ($Topology) { 'single' { 'local' }; 'dual' { 'server'; 'client' }; 'three' { 'fleet'; 'ingress'; 'client' } }
    @{ roots=@($roots); identities=$roles; rootValidityHours=$c.rootValidityHours; leafValidityHours=$c.leafValidityHours; renewalWarningHours=$c.renewalWarningHours }
}
function Get-RootBase {
    param([string]$Directory,[string]$Name,[string]$Topology)
    if ($Topology -eq 'single') { Join-Path $Directory 'ca/root' } else { Join-Path $Directory "ca/$Name/root" }
}
function Get-PkiOutput {
    param([string]$PkiDirectory,[string]$Topology)
    $name = if ($Topology -eq 'single') { 'pki' } else { "pki-$Topology" }
    [IO.Path]::GetFullPath((Join-Path $PkiDirectory "../generated/$name"))
}
function Protect-PkiDirectory {
    param([string]$Path)
    # SID-based ACL avoids localized account names. Provisioning runs as its owner.
    $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
    # Discard explicit grants inherited from the creating environment before protecting the tree.
    $null = Invoke-Native icacls @($Path,'/reset')
    $null = Invoke-Native icacls @($Path,'/inheritance:r','/grant:r',"*${sid}:(OI)(CI)F",'*S-1-5-18:(OI)(CI)F')
}
function Assert-PrivateFile {
    param([string]$Path)
    $item = Get-Item -LiteralPath $Path -ErrorAction Stop
    if ($item.PSIsContainer -or ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw "Not a regular file: $Path" }
    $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
    $acl = Get-Acl -LiteralPath $Path
    $allowed = @($sid,'S-1-5-18','S-1-5-32-544')
    if ($acl.GetOwner([Security.Principal.SecurityIdentifier]).Value -notin $allowed) { throw "Unexpected owner: $Path" }
    foreach ($rule in $acl.GetAccessRules($true,$true,[Security.Principal.SecurityIdentifier])) {
        if ($rule.AccessControlType -eq 'Allow' -and $rule.IdentityReference.Value -notin $allowed) { throw "Unsafe ACL: $Path" }
    }
}
Export-ModuleMember -Function Invoke-Native,Assert-PkiTools,Read-PkiPlan,Get-RootBase,Get-PkiOutput,Protect-PkiDirectory,Assert-PrivateFile
