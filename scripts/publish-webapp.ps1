# Publishes the MyDesk web app (clientweb/) to GitHub Pages for free, so phones
# can open it at https://<you>.github.io/<repo>/ without installing anything.
# It's only static files: there's no server and no account data, and the
# app contains no secrets.
#
# Needs: git and the GitHub CLI (gh), logged in once with:  gh auth login
#
#   .\scripts\publish-webapp.ps1                 # repo "mydesk-app"
#   .\scripts\publish-webapp.ps1 -Repo my-desk   # another repo name
param([string]$Repo = 'mydesk-app')
$ErrorActionPreference = 'Stop'
foreach ($tool in 'git', 'gh') {
    if (-not (Get-Command $tool -ErrorAction SilentlyContinue)) { throw "$tool is not installed" }
}
$owner = (gh api user --jq .login).Trim()
if (-not $owner) { throw 'Run  gh auth login  first' }

$root = Split-Path -Parent $PSScriptRoot
$work = Join-Path $env:TEMP "mydesk-pages-$Repo"
if (Test-Path $work) { Remove-Item -Recurse -Force $work }
New-Item -ItemType Directory $work | Out-Null
Get-ChildItem (Join-Path $root 'clientweb') -File | Where-Object { $_.Name -notlike '*.test.mjs' } |
    Copy-Item -Destination $work
New-Item -ItemType File (Join-Path $work '.nojekyll') | Out-Null

Push-Location $work
try {
    git init -q -b main
    git add -A
    git commit -q -m "MyDesk web app"
    $exists = $true
    gh repo view "$owner/$Repo" *> $null
    if ($LASTEXITCODE -ne 0) { $exists = $false }
    if (-not $exists) {
        gh repo create $Repo --public --source . --push --description 'MyDesk web app (static PWA)' | Out-Null
        gh api -X POST "repos/$owner/$Repo/pages" -f 'source[branch]=main' -f 'source[path]=/' | Out-Null
    } else {
        git remote add origin "https://github.com/$owner/$Repo.git"
        git push -q -f origin main
    }
} finally { Pop-Location }

$url = "https://$owner.github.io/$Repo/"
Write-Host "Published. In a minute or two the app is live at:" -ForegroundColor Green
Write-Host "  $url"
Write-Host "Open it on your phone and use 'Add to Home screen'."
