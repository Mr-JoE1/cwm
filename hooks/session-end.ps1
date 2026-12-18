# SessionEnd hook: WIP auto-push. If the tree is dirty, snapshot everything and
# push it to sync/<hostname> on origin so the other device can pick up in-flight
# work. The snapshot is built in a temporary index and written with
# commit-tree, so the user's branch, index and HEAD are never touched.
# Contract: never fails the session - always exit 0, errors go to the log.
# PowerShell 5.1 compatible. No StrictMode on purpose: never-fail contract.
$ErrorActionPreference = 'SilentlyContinue'

$cfg = $env:CLAUDE_CONFIG_DIR
if (-not $cfg) { $cfg = Join-Path $env:USERPROFILE '.claude-me' }
$logDir = Join-Path $cfg 'logs'
New-Item -ItemType Directory -Force -Path $logDir | Out-Null
$log = Join-Path $logDir 'wip.log'

function Write-Log([string]$Message) {
    $stamp = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    Add-Content -LiteralPath $log -Value "$stamp $Message" -ErrorAction SilentlyContinue
}

try {
    $url = (@(git remote get-url --push origin 2>$null) -join '').Trim()
    if (-not $url) { Write-Log "skip: cwd is not a git repo with an origin remote ($PWD)"; exit 0 }
    $dirty = @(git status --porcelain 2>$null)
    if ($dirty.Count -eq 0) { Write-Log "skip: tree is clean ($PWD)"; exit 0 }

    $raw = $null
    try { $raw = [System.Net.Dns]::GetHostName() } catch { }
    if (-not $raw) { $raw = $env:COMPUTERNAME }
    if (-not $raw) { $raw = 'unknown' }
    $hostId = ((($raw -split '\.')[0]) -replace '[^A-Za-z0-9-]', '-').Trim('-')
    if (-not $hostId) { $hostId = 'unknown' }

    git rev-parse --verify -q 'HEAD^{commit}' 2>$null | Out-Null
    if ($LASTEXITCODE -ne 0) { Write-Log "skip: no commit yet to snapshot from ($PWD)"; exit 0 }

    # Temporary index: seeded from HEAD, then every working-tree change added.
    $idx = New-TemporaryFile
    $tree = $null
    $prevIdx = $env:GIT_INDEX_FILE
    try {
        $env:GIT_INDEX_FILE = $idx.FullName
        git read-tree HEAD 2>> $log
        $ok = ($LASTEXITCODE -eq 0)
        if ($ok) { git add -A 2>> $log; $ok = ($LASTEXITCODE -eq 0) }
        if ($ok) { $tree = (@(git write-tree 2>> $log) -join '').Trim() }
    } finally {
        if ($null -eq $prevIdx) { Remove-Item Env:GIT_INDEX_FILE -ErrorAction SilentlyContinue } else { $env:GIT_INDEX_FILE = $prevIdx }
        Remove-Item -LiteralPath $idx.FullName -Force -ErrorAction SilentlyContinue
    }
    if (-not $tree) { Write-Log "error: git add failed ($PWD)"; exit 0 }
    $stamp = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    # -c identity overrides so commits never fail on unconfigured machines
    $commit = (@(git -c user.name='claude-sync' -c user.email='claude-sync@localhost' commit-tree $tree -p HEAD -m "wip: $hostId $stamp" 2>> $log) -join '').Trim()
    if ($LASTEXITCODE -ne 0 -or -not $commit) { Write-Log "error: commit failed ($PWD)"; exit 0 }
    git push origin "${commit}:refs/heads/sync/$hostId" 2>> $log
    if ($LASTEXITCODE -ne 0) { Write-Log "error: push failed for sync/$hostId (non-force; nothing kept locally, your files are untouched)"; exit 0 }
    Write-Log "ok: pushed a snapshot to sync/$hostId ($url)"
} catch {
    Write-Log "error: $($_.Exception.Message)"
}
exit 0
