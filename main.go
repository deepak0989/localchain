package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxHTTPBodyBytes = 1 << 20
	demoNetworkMode  = "PUBLIC_DEMO_TESTNET"
	testnetValueNote = "TESTNET ONLY: this coin has no real-world value. Do not trade it or send funds."
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	peer, err := normalizePeerURL(value)
	if err != nil {
		return err
	}
	*s = append(*s, peer)
	return nil
}

type chainResponse struct {
	Blocks []Block `json:"blocks"`
}

type blocksResponse struct {
	Blocks []Block `json:"blocks"`
}

type heightResponse struct {
	Height         uint64 `json:"height"`
	Tip            string `json:"tip"`
	ChainID        string `json:"chain_id"`
	CumulativeWork string `json:"cumulative_work"`
}

type headersResponse struct {
	Headers []BlockHeader `json:"headers"`
}

type peersResponse struct {
	Peers []string `json:"peers"`
}

type statusResponse struct {
	NetworkMode    string   `json:"network_mode"`
	ValueNotice    string   `json:"value_notice"`
	Height         uint64   `json:"height"`
	Tip            string   `json:"tip"`
	ChainID        string   `json:"chain_id"`
	Difficulty     int      `json:"difficulty"`
	CumulativeWork string   `json:"cumulative_work"`
	PendingCount   int      `json:"pending_transactions"`
	Peers          []string `json:"peers"`
}

type accountResponse struct {
	Address      string `json:"address"`
	Balance      int64  `json:"balance_atomic"`
	Nonce        uint64 `json:"nonce"`
	PendingNonce uint64 `json:"pending_nonce"`
	ChainID      string `json:"chain_id"`
}

type node struct {
	mu         sync.RWMutex
	dir        string
	state      diskState
	adminToken string
	client     *http.Client
	limiter    *rateLimiter
	logger     *slog.Logger
	metrics    nodeMetrics
}

type nodeMetrics struct {
	httpRequests         atomic.Uint64
	httpErrors           atomic.Uint64
	rateLimited          atomic.Uint64
	transactionsAccepted atomic.Uint64
	transactionsRejected atomic.Uint64
	blocksMined          atomic.Uint64
	syncUpdated          atomic.Uint64
	syncErrors           atomic.Uint64
	reorgs               atomic.Uint64
}

type rateBucket struct {
	tokens float64
	last   time.Time
}

type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]rateBucket
	maxKeys int
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (l *rateLimiter) allow(key string, burst int, interval time.Duration, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]rateBucket)
	}
	bucket, exists := l.buckets[key]
	if !exists {
		if len(l.buckets) >= l.maxKeys {
			for existingKey, existing := range l.buckets {
				if now.Sub(existing.last) > 10*time.Minute {
					delete(l.buckets, existingKey)
				}
			}
			if len(l.buckets) >= l.maxKeys {
				return false
			}
		}
		bucket = rateBucket{tokens: float64(burst), last: now}
	} else {
		refillRate := float64(burst) / interval.Seconds()
		bucket.tokens += now.Sub(bucket.last).Seconds() * refillRate
		if bucket.tokens > float64(burst) {
			bucket.tokens = float64(burst)
		}
		bucket.last = now
	}
	if bucket.tokens < 1 {
		l.buckets[key] = bucket
		return false
	}
	bucket.tokens--
	l.buckets[key] = bucket
	return true
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	switch args[0] {
	case "init":
		return runInit(args[1:])
	case "node":
		return runNode(args[1:])
	case "keygen":
		return runKeygen(args[1:])
	case "wallet":
		if len(args) < 2 || args[1] != "new" {
			return errors.New("usage: chain wallet new --out PATH (or use keygen --out PATH)")
		}
		return runKeygen(args[2:])
	case "balance":
		return runBalance(args[1:])
	case "send":
		return runSend(args[1:])
	case "mine":
		return runMine(args[1:])
	case "blocks":
		return runBlocks(args[1:])
	case "status":
		return runStatus(args[1:])
	case "sync":
		return runSync(args[1:])
	case "peers":
		return runPeers(args[1:])
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		return fmt.Errorf("unknown command %q; run chain help", args[0])
	}
}

