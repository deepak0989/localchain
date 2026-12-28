$ErrorActionPreference = 'Stop'

$projectRoot = Split-Path -Parent $MyInvocation.MyCommand.Path
$exe = Join-Path $projectRoot 'chain.exe'
if (-not (Test-Path -LiteralPath $exe)) {
    & go build -o $exe .
    if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
}

$runRoot = Join-Path $env:TEMP ('localchain-smoke-' + [guid]::NewGuid().ToString('N'))
$node1Dir = Join-Path $runRoot 'node1'
$node2Dir = Join-Path $runRoot 'node2'
$recipientPath = Join-Path $runRoot 'recipient.json'
$node1Process = $null
$node2Process = $null

function Get-FreeLoopbackPort {
    $listener = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
    $listener.Start()
    $port = ([System.Net.IPEndPoint]$listener.LocalEndpoint).Port
    $listener.Stop()
    return $port
}

function Invoke-Chain {
    param([string[]]$Arguments)
    $output = & $exe @Arguments 2>&1
    if ($LASTEXITCODE -ne 0) {
        throw "chain $($Arguments -join ' ') failed: $($output -join "`n")"
    }
    return ($output -join "`n")
}

function Wait-Node {
    param([System.Diagnostics.Process]$Process, [string]$BaseUrl)
    for ($attempt = 0; $attempt -lt 50; $attempt++) {
        if ($Process.HasExited) { throw "Node exited early with code $($Process.ExitCode)" }
        try {
            $health = Invoke-RestMethod -Uri "$BaseUrl/healthz" -TimeoutSec 1
            if ($health.status -eq 'ok') { return }
        } catch {
            Start-Sleep -Milliseconds 200
        }
    }
    throw "Node did not start at $BaseUrl"
}

try {
    New-Item -ItemType Directory -Path $runRoot | Out-Null
    $port1 = Get-FreeLoopbackPort
    $port2 = Get-FreeLoopbackPort
    while ($port2 -eq $port1) { $port2 = Get-FreeLoopbackPort }
    $url1 = "http://127.0.0.1:$port1"
    $url2 = "http://127.0.0.1:$port2"

    $initOutput = Invoke-Chain @('init', '--datadir', $node1Dir, '--alloc', '1000', '--difficulty', '1')
    $genesisAddress = [regex]::Match($initOutput, 'Genesis address: (0x[0-9a-f]{40})').Groups[1].Value
    if (-not $genesisAddress) { throw 'Could not read the generated genesis address' }

    $node1Process = Start-Process -FilePath $exe `
        -ArgumentList "node --datadir `"$node1Dir`" --listen 127.0.0.1:$port1" `
        -WorkingDirectory $projectRoot -PassThru `
        -RedirectStandardOutput (Join-Path $runRoot 'node1.log') `
        -RedirectStandardError (Join-Path $runRoot 'node1.err')
    Wait-Node $node1Process $url1

    $keyOutput = Invoke-Chain @('keygen', '--out', $recipientPath)
    $recipientAddress = [regex]::Match($keyOutput, 'Address: (0x[0-9a-f]{40})').Groups[1].Value
    if (-not $recipientAddress) { throw 'Could not read the generated recipient address' }

    $null = Invoke-Chain @('send', '--node', $url1, '--wallet', (Join-Path $node1Dir 'dev-wallet.json'),
        '--to', $recipientAddress, '--amount', '12.5', '--fee', '0.01')
    $null = Invoke-Chain @('mine', '--node', $url1, '--miner', $genesisAddress)

    $null = Invoke-Chain @('init', '--datadir', $node2Dir, '--peer', $url1)
    $previousPort = $env:PORT
    $previousDataDir = $env:DATA_DIR
    try {
        $env:PORT = [string]$port2
        $env:DATA_DIR = $node2Dir
        $node2Process = Start-Process -FilePath $exe `
            -ArgumentList 'node' `
            -WorkingDirectory $projectRoot -PassThru `
            -RedirectStandardOutput (Join-Path $runRoot 'node2.log') `
            -RedirectStandardError (Join-Path $runRoot 'node2.err')
    } finally {
        if ($null -eq $previousPort) {
            Remove-Item Env:PORT -ErrorAction SilentlyContinue
        } else {
            $env:PORT = $previousPort
        }
        if ($null -eq $previousDataDir) {
            Remove-Item Env:DATA_DIR -ErrorAction SilentlyContinue
        } else {
            $env:DATA_DIR = $previousDataDir
        }
    }
    Wait-Node $node2Process $url2

    $null = Invoke-Chain @('mine', '--node', $url1, '--miner', $genesisAddress)
    $null = Invoke-Chain @('mine', '--node', $url2, '--miner', $recipientAddress)

    $null = Invoke-Chain @('peers', '--node', $url1, '--add', $url2)
    $null = Invoke-Chain @('peers', '--node', $url2, '--add', $url1)
    $null = Invoke-Chain @('sync', '--node', $url1)
    $null = Invoke-Chain @('sync', '--node', $url2)

    $chain1 = Invoke-RestMethod -Uri "$url1/chain" -TimeoutSec 5
    $chain2 = Invoke-RestMethod -Uri "$url2/chain" -TimeoutSec 5
    $hashes1 = @($chain1.blocks | ForEach-Object { $_.hash })
    $hashes2 = @($chain2.blocks | ForEach-Object { $_.hash })
    if (($hashes1 -join ',') -ne ($hashes2 -join ',')) {
        throw 'Nodes did not converge to identical block histories'
    }
    $balance1 = Invoke-RestMethod -Uri "$url1/balance?address=$recipientAddress" -TimeoutSec 5
    $balance2 = Invoke-RestMethod -Uri "$url2/balance?address=$recipientAddress" -TimeoutSec 5
    if ($balance1.balance_atomic -ne $balance2.balance_atomic -or $balance1.nonce -ne $balance2.nonce) {
        throw 'Nodes disagree on recipient balance or nonce after reorg'
    }
    if ($balance1.balance_atomic -ne 1250000000) {
        throw "Unexpected recipient balance after smoke transfer: $($balance1.balance_atomic)"
    }
    Write-Output "PASS: two partitioned nodes synced to $($hashes1.Count) identical blocks; recipient balance and nonce agree."
} finally {
    foreach ($process in @($node1Process, $node2Process)) {
        if ($null -ne $process -and -not $process.HasExited) {
            Stop-Process -Id $process.Id -Force
            $process.WaitForExit()
        }
    }
    if (Test-Path -LiteralPath $runRoot) {
        Remove-Item -LiteralPath $runRoot -Recurse -Force
    }
}
