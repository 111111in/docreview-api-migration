param([string]$OutputRoot = '', [switch]$Interactive)

$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..\..')).Path
if (!$OutputRoot) { $OutputRoot = Join-Path $root 'out\migration-demo' }
$trial = & (Join-Path $PSScriptRoot '..\impact\demo.ps1') -OutputRoot $OutputRoot -PrepareOnly
$provider = Join-Path $trial 'provider\head'
$config = Get-Content -Raw -Encoding UTF8 (Join-Path $trial 'impact.json') | ConvertFrom-Json
$config.provider = @{ github = 'demo/event-api'; repo = 'provider/head'; spec = 'openapi.yaml'; docs = @('README.md') }
$registry = Join-Path $trial 'migration.json'
$state = Join-Path $trial 'state'
$binary = Join-Path $trial 'docreview.exe'

function Write-Utf8([string]$Path, [string]$Text) {
    [IO.File]::WriteAllText($Path, $Text, [Text.UTF8Encoding]::new($false))
}

Write-Utf8 $registry ($config | ConvertTo-Json -Depth 8)
& go -C $root build -trimpath -o $binary ./cmd/docreview
if ($LASTEXITCODE -ne 0) { throw 'Building DocReview failed' }
$base = & git -C $provider rev-parse --verify main
if ($LASTEXITCODE -ne 0) { throw 'Reading baseline failed' }
$head = & git -C $provider rev-parse --verify feature/search-v2
if ($LASTEXITCODE -ne 0) { throw 'Reading PR head failed' }

function Start-ServiceProcess([string]$Run) {
    $log = Join-Path $trial "service-$Run.log"
    $arguments = @('serve', '-local-review', '-config', ('"' + $registry + '"'), '-state', ('"' + $state + '"'), '-listen', '127.0.0.1:0')
    $process = Start-Process -FilePath $binary -ArgumentList $arguments -WindowStyle Hidden -PassThru -RedirectStandardError $log
    try {
        $limit = [DateTime]::UtcNow.AddSeconds(15)
        while ([DateTime]::UtcNow -lt $limit) {
            $process.Refresh()
            if ($process.HasExited) { throw "Migration service exited. See $log" }
            $line = Get-Content -LiteralPath $log -ErrorAction SilentlyContinue | Select-String 'address=(127\.0\.0\.1:[0-9]+)' | Select-Object -First 1
            if ($line) {
                return @{ Process = $process; URL = 'http://' + $line.Matches[0].Groups[1].Value }
            }
            Start-Sleep -Milliseconds 100
        }
        throw "Migration service did not start. See $log"
    } catch {
        if (!$process.HasExited) { $process.Kill(); $process.WaitForExit() }
        throw
    }
}