func printUsage() {
	fmt.Println(`LocalChain - a learning-only local native-coin chain

Commands:
  init     Initialize a chain (or copy a peer's chain with --peer)
  node     Run an HTTP node; repeat --peer to configure peers
  keygen   Create a wallet: keygen --out PATH
  balance  Query an account: balance --node URL --address ADDRESS
  send     Submit a signed transfer: send --node URL --wallet PATH --to ADDRESS --amount COINS
  mine     Produce a block: mine --node URL --miner ADDRESS
  peers    List/register peers: peers --node URL [--add URL]
  sync     Validate peers and sync the preferred chain: sync --node URL
  status   Show node status: status --node URL
  blocks   Print the chain: blocks --node URL

Coin values have 8 decimal places. Nodes bind to loopback by default.`)
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	dir := fs.String("datadir", defaultDataDir(), "chain data directory")
	reset := fs.Bool("reset", false, "replace this chain's state and dev wallet")
	allocationText := fs.String("alloc", "1000000", "genesis allocation in coins")
	difficulty := fs.Int("difficulty", defaultDifficulty, "PoW leading-zero hex nibbles (0-5)")
	peer := fs.String("peer", "", "copy a peer chain's current blocks instead of creating genesis")
	if err := fs.Parse(args); err != nil {
		return err
	}
	statePath := filepath.Join(*dir, "state.json")
	walletPath := filepath.Join(*dir, "dev-wallet.json")
	if *reset {
		for _, path := range []string{statePath, statePath + ".bak", walletPath} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("reset %s: %w", path, err)
			}
		}
	} else if _, err := os.Stat(statePath); err == nil {
		return fmt.Errorf("%s already exists; use --reset to replace it", statePath)
	} else if !os.IsNotExist(err) {
		return err
	}
	if *peer != "" {
		peerURL, err := normalizePeerURL(*peer)
		if err != nil {
			return err
		}
		var remote chainResponse
		if err := getJSON(peerURL+"/chain", &remote); err != nil {
			return fmt.Errorf("copy peer chain: %w", err)
		}
		if _, err := validateChain(remote.Blocks); err != nil {
			return fmt.Errorf("peer supplied an invalid chain: %w", err)
		}
		if err := saveState(*dir, diskState{Blocks: remote.Blocks, Mempool: []Transaction{}, Peers: []string{}}); err != nil {
			return err
		}
		fmt.Printf("Initialized %s from peer at height %d\n", *dir, len(remote.Blocks)-1)
		return nil
	}
	allocation, err := parseAmount(*allocationText)
	if err != nil {
		return fmt.Errorf("genesis allocation: %w", err)
	}
	wallet, err := newWallet()
	if err != nil {
		return err
	}
	genesis, err := makeGenesis(wallet.Address, allocation, *difficulty)
	if err != nil {
		return err
	}
	if err := writeWallet(walletPath, wallet); err != nil {
		return err
	}
	if err := saveState(*dir, diskState{Blocks: []Block{genesis}, Mempool: []Transaction{}, Peers: []string{}}); err != nil {
		return err
	}
	fmt.Printf("Initialized chain in %s\nChain ID: %s\nGenesis address: %s\nGenesis allocation: %s COIN\nDev wallet: %s\n",
		*dir, genesis.ChainID, wallet.Address, formatAmount(allocation), walletPath)
	return nil
}

func runKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out", "wallet.json", "wallet file path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	wallet, err := newWallet()
	if err != nil {
		return err
	}
	if err := writeWallet(*out, wallet); err != nil {
		return err
	}
	fmt.Printf("Address: %s\nWallet: %s\n", wallet.Address, *out)
	return nil
}

func runNode(args []string) error {
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	dir := fs.String("datadir", defaultDataDir(), "chain data directory")
	listenDefault, err := defaultListenAddress()
	if err != nil {
		return err
	}
	listen := fs.String("listen", listenDefault, "HTTP listen address (local loopback by default)")
	publicRPC := fs.String("public-rpc-listen", "", "optional read-only RPC address; never serves transaction/mine/sync/peer writes")
	var peers stringList
	fs.Var(&peers, "peer", "peer base URL (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := validateNodeListenAddress(*listen, os.Getenv("PORT")); err != nil {
		return err
	}
	if *publicRPC != "" {
		if _, _, err := net.SplitHostPort(*publicRPC); err != nil {
			return fmt.Errorf("invalid public RPC listen address: %w", err)
		}
		if *publicRPC == *listen {
			return errors.New("public RPC and control listeners must use different addresses")
		}
	}
	state, recovered, err := loadState(*dir)
	if err != nil {
		return fmt.Errorf("load chain state (run init first): %w", err)
	}
	if recovered {
		logger.Warn("primary state failed validation; recovered from backup", "datadir", *dir)
	}
	if len(peers) > 0 {
		state.Peers = mergePeers(state.Peers, peers)
		if err := saveState(*dir, state); err != nil {
			return fmt.Errorf("persist startup peers: %w", err)
		}
	}
	n := &node{
		dir: *dir, state: state, adminToken: os.Getenv("LOCALCHAIN_ADMIN_TOKEN"),
		client:  &http.Client{Timeout: 5 * time.Second},
		limiter: &rateLimiter{maxKeys: 4096},
		logger:  logger,
	}
	servers := []*http.Server{newHTTPServer(*listen, nodeHandler(n))}
	if *publicRPC != "" {
		servers = append(servers, newHTTPServer(*publicRPC, readOnlyNodeHandler(n)))
	}
	for _, server := range servers {
		logger.Info("HTTP listener starting", "address", server.Addr, "read_only", server.Addr == *publicRPC)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	errorsCh := make(chan error, len(servers))
	for _, server := range servers {
		go func(server *http.Server) {
			errorsCh <- server.ListenAndServe()
		}(server)
	}
	var serveErr error
	select {
	case serveErr = <-errorsCh:
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, server := range servers {
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("HTTP listener shutdown failed", "address", server.Addr, "error", err)
		}
	}
	if serveErr != nil {
		return fmt.Errorf("HTTP node stopped: %w", serveErr)
	}
	return nil
}

func defaultDataDir() string {
	if dir := strings.TrimSpace(os.Getenv("DATA_DIR")); dir != "" {
		return dir
	}
	return "data"
}

func defaultListenAddress() (string, error) {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		return "127.0.0.1:8080", nil
	}
	if !validPort(port) {
		return "", errors.New("PORT must be a number between 1 and 65535")
	}
	return net.JoinHostPort("0.0.0.0", port), nil
}

func validPort(value string) bool {
	if value == "" {
		return false
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	port, err := strconv.Atoi(value)
	return err == nil && port > 0 && port <= 65535
}

func validateNodeListenAddress(address, configuredPort string) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	if !validPort(port) {
		return errors.New("listen port must be between 1 and 65535")
	}
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		return nil
	}
	configuredPort = strings.TrimSpace(configuredPort)
	if host == "0.0.0.0" && configuredPort != "" && port == configuredPort {
		return nil
	}
	return errors.New("listener must bind to loopback, or 0.0.0.0 on the configured PORT")
}

