package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testWalletAndGenesis(t *testing.T, allocation int64) (Wallet, Block) {
	t.Helper()
	wallet, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := makeGenesis(wallet.Address, allocation, 0)
	if err != nil {
		t.Fatal(err)
	}
	return wallet, genesis
}

func makeTestBlock(t *testing.T, previous Block, miner string, txs []Transaction) Block {
	t.Helper()
	root, err := transactionRoot(txs, previous.ChainID)
	if err != nil {
		t.Fatal(err)
	}
	var fees int64
	for _, tx := range txs {
		fees += tx.Fee
	}
	block, err := mineBlock(Block{
		ChainID: previous.ChainID, Index: previous.Index + 1,
		Timestamp: previous.Timestamp + 1, PreviousHash: previous.Hash,
		TransactionRoot: root, Difficulty: previous.Difficulty, Miner: miner,
		FeeReward: fees, Transactions: txs,
	})
	if err != nil {
		t.Fatal(err)
	}
	return block
}

func TestCanonicalSigningDomainAndTransactionValidation(t *testing.T) {
	sender, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	recipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := validateChain([]Block{genesis})
	if err != nil {
		t.Fatal(err)
	}
	base, err := sender.sign(genesis.ChainID, recipient.Address, 10, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	signingBytes1, err := transactionSigningBytes(base)
	if err != nil {
		t.Fatal(err)
	}
	signingBytes2, err := transactionSigningBytes(base)
	if err != nil {
		t.Fatal(err)
	}
	if string(signingBytes1) != string(signingBytes2) {
		t.Fatal("transaction signing encoding is not deterministic")
	}

	tests := []struct {
		name   string
		change func(*Transaction, *Ledger)
	}{
		{name: "bad signature", change: func(tx *Transaction, _ *Ledger) {
			raw, _ := hex.DecodeString(tx.Signature)
			raw[0] ^= 0xff
			tx.Signature = hex.EncodeToString(raw)
		}},
		{name: "wrong chain domain", change: func(tx *Transaction, _ *Ledger) {
			tx.ChainID = strings.Repeat("0", 64)
		}},
		{name: "nonce replay", change: func(_ *Transaction, state *Ledger) {
			state.Nonces[sender.Address] = 1
		}},
		{name: "nonce gap", change: func(tx *Transaction, _ *Ledger) {
			tx.Nonce = 2
		}},
		{name: "insufficient fee balance", change: func(tx *Transaction, _ *Ledger) {
			tx.Amount = ledger.Balances[sender.Address]
			tx.Signature = ""
			signed, signErr := sender.sign(genesis.ChainID, recipient.Address, tx.Amount, tx.Fee, 1)
			if signErr != nil {
				t.Fatal(signErr)
			}
			*tx = signed
		}},
		{name: "fee below floor", change: func(tx *Transaction, _ *Ledger) {
			signed, signErr := sender.sign(genesis.ChainID, recipient.Address, 10, 0, 1)
			if signErr != nil {
				t.Fatal(signErr)
			}
			*tx = signed
		}},
		{name: "short public key", change: func(tx *Transaction, _ *Ledger) {
			tx.PublicKey = "01"
		}},
		{name: "uppercase address", change: func(tx *Transaction, _ *Ledger) {
			tx.To = strings.ToUpper(tx.To)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tx := base
			state := cloneLedger(ledger)
			test.change(&tx, &state)
			if err := verifyTransaction(tx, genesis.ChainID, state); err == nil {
				t.Fatal("invalid transaction was accepted")
			}
		})
	}
}

func TestAtomicBlockApplicationAndFeePayout(t *testing.T) {
	sender, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	recipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := validateChain([]Block{genesis})
	if err != nil {
		t.Fatal(err)
	}
	tx1, err := sender.sign(genesis.ChainID, recipient.Address, 100, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	tx2, err := sender.sign(genesis.ChainID, recipient.Address, 100, 3, 2)
	if err != nil {
		t.Fatal(err)
	}
	bad := tx2
	raw, _ := hex.DecodeString(bad.Signature)
	raw[0] ^= 1
	bad.Signature = hex.EncodeToString(raw)
	invalidBlock := makeTestBlock(t, genesis, recipient.Address, []Transaction{tx1, bad})
	original := cloneLedger(ledger)
	if err := applyBlock(&ledger, genesis, invalidBlock, 1); err == nil {
		t.Fatal("block with an invalid second transaction was accepted")
	}
	if ledger.Balances[sender.Address] != original.Balances[sender.Address] ||
		ledger.Balances[recipient.Address] != original.Balances[recipient.Address] ||
		ledger.Nonces[sender.Address] != original.Nonces[sender.Address] {
		t.Fatal("failed block application partially changed ledger state")
	}

	validBlock := makeTestBlock(t, genesis, recipient.Address, []Transaction{tx1})
	ledger, err = validateChain([]Block{genesis, validBlock})
	if err != nil {
		t.Fatal(err)
	}
	if ledger.Balances[sender.Address] != original.Balances[sender.Address]-102 ||
		ledger.Balances[recipient.Address] != 102 ||
		ledger.Nonces[sender.Address] != 1 {
		t.Fatalf("unexpected post-block ledger: %+v", ledger)
	}
}

func TestMerkleAndFeeRewardTamperingRejected(t *testing.T) {
	sender, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	recipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := sender.sign(genesis.ChainID, recipient.Address, 100, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	block := makeTestBlock(t, genesis, recipient.Address, []Transaction{tx})
	ledger, _ := validateChain([]Block{genesis})

	t.Run("Merkle root", func(t *testing.T) {
		tampered := block
		tampered.TransactionRoot = strings.Repeat("0", 64)
		tampered, err = mineBlock(tampered)
		if err != nil {
			t.Fatal(err)
		}
		state := cloneLedger(ledger)
		if err := applyBlock(&state, genesis, tampered, 1); err == nil {
			t.Fatal("tampered Merkle root was accepted")
		}
	})
	t.Run("fee reward", func(t *testing.T) {
		tampered := block
		tampered.FeeReward++
		tampered, err = mineBlock(tampered)
		if err != nil {
			t.Fatal(err)
		}
		state := cloneLedger(ledger)
		if err := applyBlock(&state, genesis, tampered, 1); err == nil {
			t.Fatal("incorrect fee payout was accepted")
		}
	})
}

func TestMempoolDeduplicatesAndEnforcesNonceOrder(t *testing.T) {
	sender, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	recipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	state := diskState{Blocks: []Block{genesis}, Mempool: []Transaction{}, Peers: []string{}}
	tx1, _ := sender.sign(genesis.ChainID, recipient.Address, 10, 1, 1)
	next, duplicate, err := addMempoolTransaction(state, tx1)
	if err != nil || duplicate {
		t.Fatalf("first transaction add failed: duplicate=%v err=%v", duplicate, err)
	}
	next, duplicate, err = addMempoolTransaction(next, tx1)
	if err != nil || !duplicate || len(next.Mempool) != 1 {
		t.Fatalf("duplicate was not idempotent: duplicate=%v err=%v", duplicate, err)
	}
	tx3, _ := sender.sign(genesis.ChainID, recipient.Address, 10, 1, 3)
	if _, _, err := addMempoolTransaction(next, tx3); err == nil {
		t.Fatal("nonce gap was accepted into the mempool")
	}
	tx2, _ := sender.sign(genesis.ChainID, recipient.Address, 10, 1, 2)
	next, _, err = addMempoolTransaction(next, tx2)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Mempool) != 2 || next.Mempool[0].Nonce != 1 || next.Mempool[1].Nonce != 2 {
		t.Fatalf("pending sender order is wrong: %+v", next.Mempool)
	}
}

func TestReorgDropsAndReportsPendingTransactionWhoseNonceWasConsumed(t *testing.T) {
	sender, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	pendingRecipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	chainRecipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	oldPending, err := sender.sign(genesis.ChainID, pendingRecipient.Address, 50, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	winningTx, err := sender.sign(genesis.ChainID, chainRecipient.Address, 70, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	winner := []Block{genesis, makeTestBlock(t, genesis, sender.Address, []Transaction{winningTx})}
	pending, rejected := revalidateMempool(winner, []Transaction{oldPending})
	if len(pending) != 0 || len(rejected) != 1 {
		t.Fatalf("reorg replay left pending=%d rejected=%d; want 0 and 1", len(pending), len(rejected))
	}
	if rejected[0].ID == "" || !strings.Contains(rejected[0].Reason, "nonce") {
		t.Fatalf("rejection lacks transaction identity/reason: %+v", rejected[0])
	}
}

func TestMempoolFeeFloorEvictionPolicy(t *testing.T) {
	pool := make([]Transaction, maxMempoolTx)
	for index := range pool {
		pool[index] = Transaction{From: fmtAddress(index + 1), Nonce: 1, Fee: int64(index + 1)}
	}
	incoming := Transaction{From: fmtAddress(maxMempoolTx + 1), Nonce: 1, Fee: 1}
	if _, err := evictLowestForIncoming(pool, incoming); err == nil {
		t.Fatal("low-fee transaction should not evict a higher-fee transaction")
	}
	incoming.Fee = int64(maxMempoolTx + 1)
	evicted, err := evictLowestForIncoming(pool, incoming)
	if err != nil {
		t.Fatal(err)
	}
	if len(evicted) != maxMempoolTx-1 {
		t.Fatalf("expected one eviction, got %d entries", len(evicted))
	}
}

func fmtAddress(value int) string {
	return "0x" + strings.Repeat("0", 40-len(strings.ToLower(strconvHex(value)))) + strings.ToLower(strconvHex(value))
}

func strconvHex(value int) string {
	return fmt.Sprintf("%x", value)
}

func TestCrashRecoveryUsesIntegrityCheckedBackup(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	dir := t.TempDir()
	state := diskState{Blocks: []Block{genesis}, Mempool: []Transaction{}, Peers: []string{}}
	if err := saveState(dir, state); err != nil {
		t.Fatal(err)
	}
	recipient, err := newWallet()
	if err != nil {
		t.Fatal(err)
	}
	nextBlock := makeTestBlock(t, genesis, recipient.Address, nil)
	if err := saveState(dir, diskState{
		Blocks: []Block{genesis, nextBlock}, Mempool: []Transaction{}, Peers: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{partial"), 0600); err != nil {
		t.Fatal(err)
	}
	recovered, usedBackup, err := loadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !usedBackup || len(recovered.Blocks) != 1 || recovered.Blocks[0].Hash != genesis.Hash {
		t.Fatalf("did not recover validated prior state: recovered=%v blocks=%d", usedBackup, len(recovered.Blocks))
	}
}

func TestForkSyncReorgConvergesAndReplaysLedger(t *testing.T) {
	sender, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	recipients := make([]Wallet, 2)
	for index := range recipients {
		wallet, err := newWallet()
		if err != nil {
			t.Fatal(err)
		}
		recipients[index] = wallet
	}
	txA, err := sender.sign(genesis.ChainID, recipients[0].Address, 11, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	txB, err := sender.sign(genesis.ChainID, recipients[1].Address, 23, 3, 1)
	if err != nil {
		t.Fatal(err)
	}
	chainA := []Block{genesis, makeTestBlock(t, genesis, sender.Address, []Transaction{txA})}
	chainB := []Block{genesis, makeTestBlock(t, genesis, sender.Address, []Transaction{txB})}
	if chainA[1].Hash == chainB[1].Hash {
		t.Fatal("test branches unexpectedly have the same tip")
	}
	n1 := &node{
		dir: t.TempDir(), state: diskState{Blocks: chainA, Mempool: []Transaction{}, Peers: []string{}},
		client: &http.Client{Timeout: time.Second * 2},
	}
	n2 := &node{
		dir: t.TempDir(), state: diskState{Blocks: chainB, Mempool: []Transaction{}, Peers: []string{}},
		client: &http.Client{Timeout: time.Second * 2},
	}
	s1 := httptest.NewServer(nodeHandler(n1))
	defer s1.Close()
	s2 := httptest.NewServer(nodeHandler(n2))
	defer s2.Close()
	n1.state.Peers = []string{s2.URL}
	n2.state.Peers = []string{s1.URL}

	for _, endpoint := range []string{s1.URL, s2.URL} {
		var result map[string]any
		if err := postJSON(endpoint+"/sync", map[string]string{}, &result); err != nil {
			t.Fatal(err)
		}
	}
	state1, state2 := n1.stateSnapshot(), n2.stateSnapshot()
	if state1.Blocks[len(state1.Blocks)-1].Hash != state2.Blocks[len(state2.Blocks)-1].Hash {
		t.Fatal("nodes did not converge on one deterministic tip")
	}
	ledger1, err := validateChain(state1.Blocks)
	if err != nil {
		t.Fatal(err)
	}
	ledger2, err := validateChain(state2.Blocks)
	if err != nil {
		t.Fatal(err)
	}
	winner := 0
	if betterChain(chainB, chainA) {
		winner = 1
	}
	for index := range recipients {
		want := int64(0)
		if index == winner {
			if index == 0 {
				want = 11
			} else {
				want = 23
			}
		}
		if ledger1.Balances[recipients[index].Address] != want ||
			ledger2.Balances[recipients[index].Address] != want {
			t.Fatalf("reorg ledger mismatch for recipient %d: node1=%d node2=%d want=%d",
				index, ledger1.Balances[recipients[index].Address], ledger2.Balances[recipients[index].Address], want)
		}
	}
}

func TestMiningHonorsCancelledContext(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := mineBlockContext(ctx, Block{
		ChainID: genesis.ChainID, Index: 1, Timestamp: 1, PreviousHash: genesis.Hash,
		TransactionRoot: genesis.TransactionRoot, Difficulty: 0, Miner: genesis.Allocations[0].Address,
		Transactions: []Transaction{},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
}

func TestPeerHeaderAndBlockEndpoints(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	n := &node{dir: t.TempDir(), state: diskState{
		Blocks: []Block{genesis}, Mempool: []Transaction{}, Peers: []string{},
	}}
	server := httptest.NewServer(nodeHandler(n))
	defer server.Close()
	var headers headersResponse
	if err := getJSON(server.URL+"/headers?from=0&limit=1", &headers); err != nil {
		t.Fatal(err)
	}

	if len(headers.Headers) != 1 || headers.Headers[0].Hash != genesis.Hash {
		t.Fatal("header endpoint returned unexpected data")
	}
	var got Block
	if err := getJSON(server.URL+"/block?index=0", &got); err != nil {
		t.Fatal(err)
	}
	if got.Hash != genesis.Hash {
		t.Fatal("block endpoint returned unexpected block")
	}
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(map[string]any{"unexpected": true}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/tx", &body)
	response := httptest.NewRecorder()
	n.handleTransaction(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("strict request decoding returned %d, want 400", response.Code)
	}
}

func TestNodeEnvironmentDefaults(t *testing.T) {
	t.Setenv("DATA_DIR", "")
	t.Setenv("PORT", "")
	if got := defaultDataDir(); got != "data" {
		t.Fatalf("defaultDataDir()=%q, want data", got)
	}
	if got, err := defaultListenAddress(); err != nil || got != "127.0.0.1:8080" {
		t.Fatalf("defaultListenAddress()=(%q, %v), want loopback:8080", got, err)
	}

	t.Setenv("DATA_DIR", "/var/data")
	t.Setenv("PORT", "18080")
	if got := defaultDataDir(); got != "/var/data" {
		t.Fatalf("DATA_DIR override=%q, want /var/data", got)
	}
	if got, err := defaultListenAddress(); err != nil || got != "0.0.0.0:18080" {
		t.Fatalf("PORT override=(%q, %v), want 0.0.0.0:18080", got, err)
	}
	t.Setenv("PORT", "bad")
	if _, err := defaultListenAddress(); err == nil {
		t.Fatal("invalid PORT was accepted")
	}

	listenTests := []struct {
		address string
		port    string
		valid   bool
	}{
		{address: "127.0.0.1:8080", valid: true},
		{address: "0.0.0.0:18080", port: "18080", valid: true},
		{address: "0.0.0.0:18080", valid: false},
		{address: "0.0.0.0:18080", port: "18081", valid: false},
		{address: "127.0.0.1:bad", valid: false},
	}
	for _, test := range listenTests {
		err := validateNodeListenAddress(test.address, test.port)
		if (err == nil) != test.valid {
			t.Errorf("validateNodeListenAddress(%q, %q) error=%v, valid=%v",
				test.address, test.port, err, test.valid)
		}
	}
}

func TestDemoStatusMetadataAndExplorer(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	n := &node{
		dir: t.TempDir(),
		state: diskState{
			Blocks: []Block{genesis}, Mempool: []Transaction{},
			Peers: []string{"http://127.0.0.1:8081"},
		},
	}
	server := httptest.NewServer(nodeHandler(n))
	defer server.Close()

	var status statusResponse
	if err := getJSON(server.URL+"/status", &status); err != nil {
		t.Fatal(err)
	}
	if status.NetworkMode != demoNetworkMode || !strings.Contains(status.ValueNotice, "no real-world value") {
		t.Fatalf("status omitted demo/no-value metadata: %+v", status)
	}
	if status.Height != 0 || status.Tip != genesis.Hash || len(status.Peers) != 1 {
		t.Fatalf("status omitted chain inspection fields: %+v", status)
	}

	response, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	page, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK ||
		!strings.Contains(string(page), "TESTNET ONLY") ||
		!strings.Contains(string(page), "/status") ||
		!strings.Contains(string(page), `id="mine-form"`) ||
		!strings.Contains(string(page), `id="balance-form"`) ||
		!strings.Contains(string(page), `id="block-form"`) {
		t.Fatalf("demo console missing warning or test controls: status=%d", response.StatusCode)
	}
}

func TestAdminBearerTokenProtectsWriteRoutes(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	n := &node{
		dir: t.TempDir(), adminToken: "test-admin-token",
		state: diskState{Blocks: []Block{genesis}, Mempool: []Transaction{}, Peers: []string{}},
	}
	handler := nodeHandler(n)
	for _, path := range []string{"/tx", "/mine", "/sync", "/peers"} {
		t.Run(path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated POST %s returned %d, want 401", path, response.Code)
			}
			request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
			request.Header.Set("Authorization", "Bearer wrong-token")
			response = httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("bad token POST %s returned %d, want 401", path, response.Code)
			}
		})
	}

	request := httptest.NewRequest(http.MethodPost, "/peers",
		strings.NewReader(`{"url":"http://127.0.0.1:8081"}`))
	request.Header.Set("Authorization", "Bearer test-admin-token")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("authorized peer registration returned %d, want 200: %s", response.Code, response.Body.String())
	}
}

func TestPostJSONSendsConfiguredBearerToken(t *testing.T) {
	t.Setenv("LOCALCHAIN_ADMIN_TOKEN", "test-admin-token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-admin-token" {
			t.Errorf("Authorization=%q, want configured bearer token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	var response map[string]any
	if err := postJSON(server.URL, map[string]string{}, &response); err != nil {
		t.Fatal(err)
	}
}

func TestPostJSONDoesNotSendBearerTokenOverRemoteHTTP(t *testing.T) {
	t.Setenv("LOCALCHAIN_ADMIN_TOKEN", "test-admin-token")
	var response map[string]any
	err := postJSON("http://example.com/tx", map[string]string{}, &response)
	if err == nil || !strings.Contains(err.Error(), "refusing to send bearer token") {
		t.Fatalf("postJSON error=%v, want refusal to send token over remote HTTP", err)
	}
}

func TestPeerHeaderFetchRejectsMismatchedChainID(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	otherChainID := strings.Repeat("0", 64)
	if otherChainID == genesis.ChainID {
		otherChainID = strings.Repeat("1", 64)
	}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/height" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(heightResponse{
			Height: 0, Tip: genesis.Hash, ChainID: otherChainID,
		})
	}))
	defer peer.Close()

	n := &node{client: peer.Client()}
	_, err := n.fetchPeerHeaders(context.Background(), peer.URL, genesis.ChainID)
	if err == nil || !strings.Contains(err.Error(), "chain ID") {
		t.Fatalf("fetchPeerHeaders error=%v, want explicit chain-ID mismatch", err)
	}
}

func TestPeerRegistrationAcceptsOnlyLocalHTTPURLs(t *testing.T) {
	tests := []struct {
		value string
		valid bool
	}{
		{value: "http://127.0.0.1:8080", valid: true},
		{value: "http://localhost:8081", valid: true},
		{value: "http://[::1]:8082", valid: true},
		{value: "https://127.0.0.1:8080", valid: false},
		{value: "http://example.com:8080", valid: false},
		{value: "http://127.0.0.1:8080/path", valid: false},
		{value: "http://user@127.0.0.1:8080", valid: false},
		{value: "http://127.0.0.1:99999", valid: false},
	}
	for _, test := range tests {
		t.Run(test.value, func(t *testing.T) {
			_, err := normalizePeerURL(test.value)
			if (err == nil) != test.valid {
				t.Fatalf("normalizePeerURL(%q) error=%v, valid=%v", test.value, err, test.valid)
			}
		})
	}
}

func TestHTTPRateLimiterEnforcesBurst(t *testing.T) {
	limiter := &rateLimiter{maxKeys: 16}
	now := time.Now()
	for request := 0; request < 3; request++ {
		allowed := limiter.allow("route|127.0.0.1", 2, time.Minute, now)
		if allowed != (request < 2) {
			t.Fatalf("request %d allowed=%v, expected %v", request, allowed, request < 2)
		}
	}
	if !limiter.allow("route|127.0.0.1", 2, time.Minute, now.Add(time.Minute)) {
		t.Fatal("rate limit did not refill after interval")
	}
}

func TestHTTPBodyLimitAndReadOnlyRPC(t *testing.T) {
	_, genesis := testWalletAndGenesis(t, 1000*coinUnit)
	n := &node{dir: t.TempDir(), state: diskState{
		Blocks: []Block{genesis}, Mempool: []Transaction{}, Peers: []string{},
	}}
	admin := httptest.NewServer(nodeHandler(n))
	defer admin.Close()
	public := httptest.NewServer(readOnlyNodeHandler(n))
	defer public.Close()

	request := httptest.NewRequest(http.MethodPost, "/sync", strings.NewReader(strings.Repeat(" ", maxHTTPBodyBytes+32)))
	response := httptest.NewRecorder()
	nodeHandler(n).ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request returned %d, want 413", response.Code)
	}

	response = httptest.NewRecorder()
	readOnlyNodeHandler(n).ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/mine", strings.NewReader(`{"miner":"`+genesis.Allocations[0].Address+`"}`)))
	if response.Code != http.StatusForbidden {
		t.Fatalf("public RPC mutation returned %d, want 403", response.Code)
	}
	if _, err := http.Get(public.URL + "/healthz"); err != nil {
		t.Fatalf("public health endpoint unavailable: %v", err)
	}
}

func FuzzTransactionDecode(f *testing.F) {
	wallet, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	genesis, err := makeGenesis(wallet.Address, 1000*coinUnit, 0)
	if err != nil {
		f.Fatal(err)
	}
	recipient, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	tx, err := wallet.sign(genesis.ChainID, recipient.Address, 1, 1, 1)
	if err != nil {
		f.Fatal(err)
	}
	encoded, _ := json.Marshal(tx)
	f.Add(encoded)
	f.Add([]byte(`{"from":"0x00"}`))
	f.Add([]byte("{"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxHTTPBodyBytes {
			t.Skip()
		}
		var decoded Transaction
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&decoded); err != nil {
			return
		}
		_, _ = transactionSigningBytes(decoded)
		_, _ = transactionID(decoded)
	})
}

func FuzzHeaderDecode(f *testing.F) {
	wallet, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	genesis, err := makeGenesis(wallet.Address, 1000*coinUnit, 0)
	if err != nil {
		f.Fatal(err)
	}
	encoded, _ := json.Marshal(headerOf(genesis))
	f.Add(encoded)
	f.Add([]byte(`{"index":18446744073709551615,"difficulty":-1}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxHTTPBodyBytes {
			t.Skip()
		}
		var header BlockHeader
		if err := json.Unmarshal(data, &header); err != nil {
			return
		}
		_, _ = canonicalHeaderBytes(header)
		_ = blockHash(blockFromHeader(header))
	})
}

func FuzzMerkleVerification(f *testing.F) {
	sender, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	genesis, err := makeGenesis(sender.Address, 1000*coinUnit, 0)
	if err != nil {
		f.Fatal(err)
	}
	recipient, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	tx, err := sender.sign(genesis.ChainID, recipient.Address, 1, 1, 1)
	if err != nil {
		f.Fatal(err)
	}
	encoded, _ := json.Marshal([]Transaction{tx})
	f.Add(encoded)
	f.Add([]byte("[]"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxHTTPBodyBytes {
			t.Skip()
		}
		var txs []Transaction
		if err := json.Unmarshal(data, &txs); err != nil || len(txs) > maxMempoolTx {
			return
		}
		root, err := transactionRoot(txs, genesis.ChainID)
		if err != nil {
			return
		}
		if err := verifyMerkleRoot(txs, genesis.ChainID, root); err != nil {
			t.Fatalf("root computed by encoder did not verify: %v", err)
		}
		tampered := "0" + root[1:]
		if tampered == root {
			tampered = "1" + root[1:]
		}
		if err := verifyMerkleRoot(txs, genesis.ChainID, tampered); err == nil {
			t.Fatal("tampered root verified")
		}
	})
}

func FuzzStateTransition(f *testing.F) {
	sender, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	genesis, err := makeGenesis(sender.Address, 1000*coinUnit, 0)
	if err != nil {
		f.Fatal(err)
	}
	recipient, err := newWallet()
	if err != nil {
		f.Fatal(err)
	}
	tx, err := sender.sign(genesis.ChainID, recipient.Address, 1, 1, 1)
	if err != nil {
		f.Fatal(err)
	}
	encoded, _ := json.Marshal(tx)
	f.Add(encoded)
	f.Add([]byte("{}"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxHTTPBodyBytes {
			t.Skip()
		}
		var candidate Transaction
		if err := json.Unmarshal(data, &candidate); err != nil {
			return
		}
		root, err := transactionRoot([]Transaction{candidate}, genesis.ChainID)
		if err != nil {
			return
		}
		ledger, err := validateChain([]Block{genesis})
		if err != nil {
			t.Fatal(err)
		}
		before := cloneLedger(ledger)
		block := makeTestBlock(t, genesis, sender.Address, []Transaction{candidate})
		err = applyBlock(&ledger, genesis, block, 1)
		if err != nil {
			if ledger.Balances[sender.Address] != before.Balances[sender.Address] ||
				ledger.Nonces[sender.Address] != before.Nonces[sender.Address] {
				t.Fatal("invalid transition partially mutated state")
			}
			return
		}
		if root != block.TransactionRoot || ledger.Nonces[candidate.From] != 1 {
			t.Fatal("valid transition did not commit expected root/nonce")
		}
	})
}
