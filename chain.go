package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	coinDecimals            = 8
	coinUnit          int64 = 100_000_000
	minFee            int64 = 1
	maxDifficulty           = 5
	defaultDifficulty       = 2
	maxMempoolTx            = 1024
	maxChainBlocks          = 100_000
)

var (
	errDuplicateTransaction = errors.New("transaction is already pending")
	errPoolFeeTooLow        = errors.New("mempool is full and transaction fee is not high enough to evict")
)

type Transaction struct {
	ChainID   string `json:"chain_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Amount    int64  `json:"amount"`
	Fee       int64  `json:"fee"`
	Nonce     uint64 `json:"nonce"`
	PublicKey string `json:"public_key"`
	Signature string `json:"signature"`
}

type Allocation struct {
	Address string `json:"address"`
	Amount  int64  `json:"amount"`
}

type Block struct {
	ChainID         string        `json:"chain_id"`
	Index           uint64        `json:"index"`
	Timestamp       int64         `json:"timestamp"`
	PreviousHash    string        `json:"previous_hash"`
	TransactionRoot string        `json:"transaction_root"`
	Nonce           uint64        `json:"nonce"`
	Hash            string        `json:"hash"`
	Difficulty      int           `json:"difficulty"`
	Miner           string        `json:"miner,omitempty"`
	FeeReward       int64         `json:"fee_reward"`
	Allocations     []Allocation  `json:"allocations,omitempty"`
	Transactions    []Transaction `json:"transactions"`
}

type BlockHeader struct {
	ChainID         string       `json:"chain_id"`
	Index           uint64       `json:"index"`
	Timestamp       int64        `json:"timestamp"`
	PreviousHash    string       `json:"previous_hash"`
	TransactionRoot string       `json:"transaction_root"`
	Nonce           uint64       `json:"nonce"`
	Hash            string       `json:"hash"`
	Difficulty      int          `json:"difficulty"`
	Miner           string       `json:"miner,omitempty"`
	FeeReward       int64        `json:"fee_reward"`
	Allocations     []Allocation `json:"allocations,omitempty"`
}

type Wallet struct {
	Address    string `json:"address"`
	PrivateKey string `json:"private_key"`
}

type diskState struct {
	Blocks  []Block       `json:"blocks"`
	Mempool []Transaction `json:"mempool"`
	Peers   []string      `json:"peers"`
}

type Ledger struct {
	Balances map[string]int64
	Nonces   map[string]uint64
}

type RejectedTransaction struct {
	ID     string
	Reason string
}

type diskEnvelope struct {
	Version  int             `json:"version"`
	Checksum string          `json:"checksum"`
	Payload  json.RawMessage `json:"payload"`
}

func newWallet() (Wallet, error) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return Wallet{}, err
	}
	return Wallet{
		Address:    addressForKey(publicKey),
		PrivateKey: hex.EncodeToString(privateKey),
	}, nil
}

func newChainID() (string, error) {
	id := make([]byte, sha256.Size)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return hex.EncodeToString(id), nil
}

func addressForKey(publicKey ed25519.PublicKey) string {
	sum := sha256.Sum256(publicKey)
	return "0x" + hex.EncodeToString(sum[:20])
}

func (w Wallet) private() (ed25519.PrivateKey, error) {
	raw, err := hex.DecodeString(w.PrivateKey)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, errors.New("wallet has an invalid private key")
	}
	key := ed25519.PrivateKey(raw)
	publicKey, ok := key.Public().(ed25519.PublicKey)
	if !ok || !validAddress(w.Address) || addressForKey(publicKey) != w.Address {
		return nil, errors.New("wallet address does not match its private key")
	}
	return key, nil
}

func (w Wallet) sign(chainID, to string, amount, fee int64, nonce uint64) (Transaction, error) {
	privateKey, err := w.private()
	if err != nil {
		return Transaction{}, err
	}
	if !validChainID(chainID) || !validAddress(to) {
		return Transaction{}, errors.New("invalid chain ID or recipient address")
	}
	tx := Transaction{
		ChainID: chainID, From: w.Address, To: to,
		Amount: amount, Fee: fee, Nonce: nonce,
		PublicKey: hex.EncodeToString(privateKey.Public().(ed25519.PublicKey)),
	}
	message, err := transactionSigningBytes(tx)
	if err != nil {
		return Transaction{}, err
	}
	tx.Signature = hex.EncodeToString(ed25519.Sign(privateKey, message))
	return tx, nil
}

func validChainID(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	raw, err := hex.DecodeString(value)
	return err == nil && len(raw) == sha256.Size
}

func validAddress(address string) bool {
	if len(address) != 42 || !strings.HasPrefix(address, "0x") || strings.ToLower(address) != address {
		return false
	}
	raw, err := hex.DecodeString(address[2:])
	return err == nil && len(raw) == 20
}

func decodeFixedHex(value string, size int, field string) ([]byte, error) {
	raw, err := hex.DecodeString(value)
	if err != nil || len(raw) != size || strings.ToLower(value) != value {
		return nil, fmt.Errorf("%s must be %d lowercase hex bytes", field, size)
	}
	return raw, nil
}

func putUint64(buffer *bytes.Buffer, value uint64) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], value)
	_, _ = buffer.Write(raw[:])
}

func transactionSigningBytes(tx Transaction) ([]byte, error) {
	chainID, err := decodeFixedHex(tx.ChainID, sha256.Size, "chain ID")
	if err != nil {
		return nil, err
	}
	from, err := decodeFixedHex(strings.TrimPrefix(tx.From, "0x"), 20, "sender")
	if err != nil || !validAddress(tx.From) {
		return nil, errors.New("sender must be a 20-byte lowercase address")
	}
	to, err := decodeFixedHex(strings.TrimPrefix(tx.To, "0x"), 20, "recipient")
	if err != nil || !validAddress(tx.To) {
		return nil, errors.New("recipient must be a 20-byte lowercase address")
	}
	publicKey, err := decodeFixedHex(tx.PublicKey, ed25519.PublicKeySize, "public key")
	if err != nil {
		return nil, err
	}
	if tx.Amount <= 0 || tx.Fee < 0 {
		return nil, errors.New("invalid transaction amount or fee")
	}
	buffer := new(bytes.Buffer)
	_, _ = buffer.Write([]byte("LOCALCHAIN/TRANSACTION/SIGNATURE/v1\x00"))
	_, _ = buffer.Write(chainID)
	_, _ = buffer.Write(from)
	_, _ = buffer.Write(to)
	putUint64(buffer, uint64(tx.Amount))
	putUint64(buffer, uint64(tx.Fee))
	putUint64(buffer, tx.Nonce)
	_, _ = buffer.Write(publicKey)
	return buffer.Bytes(), nil
}

func transactionID(tx Transaction) ([32]byte, error) {
	payload, err := transactionSigningBytes(tx)
	if err != nil {
		return [32]byte{}, err
	}
	signature, err := decodeFixedHex(tx.Signature, ed25519.SignatureSize, "signature")
	if err != nil {
		return [32]byte{}, err
	}
	buffer := new(bytes.Buffer)
	_, _ = buffer.Write([]byte("LOCALCHAIN/TRANSACTION/ID/v1\x00"))
	_, _ = buffer.Write(payload)
	_, _ = buffer.Write(signature)
	return sha256.Sum256(buffer.Bytes()), nil
}

func transactionRoot(txs []Transaction, chainID string) (string, error) {
	if !validChainID(chainID) {
		return "", errors.New("invalid chain ID for Merkle root")
	}
	if len(txs) == 0 {
		sum := sha256.Sum256([]byte("LOCALCHAIN/MERKLE/EMPTY/v1\x00" + chainID))
		return hex.EncodeToString(sum[:]), nil
	}
	level := make([][]byte, len(txs))
	for i, tx := range txs {
		if tx.ChainID != chainID {
			return "", errors.New("transaction belongs to a different chain")
		}
		id, err := transactionID(tx)
		if err != nil {
			return "", err
		}
		leafInput := append([]byte("LOCALCHAIN/MERKLE/LEAF/v1\x00"), id[:]...)
		leaf := sha256.Sum256(leafInput)
		level[i] = append([]byte{}, leaf[:]...)
	}
	for len(level) > 1 {
		next := make([][]byte, 0, (len(level)+1)/2)
		for i := 0; i < len(level); i += 2 {
			right := level[i]
			if i+1 < len(level) {
				right = level[i+1]
			}
			input := append([]byte("LOCALCHAIN/MERKLE/NODE/v1\x00"), level[i]...)
			input = append(input, right...)
			sum := sha256.Sum256(input)
			next = append(next, append([]byte{}, sum[:]...))
		}
		level = next
	}
	return hex.EncodeToString(level[0]), nil
}

func verifyMerkleRoot(txs []Transaction, chainID, expected string) error {
	actual, err := transactionRoot(txs, chainID)
	if err != nil {
		return err
	}
	if actual != expected {
		return errors.New("Merkle root mismatch")
	}
	return nil
}

func headerOf(block Block) BlockHeader {
	return BlockHeader{
		ChainID: block.ChainID, Index: block.Index, Timestamp: block.Timestamp,
		PreviousHash: block.PreviousHash, TransactionRoot: block.TransactionRoot,
		Nonce: block.Nonce, Hash: block.Hash, Difficulty: block.Difficulty,
		Miner: block.Miner, FeeReward: block.FeeReward,
		Allocations: append([]Allocation{}, block.Allocations...),
	}
}

func blockFromHeader(header BlockHeader) Block {
	return Block{
		ChainID: header.ChainID, Index: header.Index, Timestamp: header.Timestamp,
		PreviousHash: header.PreviousHash, TransactionRoot: header.TransactionRoot,
		Nonce: header.Nonce, Hash: header.Hash, Difficulty: header.Difficulty,
		Miner: header.Miner, FeeReward: header.FeeReward,
		Allocations: append([]Allocation{}, header.Allocations...),
	}
}

func canonicalHeaderBytes(header BlockHeader) ([]byte, error) {
	chainID, err := decodeFixedHex(header.ChainID, sha256.Size, "chain ID")
	if err != nil {
		return nil, err
	}
	if header.Timestamp < 0 || header.Difficulty < 0 || header.Difficulty > maxDifficulty || header.FeeReward < 0 {
		return nil, errors.New("invalid block header numeric field")
	}
	var previousHash, root, miner []byte
	if header.Index == 0 {
		if header.PreviousHash != "" || header.Miner != "" {
			return nil, errors.New("invalid genesis previous hash or miner")
		}
		previousHash = make([]byte, sha256.Size)
		miner = make([]byte, 20)
	} else {
		previousHash, err = decodeFixedHex(header.PreviousHash, sha256.Size, "previous hash")
		if err != nil {
			return nil, err
		}
		if !validAddress(header.Miner) {
			return nil, errors.New("miner must be a 20-byte lowercase address")
		}
		miner, _ = hex.DecodeString(strings.TrimPrefix(header.Miner, "0x"))
	}
	root, err = decodeFixedHex(header.TransactionRoot, sha256.Size, "transaction root")
	if err != nil {
		return nil, err
	}
	if len(header.Allocations) > 1024 {
		return nil, errors.New("too many genesis allocations")
	}
	allocations := append([]Allocation{}, header.Allocations...)
	sort.Slice(allocations, func(i, j int) bool { return allocations[i].Address < allocations[j].Address })
	buffer := new(bytes.Buffer)
	_, _ = buffer.Write([]byte("LOCALCHAIN/BLOCK/HEADER/v1\x00"))
	_, _ = buffer.Write(chainID)
	putUint64(buffer, header.Index)
	putUint64(buffer, uint64(header.Timestamp))
	_, _ = buffer.Write(previousHash)
	_, _ = buffer.Write(root)
	putUint64(buffer, header.Nonce)
	var difficulty [4]byte
	binary.BigEndian.PutUint32(difficulty[:], uint32(header.Difficulty))
	_, _ = buffer.Write(difficulty[:])
	_, _ = buffer.Write(miner)
	putUint64(buffer, uint64(header.FeeReward))
	var count [4]byte
	binary.BigEndian.PutUint32(count[:], uint32(len(allocations)))
	_, _ = buffer.Write(count[:])
	for _, allocation := range allocations {
		if !validAddress(allocation.Address) || allocation.Amount <= 0 {
			return nil, errors.New("invalid genesis allocation")
		}
		address, _ := hex.DecodeString(strings.TrimPrefix(allocation.Address, "0x"))
		_, _ = buffer.Write(address)
		putUint64(buffer, uint64(allocation.Amount))
	}
	return buffer.Bytes(), nil
}

func blockHash(block Block) string {
	header := headerOf(block)
	encoded, err := canonicalHeaderBytes(header)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func meetsDifficulty(hash string, difficulty int) bool {
	return difficulty >= 0 && difficulty <= maxDifficulty &&
		strings.HasPrefix(hash, strings.Repeat("0", difficulty))
}

func mineBlock(block Block) (Block, error) {
	return mineBlockContext(context.Background(), block)
}

func mineBlockContext(ctx context.Context, block Block) (Block, error) {
	if block.Difficulty < 0 || block.Difficulty > maxDifficulty {
		return Block{}, fmt.Errorf("difficulty must be between 0 and %d", maxDifficulty)
	}
	block.Hash = ""
	for {
		if err := ctx.Err(); err != nil {
			return Block{}, err
		}
		hash := blockHash(block)
		if hash == "" {
			return Block{}, errors.New("cannot encode block header")
		}
		if meetsDifficulty(hash, block.Difficulty) {
			block.Hash = hash
			return block, nil
		}
		if block.Nonce == math.MaxUint64 {
			return Block{}, errors.New("nonce space exhausted")
		}
		block.Nonce++
	}
}

func makeGenesis(address string, allocation int64, difficulty int) (Block, error) {
	if !validAddress(address) {
		return Block{}, errors.New("invalid genesis address")
	}
	if allocation <= 0 {
		return Block{}, errors.New("genesis allocation must be positive")
	}
	chainID, err := newChainID()
	if err != nil {
		return Block{}, err
	}
	root, err := transactionRoot(nil, chainID)
	if err != nil {
		return Block{}, err
	}
	block := Block{
		ChainID: chainID, TransactionRoot: root, Difficulty: difficulty,
		Allocations:  []Allocation{{Address: address, Amount: allocation}},
		Transactions: []Transaction{},
	}
	return mineBlock(block)
}

func cloneLedger(ledger Ledger) Ledger {
	copy := Ledger{Balances: make(map[string]int64, len(ledger.Balances)), Nonces: make(map[string]uint64, len(ledger.Nonces))}
	for address, balance := range ledger.Balances {
		copy.Balances[address] = balance
	}
	for address, nonce := range ledger.Nonces {
		copy.Nonces[address] = nonce
	}
	return copy
}

func verifyTransaction(tx Transaction, chainID string, ledger Ledger) error {
	if tx.ChainID != chainID || !validChainID(tx.ChainID) {
		return errors.New("transaction chain ID mismatch")
	}
	if !validAddress(tx.From) || !validAddress(tx.To) {
		return errors.New("transaction contains an invalid address")
	}
	if tx.Amount <= 0 || tx.Fee < minFee || tx.Amount > math.MaxInt64-tx.Fee {
		return errors.New("transaction amount or fee is below the valid range")
	}
	if ledger.Nonces[tx.From] == math.MaxUint64 {
		return errors.New("account nonce exhausted")
	}
	if tx.Nonce != ledger.Nonces[tx.From]+1 {
		return fmt.Errorf("invalid nonce: expected %d", ledger.Nonces[tx.From]+1)
	}
	publicKeyBytes, err := decodeFixedHex(tx.PublicKey, ed25519.PublicKeySize, "public key")
	if err != nil {
		return err
	}
	publicKey := ed25519.PublicKey(publicKeyBytes)
	if addressForKey(publicKey) != tx.From {
		return errors.New("transaction public key does not match sender")
	}
	signature, err := decodeFixedHex(tx.Signature, ed25519.SignatureSize, "signature")
	if err != nil {
		return err
	}
	signingBytes, err := transactionSigningBytes(tx)
	if err != nil {
		return err
	}
	if !ed25519.Verify(publicKey, signingBytes, signature) {
		return errors.New("invalid transaction signature")
	}
	total := tx.Amount + tx.Fee
	if ledger.Balances[tx.From] < total {
		return errors.New("insufficient balance for amount and fee")
	}
	if tx.From != tx.To && ledger.Balances[tx.To] > math.MaxInt64-tx.Amount {
		return errors.New("recipient balance overflow")
	}
	return nil
}

func applyTransaction(tx Transaction, chainID string, ledger *Ledger) error {
	if err := verifyTransaction(tx, chainID, *ledger); err != nil {
		return err
	}
	total := tx.Amount + tx.Fee
	ledger.Balances[tx.From] -= total
	if ledger.Balances[tx.To] > math.MaxInt64-tx.Amount {
		return errors.New("recipient balance overflow")
	}
	ledger.Balances[tx.To] += tx.Amount
	ledger.Nonces[tx.From]++
	return nil
}

func validateGenesis(genesis Block) (Ledger, error) {
	if genesis.Index != 0 || genesis.Timestamp != 0 || genesis.PreviousHash != "" ||
		genesis.Miner != "" || genesis.FeeReward != 0 || len(genesis.Transactions) != 0 ||
		len(genesis.Allocations) == 0 || !validChainID(genesis.ChainID) {
		return Ledger{}, errors.New("invalid genesis fields")
	}
	root, err := transactionRoot(nil, genesis.ChainID)
	if err != nil || genesis.TransactionRoot != root {
		return Ledger{}, errors.New("invalid genesis transaction root")
	}
	if genesis.Hash != blockHash(genesis) || !meetsDifficulty(genesis.Hash, genesis.Difficulty) {
		return Ledger{}, errors.New("invalid genesis hash or proof of work")
	}
	ledger := Ledger{Balances: make(map[string]int64), Nonces: make(map[string]uint64)}
	var supply int64
	lastAddress := ""
	for _, allocation := range genesis.Allocations {
		if !validAddress(allocation.Address) || allocation.Amount <= 0 || allocation.Address <= lastAddress {
			return Ledger{}, errors.New("genesis allocations must be valid, unique, and address-sorted")
		}
		if supply > math.MaxInt64-allocation.Amount {
			return Ledger{}, errors.New("genesis supply overflow")
		}
		supply += allocation.Amount
		ledger.Balances[allocation.Address] = allocation.Amount
		lastAddress = allocation.Address
	}
	return ledger, nil
}

func validateBlockHeader(block, previous Block, expectedIndex uint64, chainID string) error {
	if block.ChainID != chainID || !validChainID(block.ChainID) {
		return errors.New("block chain ID mismatch")
	}
	if block.Index != expectedIndex || block.PreviousHash != previous.Hash || block.Timestamp < previous.Timestamp {
		return errors.New("block linkage or timestamp is invalid")
	}
	if block.Difficulty != previous.Difficulty || block.Difficulty < 0 || block.Difficulty > maxDifficulty {
		return errors.New("block difficulty mismatch")
	}
	if !validAddress(block.Miner) || len(block.Allocations) != 0 || block.FeeReward < 0 {
		return errors.New("invalid block miner, allocations, or fee reward")
	}
	if block.Hash != blockHash(block) || !meetsDifficulty(block.Hash, block.Difficulty) {
		return errors.New("invalid block hash or proof of work")
	}
	return nil
}

func applyBlock(ledger *Ledger, previous, block Block, expectedIndex uint64) error {
	chainID := previous.ChainID
	if err := validateBlockHeader(block, previous, expectedIndex, chainID); err != nil {
		return err
	}
	if err := verifyMerkleRoot(block.Transactions, chainID, block.TransactionRoot); err != nil {
		return fmt.Errorf("invalid Merkle/transaction root: %w", err)
	}
	next := cloneLedger(*ledger)
	var fees int64
	lastFrom := ""
	var lastNonce uint64
	seen := make(map[[32]byte]struct{}, len(block.Transactions))
	for _, tx := range block.Transactions {
		if tx.From < lastFrom || (tx.From == lastFrom && tx.Nonce <= lastNonce) {
			return errors.New("block transactions are not in canonical sender/nonce order")
		}
		id, err := transactionID(tx)
		if err != nil {
			return err
		}
		if _, exists := seen[id]; exists {
			return errors.New("duplicate transaction in block")
		}
		seen[id] = struct{}{}
		if err := applyTransaction(tx, chainID, &next); err != nil {
			return fmt.Errorf("invalid transaction: %w", err)
		}
		if fees > math.MaxInt64-tx.Fee {
			return errors.New("block fee reward overflow")
		}
		fees += tx.Fee
		lastFrom, lastNonce = tx.From, tx.Nonce
	}
	if block.FeeReward != fees {
		return errors.New("block fee reward does not match transaction fees")
	}
	if next.Balances[block.Miner] > math.MaxInt64-fees {
		return errors.New("miner balance overflow")
	}
	next.Balances[block.Miner] += fees
	*ledger = next
	return nil
}

func validateChain(blocks []Block) (Ledger, error) {
	if len(blocks) == 0 || len(blocks) > maxChainBlocks {
		return Ledger{}, errors.New("chain is empty or exceeds block limit")
	}
	ledger, err := validateGenesis(blocks[0])
	if err != nil {
		return Ledger{}, err
	}
	for index := 1; index < len(blocks); index++ {
		if err := applyBlock(&ledger, blocks[index-1], blocks[index], uint64(index)); err != nil {
			return Ledger{}, fmt.Errorf("invalid block %d: %w", index, err)
		}
	}
	return ledger, nil
}

func transactionLess(a, b Transaction) bool {
	if a.From != b.From {
		return a.From < b.From
	}
	return a.Nonce < b.Nonce
}

func validateMempool(blocks []Block, txs []Transaction) error {
	if len(txs) > maxMempoolTx {
		return errors.New("mempool exceeds capacity")
	}
	ledger, err := validateChain(blocks)
	if err != nil {
		return err
	}
	seen := make(map[[32]byte]struct{}, len(txs))
	for index, tx := range txs {
		if tx.Fee < minFee {
			return errors.New("pending transaction is below fee floor")
		}
		if index > 0 && !transactionLess(txs[index-1], tx) {
			return errors.New("mempool is not in canonical sender/nonce order")
		}
		id, err := transactionID(tx)
		if err != nil {
			return err
		}
		if _, exists := seen[id]; exists {
			return errors.New("duplicate pending transaction")
		}
		seen[id] = struct{}{}
		if err := applyTransaction(tx, blocks[0].ChainID, &ledger); err != nil {
			return fmt.Errorf("invalid pending transaction: %w", err)
		}
	}
	return nil
}

func cloneState(state diskState) diskState {
	return diskState{
		Blocks:  append([]Block{}, state.Blocks...),
		Mempool: append([]Transaction{}, state.Mempool...),
		Peers:   append([]string{}, state.Peers...),
	}
}

func addMempoolTransaction(state diskState, tx Transaction) (diskState, bool, error) {
	if tx.Fee < minFee {
		return diskState{}, false, fmt.Errorf("fee must be at least %d atomic unit", minFee)
	}
	id, err := transactionID(tx)
	if err != nil {
		return diskState{}, false, err
	}
	for _, pending := range state.Mempool {
		pendingID, err := transactionID(pending)
		if err != nil {
			return diskState{}, false, err
		}
		if id == pendingID {
			return cloneState(state), true, nil
		}
	}
	next := cloneState(state)
	for _, pending := range next.Mempool {
		if pending.From == tx.From && pending.Nonce == tx.Nonce {
			if tx.Fee <= pending.Fee {
				return diskState{}, false, errors.New("replacement transaction fee must increase")
			}
			filtered := next.Mempool[:0]
			for _, existing := range next.Mempool {
				if existing.From != tx.From || existing.Nonce < tx.Nonce {
					filtered = append(filtered, existing)
				}
			}
			next.Mempool = filtered
			break
		}
	}
	if len(next.Mempool) >= maxMempoolTx {
		next.Mempool, err = evictLowestForIncoming(next.Mempool, tx)
		if err != nil {
			return diskState{}, false, err
		}
	}
	next.Mempool = append(next.Mempool, tx)
	sort.Slice(next.Mempool, func(i, j int) bool { return transactionLess(next.Mempool[i], next.Mempool[j]) })
	if err := validateMempool(next.Blocks, next.Mempool); err != nil {
		return diskState{}, false, err
	}
	return next, false, nil
}

func evictLowestForIncoming(pool []Transaction, incoming Transaction) ([]Transaction, error) {
	if len(pool) < maxMempoolTx {
		return append([]Transaction{}, pool...), nil
	}
	lowest := 0
	for index := 1; index < len(pool); index++ {
		if pool[index].Fee < pool[lowest].Fee ||
			(pool[index].Fee == pool[lowest].Fee &&
				(pool[index].From > pool[lowest].From ||
					(pool[index].From == pool[lowest].From && pool[index].Nonce > pool[lowest].Nonce))) {
			lowest = index
		}
	}
	if incoming.Fee <= pool[lowest].Fee {
		return nil, errPoolFeeTooLow
	}
	evicted := pool[lowest]
	result := make([]Transaction, 0, len(pool)-1)
	for _, pending := range pool {
		if pending.From != evicted.From || pending.Nonce < evicted.Nonce {
			result = append(result, pending)
		}
	}
	return result, nil
}

func revalidateMempool(blocks []Block, pending []Transaction) ([]Transaction, []RejectedTransaction) {
	sorted := append([]Transaction{}, pending...)
	sort.Slice(sorted, func(i, j int) bool { return transactionLess(sorted[i], sorted[j]) })
	state := diskState{Blocks: blocks, Mempool: []Transaction{}, Peers: []string{}}
	rejected := make([]RejectedTransaction, 0)
	for _, tx := range sorted {
		next, _, err := addMempoolTransaction(state, tx)
		if err == nil {
			state = next
			continue
		}
		id, idErr := transactionID(tx)
		if idErr != nil {
			rejected = append(rejected, RejectedTransaction{Reason: err.Error()})
		} else {
			rejected = append(rejected, RejectedTransaction{ID: hex.EncodeToString(id[:]), Reason: err.Error()})
		}
	}
	return state.Mempool, rejected
}

func blockWork(difficulty int) *big.Int {
	return new(big.Int).Lsh(big.NewInt(1), uint(4*difficulty))
}

func chainWork(blocks []Block) *big.Int {
	work := new(big.Int)
	for _, block := range blocks {
		work.Add(work, blockWork(block.Difficulty))
	}
	return work
}

func betterChain(candidate, current []Block) bool {
	candidateWork, currentWork := chainWork(candidate), chainWork(current)
	if compare := candidateWork.Cmp(currentWork); compare != 0 {
		return compare > 0
	}
	if len(candidate) != len(current) {
		return len(candidate) > len(current)
	}
	if len(candidate) == 0 {
		return false
	}
	return candidate[len(candidate)-1].Hash < current[len(current)-1].Hash
}

func parseAmount(value string) (int64, error) {
	if value == "" || strings.HasPrefix(value, "-") {
		return 0, errors.New("amount must be a positive decimal coin value")
	}
	parts := strings.Split(value, ".")
	if len(parts) > 2 || parts[0] == "" {
		return 0, errors.New("invalid coin amount")
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole > math.MaxInt64/coinUnit {
		return 0, errors.New("coin amount is too large or invalid")
	}
	fraction := ""
	if len(parts) == 2 {
		fraction = parts[1]
	}
	if len(fraction) > coinDecimals {
		return 0, fmt.Errorf("amount supports at most %d decimal places", coinDecimals)
	}
	for _, digit := range fraction {
		if digit < '0' || digit > '9' {
			return 0, errors.New("invalid coin amount")
		}
	}
	fraction += strings.Repeat("0", coinDecimals-len(fraction))
	var fractional int64
	if fraction != "" {
		fractional, err = strconv.ParseInt(fraction, 10, 64)
		if err != nil {
			return 0, errors.New("invalid coin amount")
		}
	}
	if whole == math.MaxInt64/coinUnit && fractional > math.MaxInt64-whole*coinUnit {
		return 0, errors.New("coin amount is too large")
	}
	return whole*coinUnit + fractional, nil
}

func formatAmount(amount int64) string {
	return fmt.Sprintf("%d.%08d", amount/coinUnit, amount%coinUnit)
}

func nowTimestamp() int64 { return time.Now().UnixMilli() }

func stateChecksum(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func validateDiskState(state diskState) error {
	if _, err := validateChain(state.Blocks); err != nil {
		return err
	}
	if err := validateMempool(state.Blocks, state.Mempool); err != nil {
		return err
	}
	if len(state.Peers) > 32 {
		return errors.New("too many registered peers")
	}
	seen := make(map[string]struct{}, len(state.Peers))
	for _, peer := range state.Peers {
		if err := validatePeerURL(peer); err != nil {
			return err
		}
		if _, exists := seen[peer]; exists {
			return errors.New("duplicate registered peer")
		}
		seen[peer] = struct{}{}
	}
	return nil
}

func decodeStateFile(encoded []byte) (diskState, error) {
	var envelope diskEnvelope
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return diskState{}, err
	}
	if envelope.Version != 1 || len(envelope.Payload) == 0 {
		return diskState{}, errors.New("state envelope version or integrity checksum is invalid")
	}
	var state diskState
	if err := json.Unmarshal(envelope.Payload, &state); err != nil {
		return diskState{}, err
	}
	canonicalPayload, err := json.Marshal(state)
	if err != nil {
		return diskState{}, err
	}
	if stateChecksum(canonicalPayload) != envelope.Checksum {
		return diskState{}, errors.New("state integrity checksum is invalid")
	}
	if err := validateDiskState(state); err != nil {
		return diskState{}, fmt.Errorf("state validation failed: %w", err)
	}
	return state, nil
}

func saveState(dir string, state diskState) error {
	if err := validateDiskState(state); err != nil {
		return fmt.Errorf("refusing to persist invalid state: %w", err)
	}
	payload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	envelope, err := json.MarshalIndent(diskEnvelope{
		Version: 1, Checksum: stateChecksum(payload), Payload: payload,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "state.json")
	backupPath := path + ".bak"
	temp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0600); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(envelope); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	mainBytes, mainErr := os.ReadFile(path)
	mainValid := false
	if mainErr == nil {
		_, mainErr = decodeStateFile(mainBytes)
		mainValid = mainErr == nil
	} else if !os.IsNotExist(mainErr) {
		return mainErr
	}
	backupBytes, backupErr := os.ReadFile(backupPath)
	backupValid := false
	if backupErr == nil {
		_, backupErr = decodeStateFile(backupBytes)
		backupValid = backupErr == nil
	} else if !os.IsNotExist(backupErr) {
		return backupErr
	}
	if mainErr != nil && !os.IsNotExist(mainErr) && !backupValid {
		return fmt.Errorf("existing state is invalid and no valid backup exists: %w", mainErr)
	}
	if mainValid {
		if err := os.Remove(backupPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(path, backupPath); err != nil {
			return err
		}
	} else if !os.IsNotExist(mainErr) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Rename(tempPath, path); err != nil {
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) && backupValid {
			_ = os.Rename(backupPath, path)
		} else if _, statErr := os.Stat(path); os.IsNotExist(statErr) && mainValid {
			_ = os.Rename(backupPath, path)
		}
		return err
	}
	if err := syncDirectory(dir); err != nil {
		fmt.Fprintf(os.Stderr, "warning: state file committed but directory sync failed: %v\n", err)
	}
	return nil
}

func syncDirectory(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	if err := handle.Sync(); err != nil {
		if runtime.GOOS == "windows" {
			return nil
		}
		return err
	}
	return nil
}

func loadState(dir string) (diskState, bool, error) {
	path := filepath.Join(dir, "state.json")
	encoded, mainErr := os.ReadFile(path)
	if mainErr == nil {
		state, err := decodeStateFile(encoded)
		if err == nil {
			return state, false, nil
		}
		mainErr = err
	}
	backupPath := path + ".bak"
	backup, backupErr := os.ReadFile(backupPath)
	if backupErr == nil {
		state, err := decodeStateFile(backup)
		if err == nil {
			fmt.Fprintf(os.Stderr, "warning: recovered chain state from %s after primary state failed validation\n", backupPath)
			return state, true, nil
		}
		backupErr = err
	}
	if mainErr != nil && backupErr != nil {
		return diskState{}, false, fmt.Errorf("primary state unavailable/invalid (%v); backup unavailable/invalid (%v)", mainErr, backupErr)
	}
	if mainErr != nil {
		return diskState{}, false, mainErr
	}
	return diskState{}, false, backupErr
}

func writeWallet(path string, wallet Wallet) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("wallet already exists: %s", path)
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(wallet, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(encoded); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func readWallet(path string) (Wallet, error) {
	encoded, err := os.ReadFile(path)
	if err != nil {
		return Wallet{}, err
	}
	var wallet Wallet
	if err := json.Unmarshal(encoded, &wallet); err != nil {
		return Wallet{}, fmt.Errorf("read wallet: %w", err)
	}
	if _, err := wallet.private(); err != nil {
		return Wallet{}, err
	}
	return wallet, nil
}