$previousSecret = $env:DOCREVIEW_WEBHOOK_SECRET
$previousToken = $env:DOCREVIEW_REVIEW_TOKEN
$previousGitHubToken = $env:DOCREVIEW_GITHUB_TOKEN
$env:DOCREVIEW_WEBHOOK_SECRET = [Guid]::NewGuid().ToString('N')
$env:DOCREVIEW_REVIEW_TOKEN = [Guid]::NewGuid().ToString('N')
Remove-Item Env:DOCREVIEW_GITHUB_TOKEN -ErrorAction SilentlyContinue
$review = @{ Authorization = "Bearer $($env:DOCREVIEW_REVIEW_TOKEN)" }
$delivery = @{
    action = 'opened'
    number = 1
    repository = @{ full_name = 'demo/event-api' }
    pull_request = @{ base = @{ sha = $base }; head = @{ sha = $head } }
} | ConvertTo-Json -Depth 5 -Compress
$hmac = [Security.Cryptography.HMACSHA256]::new([Text.Encoding]::UTF8.GetBytes($env:DOCREVIEW_WEBHOOK_SECRET))
try { $signature = [BitConverter]::ToString($hmac.ComputeHash([Text.Encoding]::UTF8.GetBytes($delivery))).Replace('-', '').ToLowerInvariant() }
finally { $hmac.Dispose() }
$webhook = @{ 'X-GitHub-Event' = 'pull_request'; 'X-Hub-Signature-256' = "sha256=$signature" }
$service = $null
try {
    $service = Start-ServiceProcess 'initial'
    $first = Invoke-RestMethod "$($service.URL)/webhooks/github" -Method Post -Headers $webhook -ContentType 'application/json' -Body $delivery
    if (!$first.created) { throw 'Initial event did not create a migration' }
    $service.Process.Kill()
    $service.Process.WaitForExit()
    $service = Start-ServiceProcess 'restarted'
    $repeat = Invoke-RestMethod "$($service.URL)/webhooks/github" -Method Post -Headers $webhook -ContentType 'application/json' -Body $delivery
    if ($repeat.created -or $repeat.id -ne $first.id) { throw 'Delivery deduplication failed' }
    $migration = "$($service.URL)/migrations/$($first.id)"
    $limit = [DateTime]::UtcNow.AddSeconds(100)
    do {
        $result = Invoke-RestMethod $migration -Headers $review
        $pending = @($result.jobs | Where-Object { $_.status -in @('queued', 'analyzing') })
        if ($pending.Count -eq 0) { break }
        Start-Sleep -Milliseconds 300
    } while ([DateTime]::UtcNow -lt $limit)
    $result.jobs | Select-Object name, status, analysis_attempts | Format-Table | Out-Host
    $client = $result.jobs | Where-Object name -eq 'event-cli'
    $manual = $result.jobs | Where-Object name -eq 'weekly-report'
    $docs = $result.jobs | Where-Object name -eq 'provider-docs'
    if ($client.status -ne 'awaiting_approval' -or $manual.status -ne 'manual_review' -or $docs.status -ne 'awaiting_approval') {
        throw "Unexpected migration results. See $trial"
    }
    if ($Interactive) {
        Write-Host "Workspace: $($service.URL)/#$($first.id)"
        Write-Host "Demo reviewer token: $($env:DOCREVIEW_REVIEW_TOKEN)"
        Write-Host "Open the workspace and inspect the patch for event-cli before approving it."
        Read-Host 'Press Enter to close the demo service' | Out-Null
        return
    }
    foreach ($job in $result.jobs) {
        $report = Invoke-RestMethod ($service.URL + $job.report_url) -Headers $review
        Write-Utf8 (Join-Path $trial "$($job.name)-report.json") ($report | ConvertTo-Json -Depth 25)
        if ($job.patch_url) {
            Invoke-WebRequest ($service.URL + $job.patch_url) -UseBasicParsing -Headers $review -OutFile (Join-Path $trial "$($job.name).patch")
        }
    }
    $approval = @{ revision = $client.revision; patch_sha256 = $client.patch_sha256 } | ConvertTo-Json -Compress
    Invoke-RestMethod "$migration/jobs/event-cli/approve" -Method Post -Headers $review -ContentType 'application/json' -Body $approval | Out-Null
    $result = Invoke-RestMethod $migration -Headers $review
    if (($result.jobs | Where-Object name -eq 'event-cli').status -ne 'approved') { throw 'Approval was not recorded' }
    Write-Utf8 (Join-Path $trial 'migration-result.json') ($result | ConvertTo-Json -Depth 12)
    $clientRepo = Join-Path $trial 'event-cli'
    & git -C $clientRepo apply (Join-Path $trial 'event-cli.patch')
    if ($LASTEXITCODE -ne 0) { throw 'Applying the approved patch failed' }
    & go -C $clientRepo test -count=1 ./...
    if ($LASTEXITCODE -ne 0) { throw 'Business tests failed after migration' }
    Write-Host "Verified migration: $trial"
} finally {
    if ($service -and !$service.Process.HasExited) { $service.Process.Kill(); $service.Process.WaitForExit() }
    $env:DOCREVIEW_WEBHOOK_SECRET = $previousSecret
    $env:DOCREVIEW_REVIEW_TOKEN = $previousToken
    $env:DOCREVIEW_GITHUB_TOKEN = $previousGitHubToken
}
