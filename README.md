# LocalChain

LocalChain is a standalone native-coin Layer-1 learning project. Go standard library only: no external Go modules, contracts, hosted APIs, third-party explorers, or framework.

> **PUBLIC DEMO TESTNET — NO REAL VALUE.** This coin is for testing only, is not listed or redeemable, and must not be traded or used for real funds.

## Windows setup and tests

Install Go once if needed, then open a new PowerShell window:

```powershell
winget install --id GoLang.Go -e
```

In the project directory:

```powershell
Set-Location 'D:\deepak\my project\AI PROJECT\BlockChain'
go version
go test -count=1 ./...
go vet ./...
go build -o chain.exe .
```

If Windows blocks Go's test executable under `%TEMP%`, point Go's build temp at the workspace for the test run:

```powershell
New-Item -ItemType Directory -Force .\.gotmp | Out-Null
$env:GOTMPDIR = (Resolve-Path .\.gotmp).Path
go test -count=1 ./...
Remove-Item -LiteralPath .\.gotmp -Recurse -Force
Remove-Item Env:GOTMPDIR
```

Race-detector validation requires a C toolchain and `CGO_ENABLED=1`. The
GitHub Actions workflow runs it on Ubuntu. On Windows, install a compatible C
toolchain and use the workspace-local `GOTMPDIR` workaround above if test
executables cannot run from `%TEMP%`:

```powershell
$env:CGO_ENABLED = '1'
go test -race ./...
```

To run the scripted two-node partition/fork/heal/sync test after building:

```powershell
.\smoke.ps1
```

The script uses a unique temporary directory and loopback ports, verifies `/healthz`, starts its second node from `PORT`/`DATA_DIR`, checks a signed transfer, conflicting blocks, peer sync, identical block hashes and balances, and stops only the node processes it started.

## Render Web Service (learning deployment)

The node reads `PORT` and binds `0.0.0.0:$PORT` when Render provides `PORT`;
without it, local startup remains `127.0.0.1:8080`. `DATA_DIR` defaults to
`data` and can be set for both `init` and `node`. The Render start script
initializes a fresh data directory once, then starts the node.

Create a Render **Web Service** using the native Go runtime and set:

- **Build Command:** `go build -trimpath -o localchain .`
- **Start Command:** `sh ./render-start.sh`
- **Health Check Path:** `/healthz`
- **Environment:** `DATA_DIR=/var/data`; set a strong `LOCALCHAIN_ADMIN_TOKEN`
  using Render's secret environment-variable support. `PORT` is supplied by
  Render. Optional `INITIAL_ALLOCATION` (coins) and `DIFFICULTY` (0-5) apply
  only when the data directory is initialized for the first time.
- **Disk:** attach a persistent disk mounted at `/var/data`. Persistent disks
  require a plan that supports them; verify current Render pricing/availability.

With the disk mounted at `/var/data`, `state.json`, its backup, and the generated
development wallet remain on the disk across service restarts and deploys. The
node reloads and validates that state at startup. If the disk is removed or
replaced, a fresh directory is initialized as a different chain; without a
persistent disk, instance-local state can disappear on restart or replacement.

`render-start.sh` refuses to start without `LOCALCHAIN_ADMIN_TOKEN`. When set,
the token is required as `Authorization: Bearer <token>` for transaction
submission, mining, sync, and peer registration. The CLI's write commands read
the same token from the local `LOCALCHAIN_ADMIN_TOKEN` environment variable.
The token does not enable authenticated peer-to-peer sync; peer URLs remain
loopback-only.
Use the Render HTTPS service URL for CLI requests that carry this token; never
send it over plain HTTP except to a loopback development node.

Alternatively, deploy with the included [Dockerfile](./Dockerfile). Render's
Docker runtime builds the Dockerfile and uses its `CMD`; the same environment
variables and `/var/data` persistent-disk mount apply. For local Docker, provide
a volume mounted at `/var/data` and set `LOCALCHAIN_ADMIN_TOKEN`.

Without a persistent disk, chain state and the generated plaintext development
wallet can be lost when the service is replaced. This is a learning deployment
only: the HTTP API has no TLS of its own, the admin token is a single shared
secret, and this chain is not safe for real funds or production consensus.

## CLI runbook

Start node 1 in PowerShell window 1:

```powershell
.\chain.exe init --datadir .\data --reset --alloc 1000000 --difficulty 2
.\chain.exe node --datadir .\data --listen 127.0.0.1:8080
```

Record the printed genesis address. Its private key is in `.\data\dev-wallet.json`. `--reset` deletes this chain's primary/backup state and dev wallet before creating a new genesis.

Create a recipient and send/mine/query from window 2. Replace the address placeholders with the actual printed addresses:

```powershell
.\chain.exe keygen --out .\recipient.json
.\chain.exe balance --node http://127.0.0.1:8080 --address <RECIPIENT_ADDRESS>
.\chain.exe send --node http://127.0.0.1:8080 --wallet .\data\dev-wallet.json --to <RECIPIENT_ADDRESS> --amount 12.5 --fee 0.01
.\chain.exe mine --node http://127.0.0.1:8080 --miner <GENESIS_ADDRESS>
.\chain.exe blocks --node http://127.0.0.1:8080
.\chain.exe balance --node http://127.0.0.1:8080 --address <RECIPIENT_ADDRESS>
```

Start node 2 from node 1's current chain in a third window:

```powershell
.\chain.exe init --datadir .\node2 --peer http://127.0.0.1:8080
.\chain.exe node --datadir .\node2 --listen 127.0.0.1:8081
```

