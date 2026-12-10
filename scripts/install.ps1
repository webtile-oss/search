# Install the webtile-search binary from a GitHub release on Windows, verifying its SHA-256 checksum
# first, then connect it to agent tools with "webtile-search setup".
#
# For installing multiple Webtile products together, use the unified installer instead:
#   irm https://webtile.sh/install.ps1 | iex
#
# Standalone usage, in Windows PowerShell 5.1 or PowerShell 7:
#   irm https://raw.githubusercontent.com/webtile-oss/search/main/scripts/install.ps1 | iex
#
# Environment variables:
#   VERSION      Release to install, with or without leading v. Default: latest release.
#   INSTALL_DIR  Destination folder. Default: $env:LOCALAPPDATA\Programs\webtile-search.
#   BASE_URL     Directory URL holding the release archive and checksums.txt.
#   NO_SETUP     Set to 1 to skip "webtile-search setup".
#   ALLOW_ROOT   Set to 1 to allow running as Administrator. Default: refused.
#   FORCE        Set to 1 to replace a webtile-search.exe owned by Scoop.
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'

    $WebtileSearchRepository = 'webtile-oss/search'
    $LatestReleaseApi = "https://api.github.com/repos/$WebtileSearchRepository/releases/latest"
    $ReleaseBaseUrl = "https://github.com/$WebtileSearchRepository/releases/download"

    function Get-WebtileSearchArch {
        $raw = $env:PROCESSOR_ARCHITEW6432
        if ([string]::IsNullOrEmpty($raw)) { $raw = $env:PROCESSOR_ARCHITECTURE }
        if ([string]::IsNullOrEmpty($raw)) { $raw = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString() }
        switch ($raw.ToUpperInvariant()) {
            'AMD64' { return 'amd64' }
            'X64' { return 'amd64' }
            'ARM64' { return 'arm64' }
            default { throw "unsupported architecture: $raw" }
        }
    }

    function Get-WebtileSearchVersion {
        if (-not [string]::IsNullOrEmpty($env:VERSION)) {
            return $env:VERSION.TrimStart('v')
        }
        $release = Invoke-RestMethod -Uri $LatestReleaseApi -UseBasicParsing
        $tag = [string]$release.tag_name
        if ([string]::IsNullOrEmpty($tag)) { throw 'could not read the latest release version from the GitHub API' }
        return $tag.TrimStart('v')
    }

    function Get-WebtileSearchFile([string]$Url, [string]$Path, [bool]$HttpsOnly) {
        if ($HttpsOnly -and -not $Url.StartsWith('https://', [System.StringComparison]::OrdinalIgnoreCase)) {
            throw "refusing non-HTTPS URL: $Url"
        }
        try {
            Invoke-WebRequest -UseBasicParsing -Uri $Url -OutFile $Path
        }
        catch {
            throw "download failed: $Url ($($_.Exception.Message))"
        }
    }

    function Get-ExpectedSha256([string]$ChecksumsPath, [string]$AssetName) {
        $found = @()
        foreach ($line in Get-Content -LiteralPath $ChecksumsPath) {
            if ($line -match '^([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $AssetName) {
                $found += $Matches[1].ToLowerInvariant()
            }
        }
        if ($found.Count -ne 1) { throw "checksums.txt has no unique entry for $AssetName" }
        return $found[0]
    }

    function Test-WebtileSearchElevated {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) { return $false }
        $identity = [System.Security.Principal.WindowsIdentity]::GetCurrent()
        $principal = New-Object System.Security.Principal.WindowsPrincipal($identity)
        return $principal.IsInRole([System.Security.Principal.WindowsBuiltInRole]::Administrator)
    }

    function Add-WebtileSearchUserPath([string]$Folder) {
        if ([System.Environment]::OSVersion.Platform -ne [System.PlatformID]::Win32NT) { return $false }
        $wanted = $Folder.TrimEnd('\', '/')
        $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
        try {
            $raw = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $entries = @($raw -split ';' | Where-Object { $_ -ne '' })
            foreach ($entry in $entries) {
                $expanded = [Environment]::ExpandEnvironmentVariables($entry)
                if (($entry.TrimEnd('\', '/') -ieq $wanted) -or ($expanded.TrimEnd('\', '/') -ieq $wanted)) { return $false }
            }
            $newPath = (@($entries) + $Folder) -join ';'
            $key.SetValue('Path', $newPath, [Microsoft.Win32.RegistryValueKind]::ExpandString)
        }
        finally {
            $key.Close()
        }
        [Environment]::SetEnvironmentVariable('WEBTILE_SEARCH_PATH_REFRESH', '1', 'User')
        [Environment]::SetEnvironmentVariable('WEBTILE_SEARCH_PATH_REFRESH', $null, 'User')
        return $true
    }

    function Test-IsReparsePoint([string]$Path) {
        if (-not (Test-Path -LiteralPath $Path)) { return $false }
        $item = Get-Item -LiteralPath $Path -Force -ErrorAction SilentlyContinue
        if ($null -eq $item) { return $false }
        return [bool]($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint)
    }

    function Test-IsPackageManagerPath([string]$Path) {
        $norm = $Path.Replace('/', '\')
        foreach ($seg in @('\scoop\', '\chocolatey\', '\ProgramData\chocolatey\', '\Windows\', '\Program Files\', '\Program Files (x86)\', '\go\bin\')) {
            if ($norm.IndexOf($seg, [System.StringComparison]::OrdinalIgnoreCase) -ge 0) {
                return $true
            }
        }
        return $false
    }

    function Test-HasWebtileMarker([string]$Path, [string]$Repo) {
        if (-not (Test-Path -LiteralPath $Path -PathType Leaf)) { return $false }
        $bytes = [System.IO.File]::ReadAllBytes($Path)
        $text = [System.Text.Encoding]::ASCII.GetString($bytes)
        return $text.IndexOf("github.com/$Repo", [System.StringComparison]::Ordinal) -ge 0
    }

    function Install-WebtileSearchBinary([string]$Binary, [string]$Dest) {
        $old = "$Dest.old"
        if (Test-Path -LiteralPath $Dest -PathType Leaf) {
            Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
            if (Test-Path -LiteralPath $old) { throw "$old is in use; close webtile-search and run the install again" }
            Move-Item -LiteralPath $Dest -Destination $old -Force
        }
        try {
            Copy-Item -LiteralPath $Binary -Destination $Dest -Force
        }
        catch {
            if (Test-Path -LiteralPath $old -PathType Leaf) {
                Remove-Item -LiteralPath $Dest -Force -ErrorAction SilentlyContinue
                Move-Item -LiteralPath $old -Destination $Dest -Force
            }
            throw
        }
        Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
    }

    function Invoke-WebtileSearchInstall {
        $arch = Get-WebtileSearchArch
        if (Test-WebtileSearchElevated) {
            if ($env:ALLOW_ROOT -ne '1') {
                throw 'refusing to run as Administrator; run it from your own account, or set ALLOW_ROOT=1'
            }
            Write-Warning 'running as Administrator because ALLOW_ROOT=1; the agents of this account will be configured'
        }

        $version = Get-WebtileSearchVersion
        $releaseArch = $arch
        if ($arch -eq 'arm64') {
            $releaseArch = 'amd64'
            Write-Output 'Windows ARM64 has no arm64 archive; installing the amd64 build, which runs under emulation.'
        }
        $asset = "webtile-search_${version}_windows_${releaseArch}.zip"
        $baseUrl = $env:BASE_URL
        $httpsOnly = [string]::IsNullOrEmpty($baseUrl)
        if ($httpsOnly) { $baseUrl = "$ReleaseBaseUrl/v$version" }
        $baseUrl = $baseUrl.TrimEnd('/')

        $installDir = $env:INSTALL_DIR
        if ([string]::IsNullOrEmpty($installDir)) {
            if ([string]::IsNullOrEmpty($env:LOCALAPPDATA)) { throw 'LOCALAPPDATA is not set; set INSTALL_DIR' }
            $installDir = Join-Path $env:LOCALAPPDATA 'Programs\webtile-search'
        }
        $dest = Join-Path $installDir 'webtile-search.exe'
        $onSessionPath = @($env:Path -split ';' | Where-Object { $_.TrimEnd('\', '/') -ieq $installDir.TrimEnd('\', '/') }).Count -gt 0

        $tmp = Join-Path ([IO.Path]::GetTempPath()) ('webtile-search-install-' + [guid]::NewGuid().ToString('N'))
        New-Item -ItemType Directory -Path $tmp | Out-Null
        try {
            $archive = Join-Path $tmp $asset
            $sums = Join-Path $tmp 'checksums.txt'
            Get-WebtileSearchFile "$baseUrl/$asset" $archive $httpsOnly
            Get-WebtileSearchFile "$baseUrl/checksums.txt" $sums $httpsOnly

            $expected = Get-ExpectedSha256 $sums $asset
            $actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
            if ($actual -ne $expected) { throw "SHA-256 mismatch for ${asset}: expected $expected, got $actual" }

            $extract = Join-Path $tmp 'extract'
            Expand-Archive -LiteralPath $archive -DestinationPath $extract -Force
            $binary = Join-Path $extract 'webtile-search.exe'
            if ((Test-IsReparsePoint $binary) -or -not (Test-Path -LiteralPath $binary -PathType Leaf)) { throw "archive $asset does not contain regular webtile-search.exe" }

            if (Test-Path -LiteralPath $dest -PathType Container) { throw "$dest is a folder; remove it or set INSTALL_DIR" }
            if (Test-IsPackageManagerPath $dest) {
                if ($env:FORCE -ne '1') {
                    throw "$dest is in a package-manager path; upgrade with your package manager or set FORCE=1"
                }
                Write-Warning "overwriting package-managed path $dest"
            }
            if (Test-IsReparsePoint $dest) {
                if ($env:FORCE -ne '1') {
                    throw "$dest is a symlink/reparse point not owned by install.ps1; remove it or set FORCE=1"
                }
                Write-Warning "replacing reparse point $dest"
                Remove-Item -LiteralPath $dest -Force
            }
            elseif ((Test-Path -LiteralPath $dest -PathType Leaf) -and (-not (Test-HasWebtileMarker $dest $WebtileSearchRepository))) {
                if ($env:FORCE -ne '1') {
                    throw "$dest already exists and does not appear to be webtile-search.exe; remove it or set FORCE=1"
                }
                Write-Warning "overwriting existing file $dest"
            }
            New-Item -ItemType Directory -Force -Path $installDir | Out-Null
            Install-WebtileSearchBinary $binary $dest
        }
        finally {
            Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
        }

        Write-Output "installed webtile-search $version to $dest"

        $pathAdded = Add-WebtileSearchUserPath $installDir
        if ($pathAdded) {
            Write-Output "added $installDir to your user PATH; open a new terminal to use webtile-search elsewhere"
        }

        $setupStatus = 0
        if ($env:NO_SETUP -eq '1') {
            Write-Output 'setup skipped; run: webtile-search setup'
        }
        else {
            $setupArgs = @('setup')
            if ($env:ALLOW_ROOT -eq '1') {
                $setupArgs += '--allow-root'
            }
            & $dest @setupArgs
            $setupStatus = $LASTEXITCODE
        }
        if (-not $onSessionPath) {
            $env:Path = $env:Path + ';' + $installDir
        }
        if ($setupStatus -ne 0) { throw "webtile-search setup exited with status $setupStatus" }
    }

    Invoke-WebtileSearchInstall
}
