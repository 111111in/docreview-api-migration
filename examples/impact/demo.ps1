param([string]$OutputRoot = '', [switch]$PrepareOnly)

$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..\..')).Path
if (!$OutputRoot) { $OutputRoot = Join-Path $root 'out\impact-demo' }
$trial = Join-Path $OutputRoot ([DateTime]::UtcNow.ToString('yyyyMMdd-HHmmss') + '-' + [Guid]::NewGuid().ToString('N').Substring(0, 6))
New-Item -ItemType Directory -Path $trial -Force | Out-Null
$trial = (Resolve-Path -LiteralPath $trial).Path

function Write-Utf8([string]$Path, [string]$Text) {
    [IO.File]::WriteAllText($Path, $Text, [Text.UTF8Encoding]::new($false))
}

function Invoke-Git([string]$Repo, [string[]]$Arguments) {
    & git -C $Repo -c 'user.name=DocReview Demo' -c 'user.email=docreview@example.test' -c 'commit.gpgsign=false' -c ('core.hooksPath=' + (Join-Path $Repo 'no-hooks')) -c 'core.autocrlf=false' @Arguments
    if ($LASTEXITCODE -ne 0) { throw "Git failed in $Repo ($($Arguments -join ' '))" }
}

$clients = @('event-cli', 'weekly-report')
foreach ($name in @('provider') + $clients) {
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot $name) -Destination (Join-Path $trial $name) -Recurse
}
$provider = Join-Path $trial 'provider\head'
$featureContract = [IO.File]::ReadAllText((Join-Path $provider 'openapi.yaml'))
$featureServer = [IO.File]::ReadAllText((Join-Path $provider 'server.go'))
$baselineServer = $featureServer.Replace('const searchFilter = "eventTypes"', 'const searchFilter = "event_types"').Replace('const includeContent = "withContent"', 'const includeContent = "with_content"')
if ($baselineServer -eq $featureServer) { throw 'Could not construct the old API fixture' }
Copy-Item -LiteralPath (Join-Path $trial 'provider\base\openapi.yaml') -Destination (Join-Path $provider 'openapi.yaml')
Write-Utf8 (Join-Path $provider 'server.go') $baselineServer
Invoke-Git $provider @('init', '-q', '--initial-branch=main')
Invoke-Git $provider @('add', '.')
Invoke-Git $provider @('commit', '-qm', 'Define v1 search behavior')

foreach ($name in $clients) {
    $clientRepo = Join-Path $trial $name
    Invoke-Git $clientRepo @('init', '-q', '--initial-branch=main')
    Invoke-Git $clientRepo @('add', '.')
    Invoke-Git $clientRepo @('commit', '-qm', 'Add v1 client and behavior test')
}

function Test-Clients([string]$Stage, [bool]$ShouldPass) {
    foreach ($name in $clients) {
        $clientRepo = Join-Path $trial $name
        $log = (& go -C $clientRepo test -count=1 ./... | Out-String)
        $code = $LASTEXITCODE
        Write-Utf8 (Join-Path $trial "$Stage-$name.log") $log
        if ($ShouldPass -and $code -ne 0) { throw "$name tests failed during $Stage. $log" }
        if (!$ShouldPass -and ($code -eq 0 -or !$log.Contains('MIGRATION_REQUIRED'))) {
            throw "$name did not reproduce the expected behavior change during $Stage. $log"
        }
        Write-Host "$Stage $name (go test exit $code)"
    }
}

Test-Clients 'v1-before-api-change' $true
Invoke-Git $provider @('switch', '-qc', 'feature/search-v2')
Write-Utf8 (Join-Path $provider 'openapi.yaml') $featureContract
Write-Utf8 (Join-Path $provider 'server.go') $featureServer
Invoke-Git $provider @('add', '--', 'openapi.yaml', 'server.go')
Invoke-Git $provider @('commit', '-qm', 'Rename search keys in schema and handler')
Test-Clients 'v2-before-client-patches' $false

$config = Get-Content -Raw -Encoding UTF8 (Join-Path $PSScriptRoot 'impact.json') | ConvertFrom-Json
$config.provider = [ordered]@{ repo = 'provider/head'; base = 'main'; head = 'feature/search-v2'; spec = 'openapi.yaml'; docs = @('README.md') }
foreach ($c in $config.consumers) { $c | Add-Member -NotePropertyName 'ref' -NotePropertyValue 'main' }
$configFile = Join-Path $trial 'impact.json'
Write-Utf8 $configFile ($config | ConvertTo-Json -Depth 8)
if ($PrepareOnly) { return $trial }

$binary = Join-Path $trial 'docreview.exe'
& go -C $root build -trimpath -o $binary ./cmd/docreview
if ($LASTEXITCODE -ne 0) { throw 'Building DocReview failed' }
$planned = Join-Path $trial 'planned'
& $binary impact -config $configFile -out $planned
if ($LASTEXITCODE -ne 0) { throw 'Impact scan failed' }
$plan = Get-Content -Raw -Encoding UTF8 (Join-Path $planned 'impact.json') | ConvertFrom-Json
$findings = @($plan.consumers | ForEach-Object { $_.findings })
if (@($findings | Where-Object status -eq 'patch_ready').Count -ne 2 -or
    @($findings | Where-Object status -eq 'manual_review').Count -ne 1 -or
    $plan.documentation.validated_repairs -ne 1) {
    throw 'Unexpected findings in the impact report'
}

foreach ($name in $clients) {
    $clientRepo = Join-Path $trial $name
    $suggestion = Join-Path $planned "consumer-$name.patch"
    Invoke-Git $clientRepo @('apply', '--check', $suggestion)
    Invoke-Git $clientRepo @('apply', $suggestion)
    Invoke-Git $clientRepo @('add', '--update')
    Invoke-Git $clientRepo @('commit', '-qm', 'Migrate event search serialization')
}
$docPatch = Join-Path $planned 'provider-docs.patch'
Invoke-Git $provider @('apply', '--check', $docPatch)
Invoke-Git $provider @('apply', $docPatch)
Invoke-Git $provider @('add', '--', 'README.md')
Invoke-Git $provider @('commit', '-qm', 'Sync the search example')
Test-Clients 'v2-after-client-patches' $true

$verified = Join-Path $trial 'verified'
& $binary impact -config $configFile -out $verified
if ($LASTEXITCODE -ne 0) { throw 'Post-patch impact scan failed' }
$final = Get-Content -Raw -Encoding UTF8 (Join-Path $verified 'impact.json') | ConvertFrom-Json
$remaining = @($final.consumers | ForEach-Object { $_.findings })
if ($final.documentation.findings.Count -ne 0 -or $remaining.Count -ne 1 -or $remaining[0].status -ne 'manual_review') {
    throw 'Post-patch scan did not reach the expected state'
}

$summary = @'
# Cross-repository impact demo verification

| Step | event-cli | weekly-report |
| --- | --- | --- |
| API v1 and original clients | Pass | Pass |
| API v2 and original clients | Fails on filter/content behavior | Fails on filter/content behavior |
| API v2 and migrated clients | Pass | Pass |

Both Go patches and the provider documentation patch passed git apply --check.
The independent export test still passes. One dynamically assembled request remains for manual review.

[Planned impact](planned/impact.md) | [Post-patch impact](verified/impact.md)
'@
Write-Utf8 (Join-Path $trial 'verification.md') $summary
Write-Host "Verified demo: $trial"