func newHTTPServer(address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: address, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 2 * time.Minute,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 1 << 20,
	}
}

func nodeHandler(n *node) http.Handler {
	prepareNodeHTTP(n)
	mux := http.NewServeMux()
	n.registerReadEndpoints(mux)
	mux.Handle("/tx", n.limited("tx", 120, time.Minute, n.requireAdmin(n.handleTransaction)))
	mux.Handle("/mine", n.limited("mine", 30, time.Minute, n.requireAdmin(n.handleMine)))
	mux.Handle("/sync", n.limited("sync", 5, time.Minute, n.requireAdmin(n.handleSync)))
	mux.Handle("/peers", n.limited("peers-write", 30, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			n.requireAdmin(n.handlePeers)(w, r)
			return
		}
		n.handlePeers(w, r)
	}))
	mux.Handle("/", n.limited("explorer", 120, time.Minute, n.handleExplorer))
	return mux
}

func (n *node) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	if n.adminToken == "" {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		fields := strings.Fields(r.Header.Get("Authorization"))
		if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") ||
			!validBearerToken(fields[1], n.adminToken) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="localchain-admin"`)
			writeError(w, http.StatusUnauthorized, "valid bearer token required")
			return
		}
		next(w, r)
	}
}

func validBearerToken(got, expected string) bool {
	gotHash := sha256.Sum256([]byte(got))
	expectedHash := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) == 1
}

func readOnlyNodeHandler(n *node) http.Handler {
	prepareNodeHTTP(n)
	mux := http.NewServeMux()
	n.registerReadEndpoints(mux)
	reject := n.limited("public-write-blocked", 30, time.Minute, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "write/admin endpoint is unavailable on the read-only RPC listener")
	})
	mux.Handle("/tx", reject)
	mux.Handle("/mine", reject)
	mux.Handle("/sync", reject)
	mux.Handle("/peers", n.limited("public-peers", 120, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeError(w, http.StatusForbidden, "peer registration is unavailable on the read-only RPC listener")
			return
		}
		n.handlePeers(w, r)
	}))
	mux.Handle("/", n.limited("public-explorer", 120, time.Minute, n.handleExplorer))
	return mux
}

func prepareNodeHTTP(n *node) {
	if n.limiter == nil {
		n.limiter = &rateLimiter{maxKeys: 4096}
	}
	if n.logger == nil {
		n.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

func (n *node) registerReadEndpoints(mux *http.ServeMux) {
	mux.Handle("/status", n.limited("status", 300, time.Minute, n.handleStatus))
	mux.Handle("/height", n.limited("height", 300, time.Minute, n.handleHeight))
	mux.Handle("/balance", n.limited("balance", 300, time.Minute, n.handleBalance))
	mux.Handle("/chain", n.limited("chain", 20, time.Minute, n.handleChain))
	mux.Handle("/headers", n.limited("headers", 1200, time.Minute, n.handleHeaders))
	mux.Handle("/blocks", n.limited("blocks", 1200, time.Minute, n.handleBlocks))
	mux.Handle("/block", n.limited("block", 1200, time.Minute, n.handleBlock))
	mux.Handle("/healthz", n.limited("health", 300, time.Minute, n.handleHealth))
	mux.Handle("/readyz", n.limited("ready", 120, time.Minute, n.handleReady))
	mux.Handle("/metrics", n.limited("metrics", 60, time.Minute, n.handleMetrics))
}

func (n *node) limited(class string, burst int, interval time.Duration, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxHTTPBodyBytes)
		}
		key := class + "|" + remoteClientIP(r.RemoteAddr)
		if !n.limiter.allow(key, burst, interval, time.Now()) {
			n.metrics.rateLimited.Add(1)
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "request rate limit exceeded")
			n.logger.Warn("HTTP rate limit exceeded", "route", class, "remote_ip", remoteClientIP(r.RemoteAddr))
			return
		}
		if r.ContentLength > maxHTTPBodyBytes {
			n.metrics.httpRequests.Add(1)
			n.metrics.httpErrors.Add(1)
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB")
			n.logger.Warn("HTTP request body rejected", "route", class, "content_length", r.ContentLength)
			return
		}
		recorder := &statusRecorder{ResponseWriter: w}
		start := time.Now()
		next(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		n.metrics.httpRequests.Add(1)
		if status >= 400 {
			n.metrics.httpErrors.Add(1)
		}
		n.logger.Info("HTTP request",
			"method", r.Method, "route", class, "status", status,
			"duration_ms", time.Since(start).Milliseconds(),
			"remote_ip", remoteClientIP(r.RemoteAddr))
	})
}

func remoteClientIP(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return remote
	}
	return host
}

func (n *node) stateSnapshot() diskState {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return cloneState(n.state)
}

func sameTransactions(a, b []Transaction) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

func (n *node) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	state := n.stateSnapshot()
	last := state.Blocks[len(state.Blocks)-1]
	writeJSON(w, statusResponse{
		NetworkMode: demoNetworkMode, ValueNotice: testnetValueNote,
		Height: last.Index, Tip: last.Hash, ChainID: last.ChainID,
		Difficulty: last.Difficulty, CumulativeWork: chainWork(state.Blocks).Text(16),
		PendingCount: len(state.Mempool), Peers: state.Peers,
	})
}

func (n *node) handleExplorer(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'")
	if _, err := io.WriteString(w, explorerHTML); err != nil {
		n.logger.Error("write explorer response", "error", err)
	}
}

const explorerHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>LocalChain Demo Testnet Console</title>
<style>
body { max-width: 58rem; margin: 2rem auto; padding: 0 1rem; font: 16px system-ui, sans-serif; color: #172033; }
.warning { padding: 1rem; border: 2px solid #a33; background: #fff2f0; font-weight: 700; }
.grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(17rem, 1fr)); gap: 1rem; }
section { border: 1px solid #cbd2df; border-radius: .5rem; padding: 1rem; }
label { display: block; margin-top: .75rem; font-weight: 650; }
input { box-sizing: border-box; width: 100%; margin-top: .25rem; padding: .55rem; }
button { margin-top: .75rem; padding: .55rem .8rem; cursor: pointer; }
pre, code { background: #f2f4f8; padding: .5rem; overflow-wrap: anywhere; white-space: pre-wrap; }
dt { margin-top: .6rem; font-weight: 700; } dd { margin: .2rem 0 0; overflow-wrap: anywhere; }
.notice { color: #454f62; font-size: .92rem; }
</style>
</head>
<body>
<h1>LocalChain demo testnet console</h1>
<p class="warning">TESTNET ONLY — this coin has no real-world value. Do not trade it or send funds.</p>
<div class="grid">
<section>
<h2>Network status</h2>
<dl>
<dt>Network mode</dt><dd id="mode">Loading...</dd>
<dt>Height</dt><dd id="height">Loading...</dd>
<dt>Tip hash</dt><dd id="tip">Loading...</dd>
<dt>Chain ID</dt><dd id="chain-id">Loading...</dd>
<dt>Peers</dt><dd><pre id="peers">Loading...</pre></dd>
</dl>
<button id="refresh" type="button">Refresh status</button>
<p><a href="/status">Status JSON</a> · <a href="/blocks?from=0&amp;limit=16">First 16 blocks</a></p>
</section>
<section>
<h2>Check a balance</h2>
<form id="balance-form">
<label for="balance-address">Account address</label>
<input id="balance-address" required pattern="0x[0-9a-f]{40}" autocomplete="off" placeholder="0x…">
<button type="submit">Look up balance</button>
</form>
<pre id="balance-result" aria-live="polite">Enter an address to query the ledger.</pre>
</section>
<section>
<h2>Mine a demo block</h2>
<p class="notice">Mining requires the admin token when configured. Empty blocks have no reward; only included fees go to the miner.</p>
<form id="mine-form">
<label for="miner-address">Miner address</label>
<input id="miner-address" required pattern="0x[0-9a-f]{40}" autocomplete="off" placeholder="0x…">
<label for="admin-token">Admin bearer token</label>
<input id="admin-token" type="password" autocomplete="off" spellcheck="false">
<button type="submit">Mine block</button>
</form>
<pre id="mine-result" aria-live="polite">No block mined from this page yet.</pre>
</section>
<section>
<h2>Inspect a block</h2>
<form id="block-form">
<label for="block-index">Block index</label>
<input id="block-index" type="number" min="0" step="1" value="0" required>
<button type="submit">Load block</button>
</form>
<pre id="block-result" aria-live="polite">Enter a block index.</pre>
</section>
</div>
<section>
<h2>Transfers</h2>
<p>Transfers must be signed with an Ed25519 wallet. This page never asks for a private key; use the local CLI <code>send</code> command for signed demo transfers.</p>
</section>
<script>
async function requestJSON(path, options) {
  const response = await fetch(path, options || {cache: 'no-store'});
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || ('HTTP ' + response.status));
  return data;
}
async function refreshStatus() {
  try {
    const status = await requestJSON('/status');
    document.getElementById('mode').textContent = status.network_mode;
    document.getElementById('height').textContent = status.height;
    document.getElementById('tip').textContent = status.tip;
    document.getElementById('chain-id').textContent = status.chain_id;
    document.getElementById('peers').textContent =
      status.peers && status.peers.length ? status.peers.join('\n') : 'No peers configured';
  } catch (error) {
    document.getElementById('height').textContent = 'Status unavailable: ' + error.message;
  }
}
document.getElementById('refresh').addEventListener('click', refreshStatus);
document.getElementById('balance-form').addEventListener('submit', async function(event) {
  event.preventDefault();
  const address = document.getElementById('balance-address').value;
  const output = document.getElementById('balance-result');
  output.textContent = 'Loading...';
  try {
    const result = await requestJSON('/balance?address=' + encodeURIComponent(address));
    output.textContent = JSON.stringify(result, null, 2);
  } catch (error) {
    output.textContent = error.message;
  }
});
document.getElementById('block-form').addEventListener('submit', async function(event) {
  event.preventDefault();
  const index = document.getElementById('block-index').value;
  const output = document.getElementById('block-result');
  output.textContent = 'Loading...';
  try {
    const result = await requestJSON('/block?index=' + encodeURIComponent(index));
    output.textContent = JSON.stringify(result, null, 2);
  } catch (error) {
    output.textContent = error.message;
  }
});
document.getElementById('mine-form').addEventListener('submit', async function(event) {
  event.preventDefault();
  const output = document.getElementById('mine-result');
  const token = document.getElementById('admin-token').value;
  const headers = {'Content-Type': 'application/json'};
  if (token) headers.Authorization = 'Bearer ' + token;
  output.textContent = 'Mining...';
  try {
    const block = await requestJSON('/mine', {
      method: 'POST',
      headers: headers,
      body: JSON.stringify({miner: document.getElementById('miner-address').value})
    });
    output.textContent = JSON.stringify(block, null, 2);
    await refreshStatus();
  } catch (error) {
    output.textContent = error.message;
  }
});
refreshStatus();
setInterval(refreshStatus, 10000);
</script>
</body>
</html>`

func (n *node) handleHeight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	state := n.stateSnapshot()
	last := state.Blocks[len(state.Blocks)-1]
	writeJSON(w, heightResponse{
		Height: last.Index, Tip: last.Hash, ChainID: last.ChainID,
		CumulativeWork: chainWork(state.Blocks).Text(16),
	})
}

