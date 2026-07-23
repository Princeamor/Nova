# Builds nova-bridge.exe. Needs Go + MinGW-w64 gcc (cgo). No OpenAL/libopus install
# (gopus vendors + statically compiles Opus).
[CmdletBinding()]
param()
$ErrorActionPreference = "Stop"
Set-Location $PSScriptRoot

# Make Go + MinGW reachable even if not on PATH.
foreach ($p in @("C:\Program Files\Go\bin","C:\Go\bin","$env:LOCALAPPDATA\Programs\Go\bin")) {
    if ((Test-Path (Join-Path $p "go.exe")) -and ($env:Path -notlike "*$p*")) { $env:Path = "$p;$env:Path" }
}
foreach ($p in @("C:\msys64\ucrt64\bin","C:\msys64\mingw64\bin","C:\mingw64\bin")) {
    if ((Test-Path (Join-Path $p "gcc.exe")) -and ($env:Path -notlike "*$p*")) { $env:Path = "$p;$env:Path" }
}

function Require-Cmd($n,$h){ if(-not(Get-Command $n -EA SilentlyContinue)){ throw "'$n' not found. $h" } }
Write-Host "==> Checking toolchain"
Require-Cmd go  "Install Go."
Require-Cmd gcc "Install MinGW-w64 (cgo needs gcc) - e.g. MSYS2 C:\msys64\ucrt64\bin."

$env:CGO_ENABLED = "1"
Write-Host "==> go mod tidy"
go mod tidy
Write-Host "==> Building nova-bridge.exe"
$ldflags = "-s -w -extldflags '-static-libgcc -static-libstdc++'"
go build -trimpath -ldflags "$ldflags" -o nova-bridge.exe .
if (-not (Test-Path .\nova-bridge.exe)) { throw "build did not produce nova-bridge.exe" }
Write-Host "    built: $((Resolve-Path .\nova-bridge.exe).Path)"
Write-Host "Done. Configure config.yaml + `$env:ELEVENLABS_API_KEY, then run: .\nova-bridge.exe --config config.yaml"
