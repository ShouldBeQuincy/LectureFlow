# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) 2026 LectureFlow contributors. Licensed under the GNU AGPL v3 or later; see LICENSE.
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).ProviderPath
$tempRoot = [System.IO.Path]::GetTempPath()
$scratch = Join-Path $tempRoot ('make-agent-test-' + [guid]::NewGuid().ToString('N'))
$originalPath = $env:PATH
$originalGOOS = $env:GOOS
$originalGOARCH = $env:GOARCH
$originalCGO = $env:CGO_ENABLED
try {
  New-Item -ItemType Directory -Path (Join-Path $scratch 'desktop') -Force | Out-Null
  Copy-Item -LiteralPath (Join-Path $root 'make.ps1') -Destination $scratch
  if ((Get-Content -LiteralPath (Join-Path $scratch 'make.ps1') -Raw) -match '\bGet-FileHash\b') {
    throw 'make.ps1 still calls Get-FileHash'
  }
  Set-Content -LiteralPath (Join-Path $scratch 'desktop\package.json') -Value '{"version":"0.0.0"}'
  function go {
    $i = [array]::IndexOf($args, '-o')
    if ($i -lt 0) { throw 'go build output missing' }
    $out = Join-Path $scratch $args[$i + 1]
    New-Item -ItemType Directory -Path (Split-Path $out) -Force | Out-Null
    [System.IO.File]::WriteAllBytes($out, [byte[]](1, 2, 3, 4))
    $global:LASTEXITCODE = 0
  }
  function Get-FileHash { throw 'Get-FileHash is unavailable' }
  & (Join-Path $scratch 'make.ps1') agent
  if ($LASTEXITCODE -ne 0) { throw "make.ps1 agent returned $LASTEXITCODE" }
  $kit = Get-Content -LiteralPath (Join-Path $scratch 'tools\lf-agent\kit.json') -Raw | ConvertFrom-Json
  $sha = [System.Security.Cryptography.SHA256]::Create()
  try { $want = [System.BitConverter]::ToString($sha.ComputeHash([byte[]](1, 2, 3, 4))).Replace('-', '').ToLowerInvariant() }
  finally { $sha.Dispose() }
  foreach ($platform in @('linux-x64', 'darwin-arm64', 'windows-x64')) {
    if ($kit.builds.$platform -ne $want) { throw "$platform hash mismatch: $($kit.builds.$platform)" }
  }
  Write-Output 'make.ps1 agent hashes: ok'
  # Exercise the test task in the copied tree. Stub the final script so
  # dispatch is observable without recursively running this test.
  $scriptDir = New-Item -ItemType Directory -Path (Join-Path $scratch 'scripts')
  Set-Content -LiteralPath (Join-Path $scriptDir 'test_make_agent.ps1') -Value '$calls.Add("agent hashes")'
  $systemNode = New-Item -ItemType Directory -Path (Join-Path $scratch 'system-node')
  New-Item -ItemType File -Path (Join-Path $systemNode 'node.exe') | Out-Null
  foreach ($source in @('system', 'portable')) {
    $env:PATH = $systemNode.FullName
    $expectedDir = $systemNode
    if ($source -eq 'portable') {
      $expectedDir = New-Item -ItemType Directory -Path (Join-Path $scratch 'tools\node')
      New-Item -ItemType File -Path (Join-Path $expectedDir 'node.exe') | Out-Null
    }
    $calls = New-Object 'System.Collections.Generic.List[string]'
    & {
      function go {
        if ((Get-Command node.exe).Source -ne (Join-Path $expectedDir 'node.exe')) {
          throw "go $($args[0]) did not find the $source Node"
        }
        $calls.Add($args[0])
        $global:LASTEXITCODE = 0
      }
      & (Join-Path $scratch 'make.ps1') test
    }
    if ($LASTEXITCODE -ne 0 -or ($calls -join ',') -ne 'vet,test,agent hashes') {
      throw "unexpected test dispatch with $source Node: $calls (exit $LASTEXITCODE)"
    }
  }
  Write-Output 'make.ps1 test dispatch: ok'
} finally {
  $env:PATH = $originalPath
  $env:GOOS = $originalGOOS
  $env:GOARCH = $originalGOARCH
  $env:CGO_ENABLED = $originalCGO
  Set-Location $root
  $resolved = [System.IO.Path]::GetFullPath($scratch)
  $allowed = [System.IO.Path]::GetFullPath($tempRoot)
  if (!$resolved.StartsWith($allowed, [System.StringComparison]::OrdinalIgnoreCase)) { throw 'scratch path outside system temp' }
  if (Test-Path -LiteralPath $resolved) { Remove-Item -LiteralPath $resolved -Recurse -Force }
}