func (n *node) handleBalance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	address := r.URL.Query().Get("address")
	if !validAddress(address) {
		writeError(w, http.StatusBadRequest, "valid lowercase 20-byte address query parameter required")
		return
	}
	state := n.stateSnapshot()
	ledger, err := validateChain(state.Blocks)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pendingNonce := ledger.Nonces[address]
	for _, tx := range state.Mempool {
		if tx.From == address && tx.Nonce > pendingNonce {
			pendingNonce = tx.Nonce
		}
	}
	writeJSON(w, accountResponse{
		Address: address, Balance: ledger.Balances[address],
		Nonce: ledger.Nonces[address], PendingNonce: pendingNonce,
		ChainID: state.Blocks[0].ChainID,
	})
}

func (n *node) handleChain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	writeJSON(w, chainResponse{Blocks: n.stateSnapshot().Blocks})
}

func (n *node) handleHeaders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	from, err := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "from must be a block index")
		return
	}
	limit := uint64(128)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.ParseUint(raw, 10, 64)
		if err != nil || limit == 0 || limit > 256 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 256")
			return
		}
	}
	state := n.stateSnapshot()
	headers := make([]BlockHeader, 0, limit)
	for index := from; index < uint64(len(state.Blocks)) && uint64(len(headers)) < limit; index++ {
		headers = append(headers, headerOf(state.Blocks[index]))
	}
	writeJSON(w, headersResponse{Headers: headers})
}

