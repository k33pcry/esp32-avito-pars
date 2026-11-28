<#
.SYNOPSIS
Prepares a clean commit with no secrets, then restores local data.

Usage (from anywhere):
  powershell -ExecutionPolicy Bypass -File tools\publish.ps1 -Message "Update parser"

If the script is interrupted, restore manually:
  powershell -ExecutionPolicy Bypass -File tools\publish.ps1 -RestoreOnly
#>
param(
    [string]$Message = "Update Avito radar",
    [switch]$RestoreOnly,
    [switch]$SkipProcessCheck
)

$ErrorActionPreference = "Stop"

$Repo = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$Backup = Join-Path $env:TEMP "avito-publish-backup"
$ConfigPath = Join-Path $Repo "config.json"
$Utf8NoBom = New-Object System.Text.UTF8Encoding($false)

function Restore-LocalData {
    if (-not (Test-Path -LiteralPath $Backup)) {
        Write-Host "No pending backup found."
        return
    }

    $manifestPath = Join-Path $Backup "manifest.json"
    if (Test-Path -LiteralPath $manifestPath) {
        $raw = [System.IO.File]::ReadAllText($manifestPath, [System.Text.Encoding]::UTF8)
        $manifest = $raw | ConvertFrom-Json
        foreach ($name in @($manifest)) {
            $src = Join-Path $Backup $name
            $dst = Join-Path $Repo $name
            if (-not (Test-Path -LiteralPath $src)) { continue }
            if (Test-Path -LiteralPath $dst) {
                Remove-Item -LiteralPath $dst -Recurse -Force
            }
            Copy-Item -LiteralPath $src -Destination $dst -Recurse -Force
        }
    }

    Remove-Item -LiteralPath $Backup -Recurse -Force
    Write-Host "Local config, database and ignore list restored. Browser profile left untouched (gitignored)."
}

if ($RestoreOnly) {
    Restore-LocalData
    exit 0
}

Push-Location $Repo
try {
    if (-not $SkipProcessCheck -and (Get-Process -Name "avito-radar" -ErrorAction SilentlyContinue)) {
        throw "Stop avito-radar first: it keeps deals.db open."
    }
    if (Test-Path -LiteralPath $Backup) {
        throw "Pending backup exists at $Backup. Run with -RestoreOnly first."
    }
    if (-not (Test-Path -LiteralPath $ConfigPath)) {
        throw "config.json not found in $Repo"
    }

    # 1. Back up everything private outside the repository.
    # Browser profiles are intentionally NOT copied or removed: files like Cookies
    # can be locked by Chrome. They are gitignored and blocked in staging below.
    $Protected = @("config.json", "ignore.txt", "deals.db", "block_state.json", "search_audit_dump.html")
    $present = @()
    New-Item -ItemType Directory -Path $Backup -Force | Out-Null
    foreach ($name in $Protected) {
        $src = Join-Path $Repo $name
        if (Test-Path -LiteralPath $src) {
            Copy-Item -LiteralPath $src -Destination (Join-Path $Backup $name) -Recurse -Force
            $present += $name
        }
    }
    [System.IO.File]::WriteAllText(
        (Join-Path $Backup "manifest.json"),
        ($present | ConvertTo-Json -Compress),
        $Utf8NoBom
    )

    # 2. Sanitize config.json. It is gitignored, but this also protects
    #    against an accidental `git add -f config.json`.
    $raw = [System.IO.File]::ReadAllText($ConfigPath, [System.Text.Encoding]::UTF8)
    $cfg = $raw | ConvertFrom-Json
    $cfg.tg_token = ""
    $cfg.tg_chat_id = 0
    $cfg.tg_api_url = ""
    if ($cfg.PSObject.Properties.Name -contains "tg_proxy") { $cfg.tg_proxy = "" }
    [System.IO.File]::WriteAllText($ConfigPath, ($cfg | ConvertTo-Json -Depth 12), $Utf8NoBom)

    foreach ($name in @("ignore.txt", "deals.db", "block_state.json", "search_audit_dump.html")) {
        $p = Join-Path $Repo $name
        if (Test-Path -LiteralPath $p) {
            Remove-Item -LiteralPath $p -Recurse -Force
        }
    }

    # 3. Stage only files that are safe by design.
    $Safe = @(".gitignore", "README.md", "config.example.json", "main.go", "go.mod", "go.sum", "firmware", "tools")
    git add -A -- $Safe
    if ($LASTEXITCODE -ne 0) { throw "git add failed" }

    # 4. Fail closed if anything sensitive still reached the index.
    $staged = git diff --cached --name-only
    $blocked = @("config.json", "ignore.txt", "deals.db", "block_state.json", "avito-profile/", "chrome-profile/", "search_audit_dump.html")
    foreach ($f in $staged) {
        foreach ($b in $blocked) {
            if ($f -eq $b -or $f.StartsWith($b, [System.StringComparison]::OrdinalIgnoreCase)) {
                throw "Refusing to commit sensitive path: $f"
            }
        }
    }

    $diff = git diff --cached
    if ($diff -match '\d{8,12}:AAG[A-Za-z0-9_-]{20,}') { throw "Telegram token found in staged diff" }
    if ($diff -match '"tg_chat_id"\s*:\s*[1-9]\d{5,}') { throw "Telegram chat id found in staged diff" }
    if ($diff -match '"tg_api_url"\s*:\s*"https?://') { throw "Telegram API URL found in staged diff" }

    if (git diff --cached --quiet) {
        Write-Host "Nothing to commit - tracked files already match HEAD."
    } else {
        git commit -m $Message
        if ($LASTEXITCODE -ne 0) { throw "git commit failed" }
        Write-Host "Clean commit created: $Message"
    }

    Write-Host "Review it with: git show --stat HEAD"
    Write-Host "Then push manually: git push origin HEAD"
}
finally {
    Restore-LocalData
    Pop-Location
}