Both nodes are initially unconnected after startup. Mine a competing empty block on each, register peers to heal the partition, sync both, and compare status:

```powershell
.\chain.exe mine --node http://127.0.0.1:8080 --miner <GENESIS_ADDRESS>
.\chain.exe mine --node http://127.0.0.1:8081 --miner <GENESIS_ADDRESS>
.\chain.exe peers --node http://127.0.0.1:8080 --add http://127.0.0.1:8081
.\chain.exe peers --node http://127.0.0.1:8081 --add http://127.0.0.1:8080
.\chain.exe peers --node http://127.0.0.1:8080
.\chain.exe sync --node http://127.0.0.1:8080
.\chain.exe sync --node http://127.0.0.1:8081
.\chain.exe status --node http://127.0.0.1:8080
.\chain.exe status --node http://127.0.0.1:8081
```

Replace placeholders before running; angle-bracket text is not PowerShell syntax. `sync` fetches/validates headers, then complete blocks when a candidate chain is preferred. It replays the ledger from genesis and retains only mempool transactions still valid on the selected chain.

## CLI command summary

- `init --datadir PATH [--reset] [--alloc COINS] [--difficulty 0..5]` creates a random chain ID and genesis allocation; `init --datadir PATH --peer URL` copies a validated chain.
- `keygen --out PATH` creates an Ed25519 wallet. `balance`, `send`, `mine`, `peers`, `sync`, `status`, and `blocks` take `--node URL`.
- `peers --node URL` lists peers; add with `peers --node URL --add http://127.0.0.1:PORT`.
- Peer URLs are HTTP loopback only (`localhost`, `127.0.0.0/8`, or `::1`); the API has no peer removal command, so reset/reconfigure the data directory to remove saved peers.
- Demo console: `GET /` shows status and provides balance/block lookups plus an authenticated mining form. It never accepts a wallet private key; use the local CLI for Ed25519-signed transfers. `GET /status` and `/peers` provide JSON; `/status` includes `network_mode=PUBLIC_DEMO_TESTNET` and an explicit no-value notice.
- HTTP: `GET /height`, `/headers?from=N&limit=N`, `/block?index=N`, `/chain`, `/status`, `/balance?address=...`, `/peers`; `POST /tx`, `/mine`, `/sync`, `/peers`.
- Operational endpoints: `GET /healthz`, `/readyz`, and `/metrics`. Responses and metrics are process-local and are not an external monitoring or alerting system.
- Optional `node --public-rpc-listen 0.0.0.0:8082` serves read-only RPC on a separate listener; it has no TLS or authentication and should not be exposed directly to the Internet. The validator/control listener remains loopback-only.
- COIN has 8 decimal places. The flat minimum transaction fee is one atomic unit; fees are paid to the block miner. There is no block subsidy or fee-per-byte market.

## Consensus, state, and persistence

- Transaction signatures use deterministic fixed-width binary encoding with a `LOCALCHAIN/TRANSACTION/SIGNATURE/v1` domain and the random 32-byte chain ID. Transaction IDs, Merkle leaves/nodes, and block headers each have separate versioned domains.
- Addresses are lowercase `0x` plus 20 bytes, derived from SHA-256 of the Ed25519 public key. Public keys and signatures must be exactly 32 and 64 bytes.
- Blocks use a deterministic ordered Merkle root and toy PoW requiring 0-5 leading zero hex nibbles. Transaction order is sender then nonce. Block fee payout must equal the included fees.
- Chain choice compares cumulative work, then height, then the lexicographically smaller tip hash. Work per block is modeled as `16^difficulty`; difficulty is fixed by genesis for this toy chain.
- `state.json` is a checksummed envelope written to a same-directory temp file, flushed, then renamed. The previous valid state is retained as `state.json.bak`; startup validates integrity and chain rules and can recover from that backup.
- The project has no non-standard Go imports; `go.mod` contains only the module name and Go version.

## Concurrency, security, and remaining limitations

Handlers use state locks, bounded request sizes, per-route/IP in-process rate limits, HTTP read/write/header/idle timeouts, outbound peer timeouts, and request-context cancellation for mining/sync. Mining runs outside the state lock and rejects a result if the tip or mempool changed before commit. The scripted smoke test checks two-node reorg convergence. Rate limits and metrics are best-effort process-local controls, not protection against distributed denial of service.

This is strictly a public demo/testnet, not a tradeable asset or a chain for real funds. The server itself has no TLS; bearer auth is optional outside `render-start.sh` and protects write routes only, while read RPC remains public. Peer sync is manually triggered, peer discovery/broadcast and authenticated peer identity are absent, wallets are plaintext files, and checksums detect corruption but do not authenticate state. The in-process per-IP limiter is not a network-edge control, and full-chain RPC has no production traffic/admission budget. The toy PoW, work model, and fork rule provide no production security or finality. The JSON store has no segmented/indexed migration implementation. Go can flush the temp file; directory-entry durability varies by filesystem (Windows does not expose a portable directory `fsync` through Go's standard `os` API), so backup recovery is retained as an additional safeguard. Pre-audit `state.json` files use an incompatible format; back them up before using `init --reset`.

See [SECURITY.md](./SECURITY.md) for safe handling, [UPGRADING.md](./UPGRADING.md) for the unimplemented storage migration design, and [RELEASE_CHECKLIST.md](./RELEASE_CHECKLIST.md) for the explicit current no-go blockers. CI checks formatting, standard-library-only dependencies, vet, deterministic same-runner builds, tests, and `CGO_ENABLED=1 go test -race ./...`; passing CI does not establish production readiness.
