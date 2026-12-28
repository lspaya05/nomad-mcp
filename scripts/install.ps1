# Downloads Pane Cluster, checks it against the SHA-256 that the release wrote
# here, and runs it: install.ps1 join CODE
# Everything is inside one block, so PowerShell reads all of it before it runs.
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    if ($args.Count -lt 1 -or $args[0] -ne 'join') {
        throw "use the 'join CODE' line that the hub printed"
    }
    switch ($env:PROCESSOR_ARCHITECTURE) {
        'AMD64' { $arch = 'amd64'; $sum = '@SHA_PANE_CLUSTER_WINDOWS_AMD64@' }
        'ARM64' { $arch = 'arm64'; $sum = '@SHA_PANE_CLUSTER_WINDOWS_ARM64@' }
        default { throw "there is no build for $env:PROCESSOR_ARCHITECTURE" }
    }
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $dir = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
    New-Item -ItemType Directory $dir | Out-Null
    try {
        $exe = Join-Path $dir 'pane-cluster.exe'
        Invoke-WebRequest -UseBasicParsing -OutFile $exe -Uri "https://github.com/lspaya05/nomad-mcp/releases/download/@VERSION@/pane-cluster_windows_$arch.exe"
        if ((Get-FileHash -Algorithm SHA256 $exe).Hash -ne $sum) {
            throw 'the download does not match its SHA-256, so it was not run'
        }
        & $exe @args
        # Not exit: this may be the person's own window.
        if ($LASTEXITCODE -ne 0) { throw "pane-cluster failed with exit code $LASTEXITCODE" }
    } finally {
        Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue
    }
} @args