func (n *node) handleBlock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	index, err := strconv.ParseUint(r.URL.Query().Get("index"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "index must be a block index")
		return
	}
	state := n.stateSnapshot()
	if index >= uint64(len(state.Blocks)) {
		writeError(w, http.StatusNotFound, "block not found")
		return
	}
	writeJSON(w, state.Blocks[index])
}

func (n *node) handleBlocks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	from, err := strconv.ParseUint(r.URL.Query().Get("from"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "from must be a block index")
		return
	}
	limit := uint64(16)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.ParseUint(raw, 10, 64)
		if err != nil || limit == 0 || limit > 16 {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 16")
			return
		}
	}
	state := n.stateSnapshot()
	blocks := make([]Block, 0, limit)
	for index := from; index < uint64(len(state.Blocks)) && uint64(len(blocks)) < limit; index++ {
		blocks = append(blocks, state.Blocks[index])
	}
	writeJSON(w, blocksResponse{Blocks: blocks})
}

func (n *node) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

func (n *node) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	state := n.stateSnapshot()
	if _, err := validateChain(state.Blocks); err != nil {
		writeError(w, http.StatusServiceUnavailable, "chain state failed validation")
		return
	}
	writeJSON(w, map[string]any{
		"status": "ready", "height": len(state.Blocks) - 1,
		"chain_id": state.Blocks[0].ChainID,
	})
}

func (n *node) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	state := n.stateSnapshot()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	values := []struct {
		name  string
		help  string
		value uint64
	}{
		{"localchain_http_requests_total", "HTTP requests served.", n.metrics.httpRequests.Load()},
		{"localchain_http_errors_total", "HTTP error responses.", n.metrics.httpErrors.Load()},
		{"localchain_http_rate_limited_total", "HTTP requests rejected by rate limiting.", n.metrics.rateLimited.Load()},
		{"localchain_transactions_accepted_total", "New transactions accepted into the mempool.", n.metrics.transactionsAccepted.Load()},
		{"localchain_transactions_rejected_total", "Transactions rejected on submit or reorg replay.", n.metrics.transactionsRejected.Load()},
		{"localchain_blocks_mined_total", "Blocks mined by this node.", n.metrics.blocksMined.Load()},
		{"localchain_sync_updated_total", "Peer sync operations which changed the chain.", n.metrics.syncUpdated.Load()},
		{"localchain_sync_errors_total", "Peer sync operations which failed.", n.metrics.syncErrors.Load()},
		{"localchain_reorgs_total", "Accepted syncs which replaced the local tip.", n.metrics.reorgs.Load()},
	}
	for _, metric := range values {
		if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n",
			metric.name, metric.help, metric.name, metric.name, metric.value); err != nil {
			n.logger.Error("write metrics response", "error", err)
			return
		}
	}
	if _, err := fmt.Fprintf(w, "# TYPE localchain_chain_height gauge\nlocalchain_chain_height %d\n# TYPE localchain_mempool_transactions gauge\nlocalchain_mempool_transactions %d\n",
		len(state.Blocks)-1, len(state.Mempool)); err != nil {
		n.logger.Error("write metrics response", "error", err)
	}
}

