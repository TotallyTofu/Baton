# Checks a change before it lands: formatting, vet, build, every test (run
# fresh, in random order) and the dashboard's scripts. The pre-commit hook
# and CI run the same steps.
#
#   powershell -File scripts\check.ps1
#
# Exit code 0 means every step passed.
$ErrorActionPreference = 'Continue'
Set-Location (Split-Path $PSScriptRoot -Parent)
$failed = @()

function Step([string]$name, [scriptblock]$run) {
  Write-Host "== $name" -ForegroundColor Cyan
  $global:LASTEXITCODE = 0
  & $run
  if ($LASTEXITCODE -ne 0) { $script:failed += $name }
}

Step 'gofmt' {
  $bad = gofmt -l cmd internal
  if ($bad) { Write-Host "needs gofmt -w:"; $bad; $global:LASTEXITCODE = 1 }
}
Step 'go vet' { go vet ./... }
Step 'go build' { go build ./... }
Step 'go test' { go test -count=1 -shuffle=on ./... }
if (Get-Command node -ErrorAction SilentlyContinue) {
  Step 'dashboard scripts' {
    foreach ($f in Get-ChildItem internal\server\web\*.js) {
      node --check $f.FullName
      if ($LASTEXITCODE -ne 0) { break }
    }
  }
} else {
  Write-Host '== dashboard scripts: skipped, node is not installed'
}

if ($failed.Count -gt 0) {
  Write-Host "FAILED: $($failed -join ', ')" -ForegroundColor Red
  exit 1
}
Write-Host 'All checks passed.' -ForegroundColor Green
exit 0
