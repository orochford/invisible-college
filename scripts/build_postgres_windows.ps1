# Build the Windows PostgreSQL 16 + pgvector tree for the packaged app: EDB's binaries zip (sha256 recorded),
# trimmed, plus pgvector built with MSVC against it. Run from a Developer PowerShell (cl.exe and nmake on PATH;
# in CI: ilammy/msvc-dev-cmd).
#
#   pwsh scripts/build_postgres_windows.ps1 -Out dist     # -> dist\pgsql\{bin,lib,share,licenses,BUILDINFO.txt}
#
# EDB_SHA256 pins the zip (the hash of the 16.16-1 download; EDB publishes no checksum file for the zips).
param(
  [string]$Out = "dist",
  [string]$PgVersion = $(if ($env:PG_VERSION) { $env:PG_VERSION } else { "16.16" }),
  [string]$EdbBuild = "1",
  [string]$EdbSha256 = $(if ($env:EDB_SHA256) { $env:EDB_SHA256 } else { "5c0d06f3d26a929ecb36dd931409f1e51a4181355794a259b90aae8bffc57a9f" }),
  [string]$PgvectorTag = $(if ($env:PGVECTOR_TAG) { $env:PGVECTOR_TAG } else { "v0.8.7" })
)
$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"
$keepBin = "postgres","initdb","pg_ctl","psql","pg_dump","pg_restore","pg_isready"

New-Item -ItemType Directory -Force $Out | Out-Null
$Out = (Resolve-Path $Out).Path
$pg = Join-Path $Out "pgsql"
if (Test-Path $pg) { Remove-Item -Recurse -Force $pg }
$work = Join-Path ([IO.Path]::GetTempPath()) ("pgbuild-" + [guid]::NewGuid())
New-Item -ItemType Directory $work | Out-Null

$url = "https://get.enterprisedb.com/postgresql/postgresql-$PgVersion-$EdbBuild-windows-x64-binaries.zip"
$zip = Join-Path $work "pg.zip"
Invoke-WebRequest -Uri $url -OutFile $zip
$sha = (Get-FileHash -Algorithm SHA256 $zip).Hash.ToLower()
if ($EdbSha256 -and $sha -ne $EdbSha256.ToLower()) { throw "EDB zip sha256 $sha, expected $EdbSha256" }
Write-Host "EDB zip sha256 $sha"
Expand-Archive -Path $zip -DestinationPath $work
$src = Join-Path $work "pgsql"

# what the zip says about licences (copied into licenses/ below)
Get-ChildItem -Recurse $src -Include *licen*,*copying*,*copyright*,*notice* -File |
  Where-Object { $_.FullName -notmatch "\\pgAdmin 4\\|\\StackBuilder\\" } |
  ForEach-Object { Write-Host "licence file: $($_.FullName.Substring($src.Length))" }

# pgvector against the zip's headers and postgres.lib
git clone -q --depth 1 --branch $PgvectorTag https://github.com/pgvector/pgvector (Join-Path $work "pgvector")
$pgvCommit = (git -C (Join-Path $work "pgvector") rev-parse HEAD).Trim()
Push-Location (Join-Path $work "pgvector")
$env:PGROOT = $src
nmake /nologo /F Makefile.win
if ($LASTEXITCODE -ne 0) { throw "pgvector build failed" }
nmake /nologo /F Makefile.win install
if ($LASTEXITCODE -ne 0) { throw "pgvector install failed" }
Pop-Location

# the trimmed tree: the programs the app runs and every DLL beside them, the server modules, share/
New-Item -ItemType Directory -Force "$pg\bin","$pg\lib","$pg\licenses" | Out-Null
foreach ($b in $keepBin) { Copy-Item "$src\bin\$b.exe" "$pg\bin\" }
# every DLL beside postgres.exe except pgAdmin/StackBuilder's wxWidgets and EDB's test plugin
Get-ChildItem "$src\bin\*.dll" | Where-Object { $_.Name -notmatch "^(wx|testplug)" } | Copy-Item -Destination "$pg\bin\"
Copy-Item "$src\lib\*.dll" "$pg\lib\"
Copy-Item -Recurse "$src\share" "$pg\share"
foreach ($d in "doc","man") { if (Test-Path "$pg\share\$d") { Remove-Item -Recurse -Force "$pg\share\$d" } }

# licences: PostgreSQL's (EDB's zip has none of its own: the binaries are the PostgreSQL Licence), pgvector's,
# and whatever third-party licence texts the zip ships for the libraries beside postgres.exe
Invoke-WebRequest -Uri "https://raw.githubusercontent.com/postgres/postgres/REL_$($PgVersion.Replace('.','_'))/COPYRIGHT" -OutFile "$pg\licenses\PostgreSQL-COPYRIGHT.txt"
Copy-Item (Join-Path $work "pgvector\LICENSE") "$pg\licenses\pgvector-LICENSE.txt"
Get-ChildItem $src -Include *licen* -File -Recurse -Depth 0 |
  Where-Object { $_.Name -notmatch "pgAdmin|StackBuilder" } |
  ForEach-Object { Copy-Item $_.FullName ("$pg\licenses\edb-" + ($_.FullName.Substring($src.Length + 1) -replace "[\\/ ]","_")) }

$dlls = (Get-ChildItem "$pg\bin\*.dll" | ForEach-Object Name) -join " "
@"
PostgreSQL $PgVersion (EDB Windows x64 binaries, build $EdbBuild) + pgvector $($PgvectorTag.TrimStart('v')) built with MSVC ($(Get-Date -Format u))
postgresql: $url
  sha256 $sha
pgvector: https://github.com/pgvector/pgvector tag $PgvectorTag commit $pgvCommit (Makefile.win, OPTFLAGS empty)
bin: $($keepBin -join " ")
bin DLLs (from the EDB zip): $dlls
removed from the zip: pgAdmin 4, StackBuilder, doc, include, symbols, the other programs, static/import libraries
licences: licenses\PostgreSQL-COPYRIGHT.txt (PostgreSQL Licence), licenses\pgvector-LICENSE.txt, licenses\edb-* (texts found in the zip)
"@ | Set-Content -Encoding utf8 "$pg\BUILDINFO.txt"

Remove-Item -Recurse -Force $work
$size = (Get-ChildItem -Recurse $pg | Measure-Object -Sum Length).Sum / 1MB
Write-Host ("pgsql: $pg ({0:N0} MB)" -f $size)