func (n *node) handleTransaction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var tx Transaction
	if err := decodeBody(w, r, &tx); err != nil {
		n.metrics.transactionsRejected.Add(1)
		writeDecodeError(w, err)
		return
	}
	id, err := transactionID(tx)
	if err != nil {
		n.metrics.transactionsRejected.Add(1)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snapshot := n.stateSnapshot()
	next, duplicate, err := addMempoolTransaction(snapshot, tx)
	if err != nil {
		n.metrics.transactionsRejected.Add(1)
		n.logger.Warn("transaction rejected", "error", err)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !duplicate {
		n.mu.Lock()
		if n.state.Blocks[len(n.state.Blocks)-1].Hash != snapshot.Blocks[len(snapshot.Blocks)-1].Hash ||
			!sameTransactions(n.state.Mempool, snapshot.Mempool) {
			n.mu.Unlock()
			writeError(w, http.StatusConflict, "node state changed; retry transaction submission")
			return
		}
		next.Peers = append([]string{}, n.state.Peers...)
		if err := saveState(n.dir, next); err != nil {
			n.mu.Unlock()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		n.state = next
		n.mu.Unlock()
		n.metrics.transactionsAccepted.Add(1)
		n.logger.Info("transaction accepted", "transaction_id", hexString(id[:]), "from", tx.From, "nonce", tx.Nonce)
	}
	status := "pending"
	if duplicate {
		status = "duplicate"
	}
	writeJSON(w, map[string]string{"transaction_id": hexString(id[:]), "status": status})
}

func hexString(raw []byte) string { return fmt.Sprintf("%x", raw) }

func (n *node) handleMine(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var request struct {
		Miner string `json:"miner"`
	}
	if err := decodeBody(w, r, &request); err != nil {
		writeDecodeError(w, err)
		return
	}
	if !validAddress(request.Miner) {
		writeError(w, http.StatusBadRequest, "valid lowercase miner address required")
		return
	}
	snapshot := n.stateSnapshot()
	previous := snapshot.Blocks[len(snapshot.Blocks)-1]
	txs := append([]Transaction{}, snapshot.Mempool...)
	root, err := transactionRoot(txs, previous.ChainID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var fees int64
	for _, tx := range txs {
		if fees > int64(^uint64(0)>>1)-tx.Fee {
			writeError(w, http.StatusBadRequest, "aggregate fee overflow")
			return
		}
		fees += tx.Fee
	}
	timestamp := nowTimestamp()
	if timestamp < previous.Timestamp {
		timestamp = previous.Timestamp
	}
	block := Block{
		ChainID: previous.ChainID, Index: previous.Index + 1,
		Timestamp: timestamp, PreviousHash: previous.Hash,
		TransactionRoot: root, Difficulty: previous.Difficulty, Miner: request.Miner,
		FeeReward: fees, Transactions: txs,
	}
	block, err = mineBlockContext(r.Context(), block)
	if err != nil {
		writeError(w, http.StatusRequestTimeout, err.Error())
		return
	}
	blocks := append(append([]Block{}, snapshot.Blocks...), block)
	if _, err := validateChain(blocks); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	next := diskState{Blocks: blocks, Mempool: []Transaction{}, Peers: append([]string{}, snapshot.Peers...)}
	n.mu.Lock()
	if n.state.Blocks[len(n.state.Blocks)-1].Hash != previous.Hash ||
		!sameTransactions(n.state.Mempool, snapshot.Mempool) {
		n.mu.Unlock()
		writeError(w, http.StatusConflict, "node state changed while mining; discard stale block and retry")
		return
	}
	next.Peers = append([]string{}, n.state.Peers...)
	if err := saveState(n.dir, next); err != nil {
		n.mu.Unlock()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	n.state = next
	n.mu.Unlock()
	n.metrics.blocksMined.Add(1)
	n.logger.Info("block mined", "height", block.Index, "hash", block.Hash, "fee_reward", block.FeeReward)
	writeJSON(w, block)
}

func (n *node) handlePeers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		state := n.stateSnapshot()
		writeJSON(w, peersResponse{Peers: state.Peers})
	case http.MethodPost:
		var request struct {
			URL string `json:"url"`
		}
		if err := decodeBody(w, r, &request); err != nil {
			writeDecodeError(w, err)
			return
		}
		peer, err := normalizePeerURL(request.URL)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		n.mu.Lock()
		for _, existing := range n.state.Peers {
			if existing == peer {
				current := append([]string{}, n.state.Peers...)
				n.mu.Unlock()
				writeJSON(w, map[string]any{"added": false, "peers": current})
				return
			}
		}
		if len(n.state.Peers) >= 32 {
			n.mu.Unlock()
			writeError(w, http.StatusBadRequest, "peer limit reached")
			return
		}
		next := cloneState(n.state)
		next.Peers = append(next.Peers, peer)
		sort.Strings(next.Peers)
		if err := saveState(n.dir, next); err != nil {
			n.mu.Unlock()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		n.state = next
		n.mu.Unlock()
		n.logger.Info("peer registered", "peer", peer)
		writeJSON(w, map[string]any{"added": true, "peers": next.Peers})
	default:
		writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
	}
}

func (n *node) handleSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var request struct{}
	if err := decodeBody(w, r, &request); err != nil {
		writeDecodeError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	snapshot := n.stateSnapshot()
	best := append([]Block{}, snapshot.Blocks...)
	bestPeer := ""
	for _, peer := range snapshot.Peers {
		headers, err := n.fetchPeerHeaders(ctx, peer, snapshot.Blocks[0].ChainID)
		if err != nil {
			n.syncFailure(w, http.StatusBadGateway, fmt.Sprintf("peer %s header fetch: %v", peer, err))
			return
		}
		if len(headers) == 0 || headers[0].ChainID != snapshot.Blocks[0].ChainID ||
			headers[0].Hash != snapshot.Blocks[0].Hash {
			n.syncFailure(w, http.StatusBadGateway, fmt.Sprintf("peer %s belongs to a different genesis", peer))
			return
		}
		if betterHeaderChain(headers, best) {
			blocks, err := n.fetchPeerBlocks(ctx, peer, headers)
			if err != nil {
				n.syncFailure(w, http.StatusBadGateway, fmt.Sprintf("peer %s block fetch: %v", peer, err))
				return
			}
			if _, err := validateChain(blocks); err != nil {
				n.syncFailure(w, http.StatusBadGateway, fmt.Sprintf("peer %s chain invalid: %v", peer, err))
				return
			}
			best, bestPeer = blocks, peer
		}
	}
	n.mu.Lock()
	if !betterChain(best, n.state.Blocks) {
		height := len(n.state.Blocks) - 1
		n.mu.Unlock()
		writeJSON(w, map[string]any{"updated": false, "height": height})
		return
	}
	localBlocks := n.state.Blocks
	localTip := localBlocks[len(localBlocks)-1].Hash
	extendsLocal := len(best) > len(localBlocks) && best[len(localBlocks)-1].Hash == localTip
	pending, rejected := revalidateMempool(best, n.state.Mempool)
	next := diskState{
		Blocks: best, Peers: append([]string{}, n.state.Peers...),
		Mempool: pending,
	}
	if err := saveState(n.dir, next); err != nil {
		n.metrics.syncErrors.Add(1)
		n.mu.Unlock()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	n.state = next
	n.mu.Unlock()
	n.metrics.syncUpdated.Add(1)
	if !extendsLocal {
		n.metrics.reorgs.Add(1)
	}
	for _, invalid := range rejected {
		n.metrics.transactionsRejected.Add(1)
		n.logger.Warn("pending transaction dropped after reorg",
			"transaction_id", invalid.ID, "reason", invalid.Reason)
	}
	n.logger.Info("peer chain accepted", "source", bestPeer, "height", len(best)-1,
		"cumulative_work", chainWork(best).Text(16), "mempool_dropped", len(rejected), "reorg", !extendsLocal)
	writeJSON(w, map[string]any{
		"updated": true, "height": len(best) - 1, "tip": best[len(best)-1].Hash,
		"source": bestPeer, "cumulative_work": chainWork(best).Text(16),
		"mempool_rejected": rejected,
	})
}

func (n *node) syncFailure(w http.ResponseWriter, status int, message string) {
	n.metrics.syncErrors.Add(1)
	n.logger.Warn("peer sync failed", "error", message)
	writeError(w, status, message)
}

func betterHeaderChain(candidate []BlockHeader, current []Block) bool {
	if len(candidate) == 0 {
		return false
	}
	candidateBlocks := make([]Block, len(candidate))
	for index, header := range candidate {
		candidateBlocks[index] = blockFromHeader(header)
	}
	return betterChain(candidateBlocks, current)
}

func (n *node) fetchPeerHeaders(ctx context.Context, peer, expectedChainID string) ([]BlockHeader, error) {
	var height heightResponse
	if err := getJSONContext(ctx, n.client, peer+"/height", &height); err != nil {
		return nil, err
	}
	if !validChainID(height.ChainID) || height.Height >= maxChainBlocks {
		return nil, errors.New("peer advertised invalid chain ID or excessive height")
	}
	if height.ChainID != expectedChainID {
		return nil, errors.New("peer chain ID does not match local chain")
	}
	headers := make([]BlockHeader, 0, height.Height+1)
	for from := uint64(0); from <= height.Height; {
		requestURL := fmt.Sprintf("%s/headers?from=%d&limit=256", peer, from)
		var response headersResponse
		if err := getJSONContext(ctx, n.client, requestURL, &response); err != nil {
			return nil, err
		}
		if len(response.Headers) == 0 {
			return nil, errors.New("peer returned an empty header batch")
		}
		for _, header := range response.Headers {
			if header.Index != from || header.ChainID != height.ChainID {
				return nil, errors.New("peer header index or chain ID mismatch")
			}
			headers = append(headers, header)
			from++
		}
	}
	if uint64(len(headers)) != height.Height+1 {
		return nil, errors.New("peer returned a header count inconsistent with its height")
	}
	if headers[len(headers)-1].Hash != height.Tip {
		return nil, errors.New("peer tip does not match advertised height")
	}
	if err := validateHeaderChain(headers); err != nil {
		return nil, err
	}
	if chainWork(headersToBlocks(headers)).Text(16) != height.CumulativeWork {
		return nil, errors.New("peer cumulative-work claim is invalid")
	}
	return headers, nil
}

func headersToBlocks(headers []BlockHeader) []Block {
	blocks := make([]Block, len(headers))
	for index, header := range headers {
		blocks[index] = blockFromHeader(header)
	}
	return blocks
}

func validateHeaderChain(headers []BlockHeader) error {
	if len(headers) == 0 || len(headers) > maxChainBlocks {
		return errors.New("header chain is empty or too long")
	}
	genesis := blockFromHeader(headers[0])
	if _, err := validateGenesis(genesis); err != nil {
		return err
	}
	for index := 1; index < len(headers); index++ {
		block := blockFromHeader(headers[index])
		previous := blockFromHeader(headers[index-1])
		if err := validateBlockHeader(block, previous, uint64(index), genesis.ChainID); err != nil {
			return fmt.Errorf("invalid header %d: %w", index, err)
		}
	}
	return nil
}

func (n *node) fetchPeerBlocks(ctx context.Context, peer string, headers []BlockHeader) ([]Block, error) {
	blocks := make([]Block, len(headers))
	for from := 0; from < len(headers); {
		limit := 16
		if remaining := len(headers) - from; remaining < limit {
			limit = remaining
		}
		var response blocksResponse
		requestURL := fmt.Sprintf("%s/blocks?from=%d&limit=%d", peer, from, limit)
		if err := getJSONContext(ctx, n.client, requestURL, &response); err != nil {
			return nil, err
		}
		if len(response.Blocks) != limit {
			return nil, fmt.Errorf("peer returned %d blocks for requested range of %d", len(response.Blocks), limit)
		}
		for offset, block := range response.Blocks {
			index := from + offset
			if headerOf(block).Hash != headers[index].Hash {
				return nil, fmt.Errorf("block %d did not match fetched header", index)
			}
			blocks[index] = block
		}
		from += limit
	}
	return blocks, nil
}

func normalizePeerURL(value string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", errors.New("peer must be an http://host[:port] URL without credentials or path")
	}
	host := parsed.Hostname()
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return "", errors.New("peer host must be localhost or a loopback IP")
		}
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return "", errors.New("peer port must be numeric")
	}
	if portText := parsed.Port(); portText != "" {
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return "", errors.New("peer port must be between 1 and 65535")
		}
	}
	return "http://" + parsed.Host, nil
}

func validatePeerURL(value string) error {
	normalized, err := normalizePeerURL(value)
	if err != nil {
		return err
	}
	if normalized != value {
		return errors.New("peer URL is not normalized")
	}
	return nil
}

func mergePeers(existing, added []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(added))
	result := make([]string, 0, len(existing)+len(added))
	for _, peer := range append(append([]string{}, existing...), added...) {
		if _, ok := seen[peer]; !ok {
			seen[peer] = struct{}{}
			result = append(result, peer)
		}
	}
	sort.Strings(result)
	return result
}

func runBalance(args []string) error {
	fs := flag.NewFlagSet("balance", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	address := fs.String("address", "", "account address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var account accountResponse
	if err := getJSON(*base+"/balance?address="+url.QueryEscape(*address), &account); err != nil {
		return err
	}
	fmt.Printf("%s balance: %s COIN (nonce %d, pending nonce %d)\n",
		account.Address, formatAmount(account.Balance), account.Nonce, account.PendingNonce)
	return nil
}

func runSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	walletPath := fs.String("wallet", "", "sender wallet file")
	to := fs.String("to", "", "recipient address")
	amountText := fs.String("amount", "", "amount in coins")
	feeText := fs.String("fee", "0.01", "fee in coins")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *walletPath == "" {
		return errors.New("--wallet is required")
	}
	wallet, err := readWallet(*walletPath)
	if err != nil {
		return err
	}
	amount, err := parseAmount(*amountText)
	if err != nil {
		return err
	}
	fee, err := parseAmount(*feeText)
	if err != nil {
		return fmt.Errorf("fee: %w", err)
	}
	var account accountResponse
	if err := getJSON(*base+"/balance?address="+url.QueryEscape(wallet.Address), &account); err != nil {
		return err
	}
	tx, err := wallet.sign(account.ChainID, *to, amount, fee, account.PendingNonce+1)
	if err != nil {
		return err
	}
	var result map[string]string
	if err := postJSON(*base+"/tx", tx, &result); err != nil {
		return err
	}
	fmt.Printf("Submitted %s COIN to %s\nTransaction: %s (%s)\n",
		formatAmount(amount), *to, result["transaction_id"], result["status"])
	return nil
}

func runMine(args []string) error {
	fs := flag.NewFlagSet("mine", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	miner := fs.String("miner", "", "miner address (receives included transaction fees)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var block Block
	if err := postJSON(*base+"/mine", map[string]string{"miner": *miner}, &block); err != nil {
		return err
	}
	fmt.Printf("Mined block %d\nHash: %s\nTransactions: %d\nFee payout: %s COIN\n",
		block.Index, block.Hash, len(block.Transactions), formatAmount(block.FeeReward))
	return nil
}

func runBlocks(args []string) error {
	fs := flag.NewFlagSet("blocks", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var chain chainResponse
	if err := getJSON(*base+"/chain", &chain); err != nil {
		return err
	}
	return printJSON(chain.Blocks)
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var status statusResponse
	if err := getJSON(*base+"/status", &status); err != nil {
		return err
	}
	return printJSON(status)
}

func runSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var result map[string]any
	if err := postJSON(*base+"/sync", map[string]string{}, &result); err != nil {
		return err
	}
	return printJSON(result)
}

func runPeers(args []string) error {
	fs := flag.NewFlagSet("peers", flag.ContinueOnError)
	base := fs.String("node", "http://127.0.0.1:8080", "node URL")
	add := fs.String("add", "", "register peer URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *add != "" {
		peer, err := normalizePeerURL(*add)
		if err != nil {
			return err
		}
		var result map[string]any
		if err := postJSON(*base+"/peers", map[string]string{"url": peer}, &result); err != nil {
			return err
		}
		return printJSON(result)
	}
	var peers peersResponse
	if err := getJSON(*base+"/peers", &peers); err != nil {
		return err
	}
	return printJSON(peers)
}

func getJSON(rawURL string, target any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return getJSONContext(ctx, &http.Client{Timeout: 10 * time.Second}, rawURL, target)
}

func getJSONContext(ctx context.Context, client *http.Client, rawURL string, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("HTTP %s: %s", response.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(target)
}

func postJSON(rawURL string, body, target any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if token := os.Getenv("LOCALCHAIN_ADMIN_TOKEN"); token != "" {
		if !bearerTransportIsSafe(rawURL) {
			return errors.New("refusing to send bearer token over plain HTTP to a non-loopback host")
		}
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := (&http.Client{Timeout: 2 * time.Minute}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("HTTP %s: %s", response.Status, strings.TrimSpace(string(result)))
	}
	return json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(target)
}

func bearerTransportIsSafe(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	if parsed.Scheme != "http" {
		return false
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func decodeBody(w http.ResponseWriter, r *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxHTTPBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("request must contain one JSON value")
		}
		return err
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxBytesError *http.MaxBytesError
	if errors.As(err, &maxBytesError) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB")
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		http.Error(w, "encode response: "+err.Error(), http.StatusInternalServerError)
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": message}); err != nil {
		fmt.Fprintln(os.Stderr, "encode HTTP error response:", err)
	}
}

func printJSON(value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(encoded))
	return nil
}
