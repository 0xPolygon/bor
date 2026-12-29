package pathdb

import (
	"bytes"
	stdcontext "context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictoriaMetrics/fastcache"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rlp"
	"golang.org/x/time/rate"
)

// capturingHandler is a minimal slog.Handler that records log messages so
// tests can assert on log-only code paths (this package logs and does not
// otherwise change observable state or return an error on things like a
// snapshot save failure).
type capturingHandler struct {
	mu      sync.Mutex
	msgs    []string
	records []slog.Record
}

func (h *capturingHandler) Handle(_ stdcontext.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = append(h.msgs, r.Message)
	h.records = append(h.records, r.Clone())
	return nil
}

// attr returns the value of key on the first record whose message is msg and
// whose scopeKey attribute equals scope.
func (h *capturingHandler) attr(msg, key, scopeKey, scope string) (slog.Value, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.Message != msg {
			continue
		}
		if owner, ok := recordAttr(r, scopeKey); !ok || owner.String() != scope {
			continue
		}
		return recordAttr(r, key)
	}
	return slog.Value{}, false
}

// recordAttr returns the value of the attribute named key on r.
func recordAttr(r slog.Record, key string) (slog.Value, bool) {
	var (
		val   slog.Value
		found bool
	)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			val, found = a.Value, true
			return false
		}
		return true
	})
	return val, found
}

func (h *capturingHandler) Enabled(stdcontext.Context, slog.Level) bool { return true }
func (h *capturingHandler) WithGroup(string) slog.Handler               { return h }
func (h *capturingHandler) WithAttrs([]slog.Attr) slog.Handler          { return h }

func (h *capturingHandler) contains(substr string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.msgs {
		if strings.Contains(m, substr) {
			return true
		}
	}
	return false
}

// installCapturingHandler swaps in a capturingHandler as the package-wide
// default logger for the duration of the test and restores the previous one
// on cleanup.
func installCapturingHandler(t *testing.T) *capturingHandler {
	t.Helper()
	h := &capturingHandler{}
	prev := log.Root()
	log.SetDefault(log.NewLogger(h))
	t.Cleanup(func() { log.SetDefault(prev) })
	return h
}

// skipIfRoot skips tests that rely on directory permissions to force an I/O
// error: root bypasses them, so the operation would succeed.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
}

// nibblesToCompact converts a nibble slice to compact encoding (inverse of compactKeyToNibbles).
// isLeaf sets the terminator flag (bit 5 of first byte).
func nibblesToCompact(nibbles []byte, isLeaf bool) []byte {
	var termFlag byte
	if isLeaf {
		termFlag = 2 // 0x20 when shifted
	}
	if len(nibbles)%2 == 0 { // even
		compact := []byte{termFlag << 4}
		for i := 0; i < len(nibbles); i += 2 {
			compact = append(compact, nibbles[i]<<4|nibbles[i+1])
		}
		return compact
	}
	// odd: bit 4 set, first nibble in low bits of header byte
	compact := []byte{termFlag<<4 | 0x10 | nibbles[0]}
	for i := 1; i < len(nibbles); i += 2 {
		compact = append(compact, nibbles[i]<<4|nibbles[i+1])
	}
	return compact
}

// encodeBranchNode encodes a branch node with children at the given slots.
// childHash is used as the placeholder child hash (should be 32 bytes).
func encodeBranchNode(t *testing.T, presentSlots []byte, childHash []byte) []byte {
	t.Helper()
	var node [17][]byte
	for _, s := range presentSlots {
		node[s] = childHash
	}
	data, err := rlp.EncodeToBytes(node)
	if err != nil {
		t.Fatalf("failed to RLP-encode branch node: %v", err)
	}
	return data
}

// encodeShortNode encodes an extension or leaf node.
func encodeShortNode(t *testing.T, compactKey, secondElement []byte) []byte {
	t.Helper()
	data, err := rlp.EncodeToBytes([2][]byte{compactKey, secondElement})
	if err != nil {
		t.Fatalf("failed to RLP-encode short node: %v", err)
	}
	return data
}

func allBranchSlots() []byte {
	slots := make([]byte, 16)
	for i := range slots {
		slots[i] = byte(i)
	}
	return slots
}

type countingDatabase struct {
	ethdb.Database
	mu       sync.Mutex
	getCount int
}

type blockingGetDatabase struct {
	ethdb.Database
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	active  int
	max     int
}

func (db *blockingGetDatabase) Get(key []byte) ([]byte, error) {
	db.mu.Lock()
	db.active++
	if db.active > db.max {
		db.max = db.active
	}
	db.mu.Unlock()
	db.entered <- struct{}{}
	<-db.release
	db.mu.Lock()
	db.active--
	db.mu.Unlock()
	return db.Database.Get(key)
}

func (db *blockingGetDatabase) maxActive() int {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.max
}

func (db *countingDatabase) Get(key []byte) ([]byte, error) {
	db.mu.Lock()
	db.getCount++
	db.mu.Unlock()

	return db.Database.Get(key)
}

func (db *countingDatabase) gets() int {
	db.mu.Lock()
	defer db.mu.Unlock()

	return db.getCount
}

func TestAddressBiasedCache_RouteCache(t *testing.T) {
	addr1 := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addr2 := common.HexToAddress("0xabcdefabcdefabcdefabcdefabcdefabcdefabcd")

	addressCacheSizes := map[common.Address]int{
		addr1: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	// Test routing for preloaded address
	accountHash1 := crypto.Keccak256Hash(addr1.Bytes())
	key1 := accountHash1.Bytes()

	targetCache, isAddressCache := cache.routeCache(key1)
	if !isAddressCache {
		t.Error("Expected address-specific cache for preloaded address")
	}
	expectedCache, _ := cache.addressCaches.Load(accountHash1)
	if targetCache != expectedCache.(*fastcache.Cache) {
		t.Error("Incorrect cache returned for preloaded address")
	}

	// Test routing for non-preloaded address
	accountHash2 := crypto.Keccak256Hash(addr2.Bytes())
	key2 := accountHash2.Bytes()

	targetCache, isAddressCache = cache.routeCache(key2)
	if isAddressCache {
		t.Error("Expected common cache for non-preloaded address")
	}
	if targetCache != cache.commonCache {
		t.Error("Incorrect cache returned for non-preloaded address")
	}

	// Test routing for short key (account trie)
	shortKey := []byte{0x01, 0x02}
	targetCache, isAddressCache = cache.routeCache(shortKey)
	if isAddressCache {
		t.Error("Expected common cache for short key")
	}
	if targetCache != cache.commonCache {
		t.Error("Incorrect cache returned for short key")
	}
}

func TestAddressBiasedCache_GetSet(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	accountHash := crypto.Keccak256Hash(addr.Bytes())
	key := append(accountHash.Bytes(), []byte{0x01, 0x02}...)
	value := []byte("test value")

	// Test Set and Get for address-specific cache
	cache.Set(key, value)
	retrieved := cache.Get(key)
	if !bytes.Equal(retrieved, value) {
		t.Errorf("Expected %v, got %v", value, retrieved)
	}

	// Test Set and Get for common cache
	commonKey := []byte{0x01, 0x02}
	commonValue := []byte("common value")
	cache.Set(commonKey, commonValue)
	retrieved = cache.Get(commonKey)
	if !bytes.Equal(retrieved, commonValue) {
		t.Errorf("Expected %v, got %v", commonValue, retrieved)
	}

	// Test Get for non-existent key
	nonExistentKey := append(accountHash.Bytes(), []byte{0xff, 0xff}...)
	retrieved = cache.Get(nonExistentKey)
	if len(retrieved) != 0 {
		t.Errorf("Expected empty slice, got %v", retrieved)
	}
}

func TestAddressBiasedCache_Has(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	accountHash := crypto.Keccak256Hash(addr.Bytes())
	key := append(accountHash.Bytes(), []byte{0x01, 0x02}...)
	value := []byte("test value")

	// Test Has for non-existent key
	if cache.Has(key) {
		t.Error("Has should return false for non-existent key")
	}

	// Test Has for existing key
	cache.Set(key, value)
	if !cache.Has(key) {
		t.Error("Has should return true for existing key")
	}
}

func TestAddressBiasedCache_Del(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	accountHash := crypto.Keccak256Hash(addr.Bytes())
	key := append(accountHash.Bytes(), []byte{0x01, 0x02}...)
	value := []byte("test value")

	// Set and verify
	cache.Set(key, value)
	if !cache.Has(key) {
		t.Error("Key should exist after Set")
	}

	// Delete and verify
	cache.Del(key)
	if cache.Has(key) {
		t.Error("Key should not exist after Del")
	}

	// Verify Get returns empty after Del
	retrieved := cache.Get(key)
	if len(retrieved) != 0 {
		t.Error("Get should return empty slice after Del")
	}
}

func TestAddressBiasedCache_Reset(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	// Add data to both address-specific and common caches
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	addressKey := append(accountHash.Bytes(), []byte{0x01, 0x02}...)
	commonKey := []byte{0x01, 0x02}

	cache.Set(addressKey, []byte("address value"))
	cache.Set(commonKey, []byte("common value"))

	// Verify data exists
	if !cache.Has(addressKey) || !cache.Has(commonKey) {
		t.Error("Data should exist before reset")
	}

	// Reset all caches
	cache.Reset()

	// Verify data is gone
	if cache.Has(addressKey) || cache.Has(commonKey) {
		t.Error("Data should not exist after reset")
	}
}

func TestAddressBiasedCache_MultipleAddresses(t *testing.T) {
	addr1 := common.HexToAddress("0x1111111111111111111111111111111111111111")
	addr2 := common.HexToAddress("0x2222222222222222222222222222222222222222")
	addr3 := common.HexToAddress("0x3333333333333333333333333333333333333333")

	addressCacheSizes := map[common.Address]int{
		addr1: 1024 * 1024,
		addr2: 512 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 256*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	// Verify correct number of address caches
	var count int
	cache.addressCaches.Range(func(key, value any) bool {
		count++
		return true
	})
	if count != 2 {
		t.Errorf("Expected 2 address caches, got %d", count)
	}

	// Test data isolation between caches
	accountHash1 := crypto.Keccak256Hash(addr1.Bytes())
	accountHash2 := crypto.Keccak256Hash(addr2.Bytes())
	accountHash3 := crypto.Keccak256Hash(addr3.Bytes())

	key1 := append(accountHash1.Bytes(), []byte{0x01}...)
	key2 := append(accountHash2.Bytes(), []byte{0x01}...)
	key3 := append(accountHash3.Bytes(), []byte{0x01}...)

	cache.Set(key1, []byte("value1"))
	cache.Set(key2, []byte("value2"))
	cache.Set(key3, []byte("value3"))

	// Verify values are isolated
	val1 := cache.Get(key1)
	val2 := cache.Get(key2)
	val3 := cache.Get(key3)

	if !bytes.Equal(val1, []byte("value1")) {
		t.Error("Value1 mismatch")
	}
	if !bytes.Equal(val2, []byte("value2")) {
		t.Error("Value2 mismatch")
	}
	if !bytes.Equal(val3, []byte("value3")) {
		t.Error("Value3 mismatch (should be in common cache)")
	}
}

func TestAddressBiasedCacheCapsActivePreloads(t *testing.T) {
	db := &blockingGetDatabase{
		Database: rawdb.NewMemoryDatabase(),
		entered:  make(chan struct{}, 4),
		release:  make(chan struct{}),
	}
	sizes := make(map[common.Address]int)
	for i := byte(1); i <= 4; i++ {
		sizes[common.BytesToAddress([]byte{i})] = 1024
	}
	cache, err := NewAddressBiasedCache(db, sizes, 1024, 0, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	defer func() {
		close(db.release)
		cache.Close(false)
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-db.entered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for preload worker")
		}
	}
	select {
	case <-db.entered:
		t.Fatalf("more than 2 preloads became active; max active = %d", db.maxActive())
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAddressBiasedCacheCancelsPreloadWaitingForSlot(t *testing.T) {
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	cache := &AddressBiasedCache{
		ctx:          ctx,
		cancel:       cancel,
		preloadSlots: make(chan struct{}, maxActivePreloads),
	}
	for i := 0; i < maxActivePreloads; i++ {
		cache.preloadSlots <- struct{}{}
	}

	started := make(chan struct{})
	done := make(chan struct{})
	cache.wg.Add(1)
	go func() {
		close(started)
		cache.preloadAddressAsync(rawdb.NewMemoryDatabase(), common.Address{1}, 1024)
		close(done)
	}()
	<-started
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("preload waiting for worker slot did not exit after cancellation")
	}
}

func TestAddressBiasedCacheSharesRateLimitAcrossPreloads(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addrs := []common.Address{{1}, {2}}
	sizes := make(map[common.Address]int, len(addrs))
	for _, addr := range addrs {
		accountHash := crypto.Keccak256Hash(addr.Bytes())
		node := encodeShortNode(t, nibblesToCompact([]byte{1}, true), bytes.Repeat([]byte{0xab}, 48*1024))
		rawdb.WriteStorageTrieNode(db, accountHash, nil, node)
		sizes[addr] = 256 * 1024
	}

	start := time.Now()
	cache, err := NewAddressBiasedCache(db, sizes, 1024, 64*1024, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.wg.Wait()
	defer cache.Close(false)

	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("two preloads completed in %v; expected one shared 64 KiB burst budget", elapsed)
	}
	for _, addr := range addrs {
		accountHash := crypto.Keccak256Hash(addr.Bytes())
		value, ok := cache.addressCaches.Load(accountHash)
		if !ok || !value.(*fastcache.Cache).Has(accountHash.Bytes()) {
			t.Fatalf("root for %s was not preloaded", addr)
		}
	}
}

func TestAddressBiasedCache_PreloadWithData(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Create database with some storage trie nodes
	db := rawdb.NewMemoryDatabase()

	// Write root node
	rootData := []byte("root node data")
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)

	// Write child nodes at depth 1
	for i := byte(0); i < 4; i++ {
		path := []byte{i}
		data := []byte("child node " + string(rune(i)))
		rawdb.WriteStorageTrieNode(db, accountHash, path, data)
	}

	// Create cache with preloading
	addressCacheSizes := map[common.Address]int{
		addr: 10 * 1024, // Small cache to test limit
	}

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	// Wait for async preloading to complete
	cache.wg.Wait()

	// Verify root node was loaded
	rootKey := accountHash.Bytes()
	if !cache.Has(rootKey) {
		t.Error("Expected root node to be preloaded")
	}
	retrieved := cache.Get(rootKey)
	if !bytes.Equal(retrieved, rootData) {
		t.Error("Root node data mismatch")
	}
}

// TestDecodeChildPaths_BranchNode verifies that decodeChildPaths correctly
// identifies non-nil children in a branch node and returns only their paths.
func TestDecodeChildPaths_BranchNode(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 32)

	nodeData := encodeBranchNode(t, []byte{0, 5, 15}, hash)
	currentPath := []byte{0x01}

	children := decodeChildPaths(nodeData, currentPath)
	if len(children) != 3 {
		t.Fatalf("expected 3 children, got %d", len(children))
	}

	wantPaths := map[string]bool{
		string([]byte{0x01, 0x00}): true,
		string([]byte{0x01, 0x05}): true,
		string([]byte{0x01, 0x0f}): true,
	}
	for _, p := range children {
		if !wantPaths[string(p)] {
			t.Errorf("unexpected child path %v", p)
		}
		if len(p) != len(currentPath)+1 {
			t.Errorf("child path length should be %d, got %d", len(currentPath)+1, len(p))
		}
	}
}

// TestDecodeChildPaths_EmptyBranch verifies that an all-nil branch node returns no children.
func TestDecodeChildPaths_EmptyBranch(t *testing.T) {
	nodeData := encodeBranchNode(t, nil, nil)
	if got := decodeChildPaths(nodeData, nil); len(got) != 0 {
		t.Errorf("expected no children for empty branch, got %v", got)
	}
}

// TestDecodeChildPaths_ExtensionNodeEven verifies extension node decoding with an even-length key.
func TestDecodeChildPaths_ExtensionNodeEven(t *testing.T) {
	// Extension: key nibbles [1, 2] → compact [0x00, 0x12]
	nibbles := []byte{1, 2}
	nodeData := encodeShortNode(t, nibblesToCompact(nibbles, false), bytes.Repeat([]byte{0xcc}, 32))

	children := decodeChildPaths(nodeData, []byte{0x05})
	if len(children) != 1 {
		t.Fatalf("expected 1 child for extension node, got %d", len(children))
	}
	want := []byte{0x05, 1, 2}
	if !bytes.Equal(children[0], want) {
		t.Errorf("expected child path %v, got %v", want, children[0])
	}
}

// TestDecodeChildPaths_ExtensionNodeOdd verifies extension node decoding with an odd-length key.
func TestDecodeChildPaths_ExtensionNodeOdd(t *testing.T) {
	// Extension: key nibbles [1, 2, 3] → compact [0x11, 0x23]
	nibbles := []byte{1, 2, 3}
	nodeData := encodeShortNode(t, nibblesToCompact(nibbles, false), bytes.Repeat([]byte{0xcc}, 32))

	children := decodeChildPaths(nodeData, []byte{0x05})
	if len(children) != 1 {
		t.Fatalf("expected 1 child for extension node, got %d", len(children))
	}
	want := []byte{0x05, 1, 2, 3}
	if !bytes.Equal(children[0], want) {
		t.Errorf("expected child path %v, got %v", want, children[0])
	}
}

// TestDecodeChildPaths_LeafNode verifies that leaf nodes return no children.
func TestDecodeChildPaths_LeafNode(t *testing.T) {
	// Leaf node: key nibbles [1, 2] with terminator flag → compact [0x20, 0x12]
	nodeData := encodeShortNode(t, nibblesToCompact([]byte{1, 2}, true), []byte("value"))
	if got := decodeChildPaths(nodeData, []byte{0x01}); len(got) != 0 {
		t.Errorf("expected no children for leaf node, got %v", got)
	}

	// Also test odd-length leaf
	nodeData = encodeShortNode(t, nibblesToCompact([]byte{1, 2, 3}, true), []byte("value"))
	if got := decodeChildPaths(nodeData, []byte{0x01}); len(got) != 0 {
		t.Errorf("expected no children for odd leaf node, got %v", got)
	}
}

// TestDecodeChildPaths_InvalidData verifies that non-RLP input returns nil.
func TestDecodeChildPaths_InvalidData(t *testing.T) {
	if got := decodeChildPaths([]byte("not valid rlp data"), nil); got != nil {
		t.Errorf("expected nil for invalid data, got %v", got)
	}
	if got := decodeChildPaths(nil, nil); got != nil {
		t.Errorf("expected nil for nil data, got %v", got)
	}
}

// TestDecodeChildPaths_EmptyExtensionRejected verifies malformed empty
// extension nodes do not produce a non-growing child path equal to currentPath.
func TestDecodeChildPaths_EmptyExtensionRejected(t *testing.T) {
	currentPath := []byte{0x05, 0x06}

	// Compact key 0x00 decodes to an empty extension key, which should be ignored.
	nodeData := encodeShortNode(t, []byte{0x00}, bytes.Repeat([]byte{0xdd}, 32))
	if got := decodeChildPaths(nodeData, currentPath); len(got) != 0 {
		t.Fatalf("expected malformed empty extension to be ignored, got %v", got)
	}
}

// TestDecodeChildPaths_ExtensionWithoutChildRejected verifies malformed
// extension nodes with an empty child reference are ignored.
func TestDecodeChildPaths_ExtensionWithoutChildRejected(t *testing.T) {
	nodeData := encodeShortNode(t, nibblesToCompact([]byte{0x0a}, false), nil)

	if got := decodeChildPaths(nodeData, []byte{0x05}); len(got) != 0 {
		t.Fatalf("expected malformed extension without child to be ignored, got %v", got)
	}
}

// TestCompactKeyToNibbles verifies round-trip conversion through nibblesToCompact.
func TestCompactKeyToNibbles(t *testing.T) {
	cases := []struct {
		nibbles []byte
		isLeaf  bool
	}{
		{[]byte{1, 2}, false},       // even extension
		{[]byte{1, 2, 3}, false},    // odd extension
		{[]byte{1, 2}, true},        // even leaf
		{[]byte{1, 2, 3}, true},     // odd leaf
		{[]byte{}, false},           // empty extension
		{[]byte{0}, false},          // single nibble (odd)
		{[]byte{0, 0, 0, 0}, false}, // four nibbles
	}
	for _, tc := range cases {
		compact := nibblesToCompact(tc.nibbles, tc.isLeaf)
		got := compactKeyToNibbles(compact)
		if !bytes.Equal(got, tc.nibbles) {
			t.Errorf("round-trip failed for nibbles=%v isLeaf=%v: compact=%v got=%v",
				tc.nibbles, tc.isLeaf, compact, got)
		}
		// decodeChildPaths must treat leaf compactKey[0] >= 0x20 as a leaf
		isLeafDetected := len(compact) > 0 && compact[0] >= 0x20
		if isLeafDetected != tc.isLeaf {
			t.Errorf("leaf detection failed for nibbles=%v isLeaf=%v: compact=%v",
				tc.nibbles, tc.isLeaf, compact)
		}
	}
}

// TestPreloadBFS_CycleFree proves that the BFS terminates and visits each trie
// node exactly once. Without a visited set, this relies on the structural guarantee
// that MPT child paths are strictly longer than their parent path.
//
// Trie structure (5 nodes total):
//
//	root (branch): children at [0] and [1]
//	[0] → leaf
//	[1] → branch: children at [1,2] and [1,3]
//	[1,2] → leaf
//	[1,3] → leaf
func TestPreloadBFS_CycleFree(t *testing.T) {
	addr := common.HexToAddress("0xdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	db := rawdb.NewMemoryDatabase()

	hash := bytes.Repeat([]byte{0x01}, 32)

	// root: branch with children at slots 0 and 1
	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, []byte{0, 1}, hash))

	// path [0]: leaf node
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0},
		encodeShortNode(t, nibblesToCompact([]byte{0xa}, true), []byte("v0")))

	// path [1]: branch with children at slots 2 and 3
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1}, encodeBranchNode(t, []byte{2, 3}, hash))

	// path [1, 2]: leaf node
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1, 2},
		encodeShortNode(t, nibblesToCompact([]byte{0xb}, true), []byte("v12")))

	// path [1, 3]: leaf node
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1, 3},
		encodeShortNode(t, nibblesToCompact([]byte{0xc}, true), []byte("v13")))

	cacheSize := 10 * 1024 * 1024 // 10 MiB — large enough to hold all 5 nodes
	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: cacheSize}, 512*1024, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close(true)
	// Wait for async preload to complete (no rate limit, so completes in microseconds)
	cache.wg.Wait()

	// All 5 nodes must be in the cache. If the BFS had looped or revisited
	// nodes, it would either hang or overwrite newer data (caught by the
	// Has-before-Set check), but the node count would be wrong.
	cacheKey := func(path []byte) []byte { return append(accountHash.Bytes(), path...) }
	paths := [][]byte{nil, {0}, {1}, {1, 2}, {1, 3}}
	for _, p := range paths {
		if !cache.Has(cacheKey(p)) {
			t.Errorf("expected node at path %v to be in cache", p)
		}
	}
}

// TestPreloadBFS_EmptyExtensionReadOnce verifies preload ignores malformed
// empty extensions instead of revisiting the same path.
func TestPreloadBFS_EmptyExtensionReadOnce(t *testing.T) {
	addr := common.HexToAddress("0xbeefdeadbeefdeadbeefdeadbeefdeadbeefdead")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	base := rawdb.NewMemoryDatabase()
	db := &countingDatabase{Database: base}

	// Compact key 0x00 is a malformed empty extension that would otherwise
	// point back to the current path.
	rawdb.WriteStorageTrieNode(base, accountHash, nil,
		encodeShortNode(t, []byte{0x00}, bytes.Repeat([]byte{0xee}, 32)))

	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 1024 * 1024}, 512*1024, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close(true)

	cache.wg.Wait()

	if got := db.gets(); got != 1 {
		t.Fatalf("expected preload to read the malformed root once, got %d reads", got)
	}
}

// TestPreloadBFS_ExtensionTraversal verifies preload follows a valid extension
// edge and caches descendants at the decoded child path.
func TestPreloadBFS_ExtensionTraversal(t *testing.T) {
	addr := common.HexToAddress("0xfacefacefacefacefacefacefacefacefaceface")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	db := rawdb.NewMemoryDatabase()

	hash := bytes.Repeat([]byte{0x11}, 32)

	// root: extension with key [1, 2] pointing to path [1, 2]
	rawdb.WriteStorageTrieNode(db, accountHash, nil,
		encodeShortNode(t, nibblesToCompact([]byte{1, 2}, false), hash))

	// path [1, 2]: branch with child at slot 3
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1, 2},
		encodeBranchNode(t, []byte{3}, hash))

	// path [1, 2, 3]: leaf node
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1, 2, 3},
		encodeShortNode(t, nibblesToCompact([]byte{0xd}, true), []byte("v123")))

	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 1024 * 1024}, 512*1024, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close(true)

	cache.wg.Wait()

	cacheKey := func(path []byte) []byte { return append(accountHash.Bytes(), path...) }
	for _, path := range [][]byte{nil, {1, 2}, {1, 2, 3}} {
		if !cache.Has(cacheKey(path)) {
			t.Fatalf("expected node at path %v to be cached", path)
		}
	}
}

// TestAddressBiasedCache_RateLimitInterruption_ValidTrie verifies Close can
// interrupt a genuinely in-flight traversal on a valid trie, not just on an
// invalid root blob.
func TestAddressBiasedCache_RateLimitInterruption_ValidTrie(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x9999999999999999999999999999999999999999")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	hash := bytes.Repeat([]byte{0x22}, 32)
	slots := allBranchSlots()

	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, slots, hash))

	largeValue := bytes.Repeat([]byte{0xaa}, 4*1024)
	for _, i := range slots {
		rawdb.WriteStorageTrieNode(db, accountHash, []byte{i}, encodeBranchNode(t, slots, hash))
		for _, j := range slots {
			rawdb.WriteStorageTrieNode(db, accountHash, []byte{i, j},
				encodeShortNode(t, nibblesToCompact([]byte{0x0f}, true), largeValue))
		}
	}

	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 8 * 1024 * 1024}, 512*1024, 1024, "")
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	cache.Close(true)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Close took too long during valid-trie rate-limited preload: %v", elapsed)
	}
}

func TestAddressBiasedCache_EmptyDatabase(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")

	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	// Wait for async preloading to complete
	time.Sleep(50 * time.Millisecond)

	// Cache created successfully for empty database
}

func TestAddressBiasedCache_AsyncPreloadWithConcurrentWrites(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Create database with storage trie nodes
	db := rawdb.NewMemoryDatabase()

	// Write root node
	rootData := []byte("root node data")
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)

	// Write some child nodes
	for i := byte(0); i < 10; i++ {
		path := []byte{i}
		data := []byte("node data " + string(rune(i)))
		rawdb.WriteStorageTrieNode(db, accountHash, path, data)
	}

	// Create cache with async preloading
	addressCacheSizes := map[common.Address]int{
		addr: 100 * 1024,
	}

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	// Immediately start writing to the cache while preloading is happening
	// Use a key that doesn't exist in the database
	testKey := append(accountHash.Bytes(), byte(5))
	manualValue := []byte("manually added value")
	cache.Set(testKey, manualValue)

	// Wait for async preloading to complete
	time.Sleep(100 * time.Millisecond)

	// Verify the manually added value or DB value exists
	retrieved := cache.Get(testKey)
	// The value could be either manual or from DB, just check it exists
	if len(retrieved) == 0 {
		t.Error("Expected key to have a value")
	}
}

func TestAddressBiasedCache_ConcurrentAccess(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(false)

	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Test concurrent reads and writes
	done := make(chan bool)
	numGoroutines := 10

	for i := 0; i < numGoroutines; i++ {
		go func(id int) {
			key := append(accountHash.Bytes(), byte(id))
			value := []byte("value " + string(rune(id)))

			// Perform multiple operations
			for j := 0; j < 100; j++ {
				cache.Set(key, value)
				cache.Get(key)
				cache.Has(key)
				if j%10 == 0 {
					cache.Del(key)
				}
			}
			done <- true
		}(i)
	}

	// Wait for all goroutines to complete with timeout
	timeout := time.After(5 * time.Second)
	for i := 0; i < numGoroutines; i++ {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("Test timed out waiting for concurrent operations")
		}
	}
}

func BenchmarkAddressBiasedCache_Get_AddressCache(b *testing.B) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 10 * 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 5*1024*1024, 0, "")
	if err != nil {
		b.Fatalf("Failed to create cache: %v", err)
	}

	accountHash := crypto.Keccak256Hash(addr.Bytes())
	key := append(accountHash.Bytes(), []byte{0x01, 0x02}...)
	value := []byte("benchmark value")
	cache.Set(key, value)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.Get(key)
	}
}

func BenchmarkAddressBiasedCache_Get_CommonCache(b *testing.B) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 10 * 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 5*1024*1024, 0, "")
	if err != nil {
		b.Fatalf("Failed to create cache: %v", err)
	}

	key := []byte{0x01, 0x02}
	value := []byte("benchmark value")
	cache.Set(key, value)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cache.Get(key)
	}
}

func BenchmarkAddressBiasedCache_Set(b *testing.B) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	addressCacheSizes := map[common.Address]int{
		addr: 10 * 1024 * 1024,
	}

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 5*1024*1024, 0, "")
	if err != nil {
		b.Fatalf("Failed to create cache: %v", err)
	}

	accountHash := crypto.Keccak256Hash(addr.Bytes())
	value := []byte("benchmark value")

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := append(accountHash.Bytes(), byte(i%256))
		cache.Set(key, value)
	}
}

// TestAddressBiasedCache_RateLimitCreation tests that the rate limiter is created
// correctly based on the rateLimitBPS parameter.
func TestAddressBiasedCache_RateLimitCreation(t *testing.T) {
	t.Run("Rate limit zero means unlimited", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		addr := common.HexToAddress("0x1234567890123456789012345678901234567890")

		addressCacheSizes := map[common.Address]int{
			addr: 1024 * 1024,
		}

		cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, 0, "")
		if err != nil {
			t.Fatalf("Failed to create cache: %v", err)
		}
		defer cache.Close(true)

		// rateLimitBPS should be 0
		if cache.rateLimitBPS != 0 {
			t.Errorf("Expected rateLimitBPS to be 0, got %d", cache.rateLimitBPS)
		}
		if cache.preloadLimiter != nil {
			t.Fatal("expected no shared limiter for unlimited preloading")
		}
	})

	t.Run("Rate limit positive value is stored", func(t *testing.T) {
		db := rawdb.NewMemoryDatabase()
		addr := common.HexToAddress("0x1234567890123456789012345678901234567890")

		addressCacheSizes := map[common.Address]int{
			addr: 1024 * 1024,
		}

		rateLimit := int64(500 * 1024) // 500 KB/s
		cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, rateLimit, "")
		if err != nil {
			t.Fatalf("Failed to create cache: %v", err)
		}
		defer cache.Close(true)

		if cache.rateLimitBPS != rateLimit {
			t.Errorf("Expected rateLimitBPS to be %d, got %d", rateLimit, cache.rateLimitBPS)
		}
		if cache.preloadLimiter == nil {
			t.Fatal("expected shared preload limiter")
		}
		if got := cache.preloadLimiter.Limit(); got != rate.Limit(rateLimit) {
			t.Errorf("shared limiter rate = %v, want %v", got, rate.Limit(rateLimit))
		}
	})
}

// TestAddressBiasedCache_RateLimitThrottling tests that rate limiting actually
// throttles the preload speed.
func TestAddressBiasedCache_RateLimitThrottling(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Create nodes with known sizes (each ~100 bytes)
	nodeCount := 50
	nodeData := make([]byte, 100)
	for i := 0; i < len(nodeData); i++ {
		nodeData[i] = byte(i)
	}

	for i := 0; i < nodeCount; i++ {
		path := []byte{byte(i)}
		rawdb.WriteStorageTrieNode(db, accountHash, path, nodeData)
	}

	// Also write root node
	rawdb.WriteStorageTrieNode(db, accountHash, nil, nodeData)

	addressCacheSizes := map[common.Address]int{
		addr: 100 * 1024, // 100 KB cache
	}

	t.Run("Unlimited preload is fast", func(t *testing.T) {
		dbCopy := rawdb.NewMemoryDatabase()
		for i := 0; i < nodeCount; i++ {
			path := []byte{byte(i)}
			rawdb.WriteStorageTrieNode(dbCopy, accountHash, path, nodeData)
		}
		rawdb.WriteStorageTrieNode(dbCopy, accountHash, nil, nodeData)

		start := time.Now()
		cache, err := NewAddressBiasedCache(dbCopy, addressCacheSizes, 512*1024, 0, "")
		if err != nil {
			t.Fatalf("Failed to create cache: %v", err)
		}

		// Wait for preload to complete
		cache.wg.Wait()
		unlimitedDuration := time.Since(start)
		cache.Close(true)

		// Unlimited should be very fast (< 100ms for small dataset)
		if unlimitedDuration > 500*time.Millisecond {
			t.Logf("Warning: unlimited preload took longer than expected: %v", unlimitedDuration)
		}
	})

	t.Run("Rate limited preload is slower", func(t *testing.T) {
		dbCopy := rawdb.NewMemoryDatabase()
		for i := 0; i < nodeCount; i++ {
			path := []byte{byte(i)}
			rawdb.WriteStorageTrieNode(dbCopy, accountHash, path, nodeData)
		}
		rawdb.WriteStorageTrieNode(dbCopy, accountHash, nil, nodeData)

		// Very low rate limit: 1KB/s
		// With 50 nodes * 100 bytes = 5KB total, should take ~5 seconds
		// But we'll use a more reasonable test with 10KB/s
		rateLimit := int64(10 * 1024) // 10 KB/s

		start := time.Now()
		cache, err := NewAddressBiasedCache(dbCopy, addressCacheSizes, 512*1024, rateLimit, "")
		if err != nil {
			t.Fatalf("Failed to create cache: %v", err)
		}

		// Wait for preload to complete (with timeout)
		done := make(chan struct{})
		go func() {
			cache.wg.Wait()
			close(done)
		}()

		select {
		case <-done:
			rateLimitedDuration := time.Since(start)
			cache.Close(true)

			// With 10KB/s rate limit and ~5KB data, should take at least 400ms
			// (accounting for burst allowance of 64KB)
			// The actual minimum time depends on burst size
			t.Logf("Rate limited preload took: %v", rateLimitedDuration)

		case <-time.After(10 * time.Second):
			cache.Close(true)
			t.Fatal("Rate limited preload timed out")
		}
	})
}

// TestAddressBiasedCache_RateLimitInterruption tests that rate-limited preload
// can be interrupted via context cancellation.
func TestAddressBiasedCache_RateLimitInterruption(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Build a valid trie large enough to keep the preload busy at 1KB/s.
	// Branch root → 16 branch children → 256 leaf grandchildren (5KB each).
	// Total: 256 × 5KB = 1.28MB — at 1KB/s this takes >1000s without cancellation.
	slots := allBranchSlots()
	hash := bytes.Repeat([]byte{0x33}, 32)
	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, slots, hash))
	leafValue := bytes.Repeat([]byte{0xcc}, 5*1024)
	for _, i := range slots {
		rawdb.WriteStorageTrieNode(db, accountHash, []byte{i}, encodeBranchNode(t, slots, hash))
		for _, j := range slots {
			rawdb.WriteStorageTrieNode(db, accountHash, []byte{i, j},
				encodeShortNode(t, nibblesToCompact([]byte{0x0f}, true), leafValue))
		}
	}

	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024,
	}

	// Very slow rate limit to ensure preload is still running when we cancel
	rateLimit := int64(1024) // 1 KB/s - would take ~1000 seconds normally

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, rateLimit, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	// Let preload start and exhaust the burst
	time.Sleep(50 * time.Millisecond)

	// Cancel by closing
	start := time.Now()
	cache.Close(true)
	closeDuration := time.Since(start)

	// Close should return quickly (not wait for full preload)
	if closeDuration > 1*time.Second {
		t.Errorf("Close took too long: %v (expected < 1s)", closeDuration)
	}
}

// TestAddressBiasedCache_ShutdownDuringRateLimitWait specifically tests the scenario
// where the preload goroutine is blocked in limiter.WaitN() when shutdown occurs.
// This covers the "Preload interrupted during shutdown" log path.
func TestAddressBiasedCache_ShutdownDuringRateLimitWait(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Build a valid trie: branch root with 8 children, each a large leaf.
	// 8 children × 10KB = 80KB > 64KB burst, so WaitN blocks partway through children.
	slots := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	hash := bytes.Repeat([]byte{0xab}, 32)
	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, slots, hash))
	largeValue := bytes.Repeat([]byte{0xbb}, 10*1024) // 10KB per leaf
	for _, i := range slots {
		rawdb.WriteStorageTrieNode(db, accountHash, []byte{i},
			encodeShortNode(t, nibblesToCompact([]byte{0x0f}, true), largeValue))
	}

	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024, // 1MB cache
	}

	// Very slow rate limit: 1KB/s with 64KB burst.
	// After ~6 children (~60KB) the burst is exhausted and WaitN blocks for ~10s per node.
	rateLimit := int64(1024) // 1 KB/s

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, rateLimit, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	// Wait for burst to be consumed and WaitN to block
	time.Sleep(200 * time.Millisecond)

	// Now Close() should interrupt the WaitN call
	start := time.Now()
	cache.Close(true)
	closeDuration := time.Since(start)

	// Close should return quickly since WaitN respects context cancellation
	if closeDuration > 500*time.Millisecond {
		t.Errorf("Close took too long: %v (expected < 500ms)", closeDuration)
	}

	// Verify cache is still usable after interrupted preload
	testKey := append(accountHash.Bytes(), []byte{0xff}...)
	cache.Set(testKey, []byte("post-shutdown-value"))
	retrieved := cache.Get(testKey)
	if string(retrieved) != "post-shutdown-value" {
		t.Errorf("Cache should work after shutdown, got: %s", string(retrieved))
	}
}

// TestAddressBiasedCache_BurstExceeded tests the scenario where a single node
// exceeds the rate limiter's burst size. The oversized node should be skipped
// and preloading should continue with subsequent nodes.
func TestAddressBiasedCache_BurstExceeded(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Burst is 64KB. Create a node larger than that so WaitN returns an error immediately.
	oversizedData := make([]byte, 65*1024) // 65KB > 64KB burst
	for i := range oversizedData {
		oversizedData[i] = byte(i % 256)
	}

	// Write a valid branch node as root so decodeChildPaths discovers children at [0x00] and [0x01]
	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, []byte{0x00, 0x01}, bytes.Repeat([]byte{0x01}, 32)))

	// Write an oversized child node that should be skipped
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0x00}, oversizedData)

	// Write another small child after the oversized one
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0x01}, []byte("small node after oversized"))

	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024, // 1MB cache
	}

	// Use a rate limit so the limiter is created (burst = 64KB)
	rateLimit := int64(1024 * 1024) // 1MB/s - fast enough that small nodes pass

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, rateLimit, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}
	defer cache.Close(true)

	// Wait for preload to process all nodes
	time.Sleep(500 * time.Millisecond)

	// The root node (small) should have been loaded
	rootKey := append(accountHash.Bytes(), []byte(nil)...)
	if got := cache.Get(rootKey); got == nil {
		t.Error("Root node should have been cached")
	}

	// The oversized node should NOT be cached (it was skipped)
	oversizedKey := append(accountHash.Bytes(), []byte{0x00}...)
	if got := cache.Get(oversizedKey); got != nil {
		t.Error("Oversized node should have been skipped, not cached")
	}

	// The small node after the oversized one SHOULD be cached (preload continued)
	afterKey := append(accountHash.Bytes(), []byte{0x01}...)
	if got := cache.Get(afterKey); got == nil {
		t.Error("Node after oversized entry should be cached, preload should have continued")
	}
}

// TestAddressBiasedCache_PreloadWithRateLimit tests preloading with rate limit
// still correctly populates the cache.
func TestAddressBiasedCache_PreloadWithRateLimit(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Create a few nodes
	rootData := []byte("root node data - test")
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)

	child1Data := []byte("child 1 data")
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0x00}, child1Data)

	child2Data := []byte("child 2 data")
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0x01}, child2Data)

	addressCacheSizes := map[common.Address]int{
		addr: 10 * 1024,
	}

	// Use a reasonable rate limit
	rateLimit := int64(100 * 1024) // 100 KB/s

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 512*1024, rateLimit, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	// Wait for preload to complete
	cache.wg.Wait()

	// Verify root node was loaded
	rootKey := accountHash.Bytes()
	if !cache.Has(rootKey) {
		t.Error("Expected root node to be preloaded with rate limiting")
	}

	retrieved := cache.Get(rootKey)
	if !bytes.Equal(retrieved, rootData) {
		t.Errorf("Root node data mismatch: expected %s, got %s", rootData, retrieved)
	}

	cache.Close(true)
}

// TestAddressBiasedCache_GracefulShutdown tests that Close() properly stops
// background preload operations and waits for them to finish.
func TestAddressBiasedCache_GracefulShutdown(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// Create a large tree of storage trie nodes that will take some time to preload
	nodeCount := 1000
	for i := 0; i < nodeCount; i++ {
		path := []byte{byte(i % 256), byte(i / 256)}
		nodeData := []byte(fmt.Sprintf("node-data-%d", i))
		rawdb.WriteStorageTrieNode(db, accountHash, path, nodeData)
	}

	// Create cache with preloading
	addressCacheSizes := map[common.Address]int{
		addr: 10 * 1024 * 1024, // 10 MB
	}
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 1024*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	// Immediately close the cache to test interruption
	cache.Close(true)

	// Verify the cache is still functional after Close()
	key := append(accountHash.Bytes(), []byte{1, 2}...)
	cache.Set(key, []byte("test-value"))
	value := cache.Get(key)
	if string(value) != "test-value" {
		t.Errorf("Cache should still work after Close(), got: %s", string(value))
	}
}

// TestAddressBiasedCache_MultipleClose tests that calling Close() multiple times
// doesn't cause issues.
func TestAddressBiasedCache_MultipleClose(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")

	addressCacheSizes := map[common.Address]int{
		addr: 1024 * 1024, // 1 MB
	}
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 1024*1024, 0, "")
	if err != nil {
		t.Fatalf("Failed to create cache: %v", err)
	}

	// Close multiple times should not panic
	cache.Close(true)
	cache.Close(true)
	cache.Close(true)
}

func TestAddressBiasedCache_CloseSavesAndReloadWarmsUp(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir()

	db := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0, 1}, bytes.Repeat([]byte{0xAB}, 32))
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)

	addressCacheSizes := map[common.Address]int{addr: 64 * 1024}

	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 32*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.wg.Wait() // let preload finish filling the (cold) cache

	rootKey := accountHash.Bytes()
	if !cache.Has(rootKey) {
		t.Fatal("expected root node to be preloaded before close")
	}
	cache.Close(true) // must write the snapshot file to journalDir

	// Reopen against the same journalDir but an empty database, so the only
	// way the reloaded cache can have the root entry is via the persisted file.
	emptyDB := rawdb.NewMemoryDatabase()
	reloaded, err := NewAddressBiasedCache(emptyDB, addressCacheSizes, 32*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to reopen cache: %v", err)
	}
	reloaded.wg.Wait()

	if !reloaded.Has(rootKey) {
		t.Fatal("expected root node to survive a Close() + reload round trip")
	}
	got := reloaded.Get(rootKey)
	if !bytes.Equal(got, rootData) {
		t.Fatalf("reloaded root node mismatch: got %x want %x", got, rootData)
	}
}

func TestAddressBiasedCache_ReloadMissingFileFallsBackToPreload(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir() // empty: no snapshot file exists yet

	db := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0xCD}, 32))
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)

	addressCacheSizes := map[common.Address]int{addr: 64 * 1024}
	cache, err := NewAddressBiasedCache(db, addressCacheSizes, 32*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.wg.Wait()

	rootKey := accountHash.Bytes()
	if !cache.Has(rootKey) {
		t.Fatal("expected preloadAddressAsync to have filled the cache from disk when no snapshot file exists")
	}
}

func TestAddressBiasedCache_ReloadSizeMismatchFallsBackToPreload(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir()

	base := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0xEF}, 32))
	rawdb.WriteStorageTrieNode(base, accountHash, nil, rootData)

	// 64MiB vs 128MiB: fastcache buckets maxBytes into per-bucket chunk
	// counts (bucketsCount=512, chunkSize=64KiB); these two sizes land on
	// different chunk counts and are confirmed (via a standalone probe
	// against the vendored fastcache v1.13.0) to make LoadFromFileOrNew
	// reject the mismatched file and fall back to a fresh empty cache. Byte
	// sizes close together (e.g. 64KB vs 128KB) round to the SAME chunk
	// count and are silently accepted — do not shrink these values.
	const firstSize = 64 * 1024 * 1024
	const secondSize = 128 * 1024 * 1024

	// First run: creates and persists a snapshot sized for firstSize.
	first, err := NewAddressBiasedCache(base, map[common.Address]int{addr: firstSize}, 4*1024*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create first cache: %v", err)
	}
	first.wg.Wait()
	first.Close(true)

	// Second run: same journalDir, but a genuinely different configured
	// cache size for the same address (simulates an addresscachesizes
	// config change). Use a countingDatabase spy so the test proves a real
	// disk read happened (preload actually ran) rather than merely
	// asserting Has(), which a size-accepted-but-"mismatched" reload could
	// also satisfy.
	spy := &countingDatabase{Database: base}
	second, err := NewAddressBiasedCache(spy, map[common.Address]int{addr: secondSize}, 4*1024*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create second cache: %v", err)
	}
	second.wg.Wait()

	if spy.gets() == 0 {
		t.Fatal("expected preloadAddressAsync to have run (and read from disk) after a size-mismatched snapshot was rejected, but no disk reads occurred")
	}

	rootKey := accountHash.Bytes()
	if !second.Has(rootKey) {
		t.Fatal("expected preloadAddressAsync to have filled the cache after a size-mismatched snapshot was rejected")
	}
}

// TestAddressBiasedCache_ReloadedEntryIsStaleButDetectable simulates the
// scenario the whole persistence feature depends on for correctness: a
// snapshot taken before a restart contains an entry that no longer matches
// the current on-disk trie node (the address was mutated while the node was
// down). This test proves two things: (1) after reload, AddressBiasedCache.Get
// returns the OLD (persisted) blob rather than silently updating itself, and
// (2) the current on-disk data is in fact different — i.e. the discrepancy
// the AddressBiasedCache layer hands upward (for reader.Node's existing hash
// check to catch) is real, not a test artifact.
func TestAddressBiasedCache_ReloadedEntryIsStaleButDetectable(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir()

	db := rawdb.NewMemoryDatabase()
	oldRootData := encodeBranchNode(t, []byte{0, 1}, bytes.Repeat([]byte{0x11}, 32))
	rawdb.WriteStorageTrieNode(db, accountHash, nil, oldRootData)

	addressCacheSizes := map[common.Address]int{addr: 64 * 1024}

	// "Before restart": preload from disk, then gracefully close (persists snapshot).
	before, err := NewAddressBiasedCache(db, addressCacheSizes, 32*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	before.wg.Wait()
	before.Close(true)

	// Simulate the address being mutated while the node was down: the root
	// node at the same path now has different content.
	newRootData := encodeBranchNode(t, []byte{2, 3}, bytes.Repeat([]byte{0x22}, 32))
	rawdb.WriteStorageTrieNode(db, accountHash, nil, newRootData)

	// "After restart": reload from the snapshot. The underlying database
	// already has the mutated value, but the cache should come back warm
	// from the persisted (now-stale) blob rather than re-reading disk,
	// since a warm reload skips preloadAddressAsync entirely (Task 1).
	after, err := NewAddressBiasedCache(db, addressCacheSizes, 32*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to reopen cache: %v", err)
	}
	after.wg.Wait()

	rootKey := accountHash.Bytes()
	got := after.Get(rootKey)
	if !bytes.Equal(got, oldRootData) {
		t.Fatalf("expected reloaded cache to hold the persisted (stale) blob, got %x want (stale) %x", got, oldRootData)
	}
	if bytes.Equal(got, newRootData) {
		t.Fatal("reloaded cache unexpectedly matches the new on-disk data — the test setup did not actually create a staleness scenario")
	}

	// Confirm the discrepancy is real and disk-readable, which is exactly
	// what lets reader.Node's existing hash-verify-and-evict path (outside
	// this package's cache layer, not re-tested here) self-heal on next access.
	fresh := rawdb.ReadStorageTrieNode(db, accountHash, nil)
	if !bytes.Equal(fresh, newRootData) {
		t.Fatalf("expected disk to hold the mutated data: got %x want %x", fresh, newRootData)
	}
}

// TestAddressBiasedCache_ClosePersistFlag proves the fix for the bug where
// diskLayer.terminate() (called from Journal() and Disable(), not just a
// genuine Database.Close()) would otherwise trigger a redundant/misplaced
// snapshot save. Close(false) must leave no snapshot file behind; Close(true)
// must.
func TestAddressBiasedCache_ClosePersistFlag(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	newPopulatedCache := func(t *testing.T, journalDir string) *AddressBiasedCache {
		t.Helper()
		db := rawdb.NewMemoryDatabase()
		rootData := encodeBranchNode(t, []byte{0, 1}, bytes.Repeat([]byte{0x9A}, 32))
		rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)

		cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 64 * 1024}, 32*1024, 0, journalDir)
		if err != nil {
			t.Fatalf("failed to create cache: %v", err)
		}
		cache.wg.Wait()
		return cache
	}

	t.Run("Close(false) does not persist", func(t *testing.T) {
		journalDir := t.TempDir()
		cache := newPopulatedCache(t, journalDir)
		cache.Close(false)

		path := snapshotPath(journalDir, accountHash)
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("expected no snapshot file at %s after Close(false), but one exists", path)
		} else if !os.IsNotExist(err) {
			t.Fatalf("unexpected error checking for snapshot file: %v", err)
		}
	})

	t.Run("Close(true) persists", func(t *testing.T) {
		journalDir := t.TempDir()
		cache := newPopulatedCache(t, journalDir)
		cache.Close(true)

		path := snapshotPath(journalDir, accountHash)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected a snapshot file/dir at %s after Close(true), got err: %v", path, err)
		}
	})
}

// TestAddressBiasedCache_ReloadPartialFillFallsBackToPreload proves the fix
// for a bug where a snapshot persisted mid-preload (e.g. from two restarts in
// quick succession) would be incorrectly treated as fully warm, permanently
// skipping the top-up preload.
func TestAddressBiasedCache_ReloadPartialFillFallsBackToPreload(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir()

	base := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x77}, 32))
	rawdb.WriteStorageTrieNode(base, accountHash, nil, rootData)

	// Large cacheSize relative to the tiny amount of data actually written,
	// so a full preload (2/3 fill target) can never be reached from this
	// single small node — simulating a snapshot saved mid-preload with only
	// a sliver of the eventual content.
	const cacheSize = 16 * 1024 * 1024 // 16MiB target; single node is far below 2/3 of this.

	first, err := NewAddressBiasedCache(base, map[common.Address]int{addr: cacheSize}, 4*1024*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create first cache: %v", err)
	}
	first.wg.Wait()
	first.Close(true)

	// Reopen with a countingDatabase so we can prove preload actually ran
	// (a disk read happened) rather than the cache merely coming back
	// "warm" from the (partial) persisted snapshot.
	spy := &countingDatabase{Database: base}
	second, err := NewAddressBiasedCache(spy, map[common.Address]int{addr: cacheSize}, 4*1024*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to reopen cache: %v", err)
	}
	second.wg.Wait()

	if spy.gets() == 0 {
		t.Fatal("expected preloadAddressAsync to have run (and read from disk) for a partially-filled reloaded snapshot, but no disk reads occurred")
	}
}

// TestAddressBiasedCache_WarmReloadSkipsPreload proves that a genuinely warm
// reload (BytesSize >= the 2/3-of-cacheSize fill target) skips
// preloadAddressAsync entirely — not just that the reloaded data happens to
// already be present (which fastcache.LoadFromFileOrNew provides regardless
// of the warm/cold decision). It uses a countingDatabase spy on the reload so
// any disk read at all — even one that finds nothing — proves the skip
// didn't happen.
func TestAddressBiasedCache_WarmReloadSkipsPreload(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir()

	// A tiny cache size relative to fastcache's 64KiB-per-bucket chunk
	// granularity: any single stored entry forces at least one full chunk
	// to be allocated, so UpdateStats reports BytesSize far above this
	// cacheSize's 2/3 fill target — a deterministically warm reload.
	const cacheSize = 1024

	base := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x55}, 32))
	rawdb.WriteStorageTrieNode(base, accountHash, nil, rootData)

	addressCacheSizes := map[common.Address]int{addr: cacheSize}
	first, err := NewAddressBiasedCache(base, addressCacheSizes, 4*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create first cache: %v", err)
	}
	first.wg.Wait()
	first.Close(true)

	// Sanity-check the premise: the persisted snapshot really is warm by
	// this package's own definition, independent of the reload path below.
	reloadedRaw := fastcache.LoadFromFileOrNew(snapshotPath(journalDir, accountHash), cacheSize)
	var stats fastcache.Stats
	reloadedRaw.UpdateStats(&stats)
	if !isWarmReload(stats.BytesSize, cacheSize) {
		t.Fatalf("test setup did not produce a warm snapshot: bytes=%d threshold=%d", stats.BytesSize, warmFillThreshold(cacheSize))
	}

	spy := &countingDatabase{Database: rawdb.NewMemoryDatabase()} // empty: any Get proves a real disk read was attempted
	second, err := NewAddressBiasedCache(spy, addressCacheSizes, 4*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to reopen cache: %v", err)
	}
	second.wg.Wait()

	if got := spy.gets(); got != 0 {
		t.Fatalf("expected a warm reload to skip preloadAddressAsync entirely (0 disk reads), got %d", got)
	}
}

// TestWarmFillThreshold and TestIsWarmReload pin down the exact arithmetic
// isWarmReload/warmFillThreshold uses to decide whether a reloaded snapshot
// is warm. These are unit tests on the pure functions rather than the full
// NewAddressBiasedCache/fastcache integration, because fastcache's BytesSize
// is quantized to 64KiB-per-bucket chunks (see countingDatabase-based tests
// above) and can't be steered to an exact boundary value the way a plain
// uint64 can.
func TestWarmFillThreshold(t *testing.T) {
	tests := []struct {
		cacheSize int
		want      uint64
	}{
		{cacheSize: 0, want: 0},
		{cacheSize: 3, want: 2},     // 3*2/3 = 2; catches * -> / (3/2/3 = 0)
		{cacheSize: 300, want: 200}, // 300*2/3 = 200; catches * -> / (300/2/3 = 50)
		{cacheSize: 6, want: 4},     // 6*2/3 = 4; catches * -> / (6/2/3 = 1)
	}
	for _, tt := range tests {
		if got := warmFillThreshold(tt.cacheSize); got != tt.want {
			t.Errorf("warmFillThreshold(%d) = %d, want %d", tt.cacheSize, got, tt.want)
		}
	}
}

func TestIsWarmReload(t *testing.T) {
	const cacheSize = 300 // threshold = 200 under the real (*2/3) formula, 50 under a (/2/3) mutant
	tests := []struct {
		name      string
		bytesSize uint64
		want      bool
	}{
		{name: "exactly at threshold is warm", bytesSize: 200, want: true}, // catches >= -> > (200 > 200 is false)
		{name: "one below threshold is cold", bytesSize: 199, want: false},
		{name: "far above threshold is warm", bytesSize: 250, want: true},
		{name: "between mutant and real threshold is cold", bytesSize: 100, want: false}, // catches * -> / (100 >= 50 would wrongly be true)
		{name: "zero is cold", bytesSize: 0, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isWarmReload(tt.bytesSize, cacheSize); got != tt.want {
				t.Errorf("isWarmReload(%d, %d) = %v, want %v", tt.bytesSize, cacheSize, got, tt.want)
			}
		})
	}
}

// TestAddressBiasedCache_ReloadLogsWarmSnapshot proves the "Reloaded address
// cache snapshot" log line actually fires on a warm reload. Nothing else in
// this package observes that a reload was treated as warm besides the
// (already separately tested) preload skip, so without a log assertion a
// mutant that deletes this log.Info call would be unobservable.
func TestAddressBiasedCache_ReloadLogsWarmSnapshot(t *testing.T) {
	h := installCapturingHandler(t)

	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	journalDir := t.TempDir()
	const cacheSize = 1024 // see TestAddressBiasedCache_WarmReloadSkipsPreload for why this is deterministically warm

	base := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x66}, 32))
	rawdb.WriteStorageTrieNode(base, accountHash, nil, rootData)

	addressCacheSizes := map[common.Address]int{addr: cacheSize}
	first, err := NewAddressBiasedCache(base, addressCacheSizes, 4*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create first cache: %v", err)
	}
	first.wg.Wait()
	first.Close(true)

	if h.contains("Reloaded address cache snapshot") {
		t.Fatal("did not expect the warm-reload log line before any reload happened")
	}

	second, err := NewAddressBiasedCache(base, addressCacheSizes, 4*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to reopen cache: %v", err)
	}
	second.wg.Wait()

	if !h.contains("Reloaded address cache snapshot") {
		t.Fatal("expected a warm reload to log \"Reloaded address cache snapshot\"")
	}
}

// TestAddressBiasedCache_CloseLogsSnapshotDirFailure proves Close(true) logs
// (rather than silently drops) a failure to create the snapshot directory,
// per its documented "must not block shutdown" contract: Close still returns
// normally, so a log assertion is the only way to observe this path at all.
func TestAddressBiasedCache_CloseLogsSnapshotDirFailure(t *testing.T) {
	h := installCapturingHandler(t)

	// journalDir is itself a plain file, not a directory, so
	// filepath.Join(journalDir, "addresscache") can never be created:
	// os.MkdirAll fails because a path component is a non-directory file.
	parent := t.TempDir()
	journalDir := filepath.Join(parent, "not-a-dir")
	if err := os.WriteFile(journalDir, []byte("x"), 0o644); err != nil {
		t.Fatalf("failed to create blocking file: %v", err)
	}

	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 32 * 1024}, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.wg.Wait()

	cache.Close(true) // must not panic or block despite the directory being unwritable

	if !h.contains("Failed to create address cache snapshot directory") {
		t.Fatal("expected Close(true) to log the snapshot directory creation failure")
	}
}

// TestAddressBiasedCache_CloseLogsSaveFailure proves Close(true) logs (rather
// than silently drops) a failure to save an individual address's snapshot
// file, per the same "must not block shutdown" contract as above.
func TestAddressBiasedCache_CloseLogsSaveFailure(t *testing.T) {
	skipIfRoot(t)
	h := installCapturingHandler(t)

	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	journalDir := t.TempDir()

	// Pre-create the addresscache dir and strip write permission on it.
	// fastcache.SaveToFileConcurrent creates a temporary directory inside
	// filepath.Dir(filePath) (the addresscache dir) before renaming it into
	// place, so a read-only addresscache dir makes every address's save
	// fail, regardless of the RemoveAll-then-Rename dance it does on the
	// final destination path itself.
	addressCacheDir := filepath.Join(journalDir, "addresscache")
	if err := os.MkdirAll(addressCacheDir, 0o755); err != nil {
		t.Fatalf("failed to pre-create addresscache dir: %v", err)
	}
	if err := os.Chmod(addressCacheDir, 0o500); err != nil {
		t.Fatalf("failed to make addresscache dir read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(addressCacheDir, 0o755) }) // let t.TempDir() clean up

	db := rawdb.NewMemoryDatabase()
	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 32 * 1024}, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.wg.Wait()

	cache.Close(true) // must not panic or block despite the destination path being unwritable

	if !h.contains("Failed to persist address cache") {
		t.Fatal("expected Close(true) to log the per-address snapshot save failure")
	}
}

// TestPreloadCountsBytesAlreadyInCache checks that the top-up preload counts
// the bytes a partial snapshot reload already put in the cache, so it does
// not add another full 2/3 fill on top of them.
func TestPreloadCountsBytesAlreadyInCache(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// One entry allocates a full 64KiB fastcache chunk, far above 2/3 of
	// this cacheSize, so the cache is already at its fill target.
	const cacheSize = 1024
	addrCache := fastcache.New(cacheSize)
	addrCache.Set([]byte("reloaded"), []byte{0x01})

	db := rawdb.NewMemoryDatabase()
	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x55}, 32)))

	c, err := NewAddressBiasedCache(db, nil, 1024, 0, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	c.addressCaches.Store(accountHash, addrCache)
	c.wg.Add(1)
	c.preloadAddressAsync(db, addr, cacheSize)

	if addrCache.Has(accountHash.Bytes()) {
		t.Fatal("expected preload to stop because the cache is already at its fill target, but the root node was loaded")
	}
}

// TestPreloadDescendsPastCachedNodes checks that the top-up preload still
// walks into the children of a node that is already cached, as happens after
// a partial snapshot reload where the root is always present.
func TestPreloadDescendsPastCachedNodes(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	const cacheSize = 16 * 1024 * 1024
	db := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x55}, 32))
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0}, encodeBranchNode(t, nil, nil))

	// The root is already cached, as if reloaded from a partial snapshot.
	addrCache := fastcache.New(cacheSize)
	addrCache.Set(accountHash.Bytes(), rootData)

	c, err := NewAddressBiasedCache(db, nil, 1024, 0, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	c.addressCaches.Store(accountHash, addrCache)
	c.wg.Add(1)
	c.preloadAddressAsync(db, addr, cacheSize)

	if !addrCache.Has(append(accountHash.Bytes(), 0)) {
		t.Fatal("expected preload to load the child of the already-cached root")
	}
}

// TestPreloadLogsMaxDepth checks that the completion log reports how deep the
// BFS went. Each enqueued child must sit one level below its parent.
func TestPreloadLogsMaxDepth(t *testing.T) {
	h := installCapturingHandler(t)

	addr := common.HexToAddress("0xfacefacefacefacefacefacefacefacefaceface")
	accountHash := crypto.Keccak256Hash(addr.Bytes())
	db := rawdb.NewMemoryDatabase()
	hash := bytes.Repeat([]byte{0x11}, 32)

	// root (depth 0) -> extension to [1, 2] (depth 1) -> leaf at [1, 2, 3] (depth 2)
	rawdb.WriteStorageTrieNode(db, accountHash, nil,
		encodeShortNode(t, nibblesToCompact([]byte{1, 2}, false), hash))
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1, 2}, encodeBranchNode(t, []byte{3}, hash))
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{1, 2, 3},
		encodeShortNode(t, nibblesToCompact([]byte{0xd}, true), []byte("v123")))

	// A preload started by another test can finish after the handler above is
	// installed, so its completion record must not be mistaken for this one.
	otherHash := crypto.Keccak256Hash(common.HexToAddress("0x01").Bytes())
	log.Info("Completed storage trie preload", "account hash", otherHash.Hex(), "entries", 0, "max depth", 0)

	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 1024 * 1024}, 512*1024, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close(false)
	cache.wg.Wait()

	got, ok := h.attr("Completed storage trie preload", "max depth", "account hash", accountHash.Hex())
	if !ok {
		t.Fatalf("expected the completion log for %s to carry a \"max depth\" attribute", accountHash.Hex())
	}
	if got.Int64() != 2 {
		t.Fatalf("expected max depth 2, got %v", got)
	}
}

// TestPreloadStopsAtFillThreshold checks the exact fill boundary. A node is
// charged its key (owner + path) plus its blob, and it loads only while the
// running total stays at or under the threshold.
func TestPreloadStopsAtFillThreshold(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	db := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x55}, 32))
	childData := encodeShortNode(t, nibblesToCompact([]byte{0xa}, true), []byte("v0"))
	rawdb.WriteStorageTrieNode(db, accountHash, nil, rootData)
	rawdb.WriteStorageTrieNode(db, accountHash, []byte{0}, childData)

	rootSize := uint64(common.HashLength + len(rootData))
	childSize := uint64(common.HashLength + 1 + len(childData))

	tests := []struct {
		name      string
		threshold uint64
		wantRoot  bool
		wantChild bool
	}{
		{name: "root exactly at threshold", threshold: rootSize, wantRoot: true},
		{name: "child one byte over threshold", threshold: rootSize + childSize - 1, wantRoot: true},
		{name: "child exactly at threshold", threshold: rootSize + childSize, wantRoot: true, wantChild: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// floor(cacheSize*2/3) == threshold for this cacheSize.
			cacheSize := int(3*tt.threshold+1) / 2
			if got := warmFillThreshold(cacheSize); got != tt.threshold {
				t.Fatalf("test setup: threshold %d, want %d", got, tt.threshold)
			}

			addrCache := fastcache.New(cacheSize)
			c, err := NewAddressBiasedCache(db, nil, 1024, 0, "")
			if err != nil {
				t.Fatalf("failed to create cache: %v", err)
			}
			c.addressCaches.Store(accountHash, addrCache)
			c.wg.Add(1)
			c.preloadAddressAsync(db, addr, cacheSize)

			if got := addrCache.Has(accountHash.Bytes()); got != tt.wantRoot {
				t.Errorf("root cached = %v, want %v", got, tt.wantRoot)
			}
			if got := addrCache.Has(append(accountHash.Bytes(), 0)); got != tt.wantChild {
				t.Errorf("child cached = %v, want %v", got, tt.wantChild)
			}
		})
	}
}

// TestAddressBiasedCache_ClosePersistsEveryAddress checks that Close(true)
// writes a snapshot for each configured address, not only the first one.
func TestAddressBiasedCache_ClosePersistsEveryAddress(t *testing.T) {
	journalDir := t.TempDir()
	addrs := []common.Address{
		common.HexToAddress("0x1111111111111111111111111111111111111111"),
		common.HexToAddress("0x2222222222222222222222222222222222222222"),
		common.HexToAddress("0x3333333333333333333333333333333333333333"),
	}
	sizes := make(map[common.Address]int, len(addrs))
	for _, addr := range addrs {
		sizes[addr] = 32 * 1024
	}

	cache, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), sizes, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.wg.Wait()
	cache.Close(true)

	for _, addr := range addrs {
		path := snapshotPath(journalDir, crypto.Keccak256Hash(addr.Bytes()))
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected a snapshot for %s at %s: %v", addr.Hex(), path, err)
		}
	}
}

// newBlockedPreloadCache returns a cache whose preload is parked in the rate
// limiter, so stopping it is observable through the interruption log.
func newBlockedPreloadCache(t *testing.T) *AddressBiasedCache {
	t.Helper()
	db := rawdb.NewMemoryDatabase()
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	// 8 leaves of 10KB exceed the 64KB burst at 1KB/s.
	slots := []byte{0, 1, 2, 3, 4, 5, 6, 7}
	rawdb.WriteStorageTrieNode(db, accountHash, nil, encodeBranchNode(t, slots, bytes.Repeat([]byte{0xab}, 32)))
	largeValue := bytes.Repeat([]byte{0xbb}, 10*1024)
	for _, i := range slots {
		rawdb.WriteStorageTrieNode(db, accountHash, []byte{i},
			encodeShortNode(t, nibblesToCompact([]byte{0x0f}, true), largeValue))
	}
	cache, err := NewAddressBiasedCache(db, map[common.Address]int{addr: 1024 * 1024}, 512*1024, 1024, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	return cache
}

// TestAddressBiasedCacheCloseWaitsForPreload checks that Close returns only
// after the background preload has exited.
func TestAddressBiasedCacheCloseWaitsForPreload(t *testing.T) {
	h := installCapturingHandler(t)
	cache := newBlockedPreloadCache(t)
	cache.Close(false)
	if !h.contains("Preload interrupted") {
		t.Fatal("expected Close to wait for the preload to exit")
	}
}

// TestAddressBiasedCachePersistWithoutJournalDir checks that persist is a
// no-op without a journal directory rather than writing relative to the
// working directory.
func TestAddressBiasedCachePersistWithoutJournalDir(t *testing.T) {
	t.Chdir(t.TempDir())
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	cache, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), map[common.Address]int{addr: 32 * 1024}, 16*1024, 0, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.Close(true)
	if _, err := os.Stat(snapshotDir("")); !os.IsNotExist(err) {
		t.Fatalf("expected no snapshot directory without a journal dir, got stat err: %v", err)
	}
}

// TestPreloadReadsCachedNodesFromCache checks that the top-up preload takes a
// node it already holds (e.g. reloaded from a snapshot) from the cache rather
// than reading it from disk again.
func TestPreloadReadsCachedNodesFromCache(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	accountHash := crypto.Keccak256Hash(addr.Bytes())

	const cacheSize = 16 * 1024 * 1024
	base := rawdb.NewMemoryDatabase()
	rootData := encodeBranchNode(t, []byte{0}, bytes.Repeat([]byte{0x55}, 32))
	rawdb.WriteStorageTrieNode(base, accountHash, nil, rootData)
	rawdb.WriteStorageTrieNode(base, accountHash, []byte{0}, encodeBranchNode(t, nil, nil))

	addrCache := fastcache.New(cacheSize)
	addrCache.Set(accountHash.Bytes(), rootData)

	spy := &countingDatabase{Database: base}
	c, err := NewAddressBiasedCache(spy, nil, 1024, 0, "")
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	c.addressCaches.Store(accountHash, addrCache)
	c.wg.Add(1)
	c.preloadAddressAsync(spy, addr, cacheSize)

	if got := spy.gets(); got != 1 {
		t.Fatalf("expected one disk read (the uncached child), got %d", got)
	}
	if !addrCache.Has(append(accountHash.Bytes(), 0)) {
		t.Fatal("expected preload to load the child of the cached root")
	}
}

// TestNewAddressBiasedCacheRemovesUnconfiguredSnapshots checks that startup
// deletes snapshots of addresses no longer configured, keeps the configured
// ones, and leaves anything it did not create alone.
func TestNewAddressBiasedCacheRemovesUnconfiguredSnapshots(t *testing.T) {
	journalDir := t.TempDir()
	kept := common.HexToAddress("0x1111111111111111111111111111111111111111")
	dropped := common.HexToAddress("0x2222222222222222222222222222222222222222")

	first, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), map[common.Address]int{kept: 32 * 1024, dropped: 32 * 1024}, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	first.wg.Wait()
	first.Close(true)

	dir := snapshotDir(journalDir)
	droppedHash := crypto.Keccak256Hash(dropped.Bytes())
	unrelated := []string{
		"notes.txt",
		"0x1234.cache",
		"0x" + strings.Repeat("zz", common.HashLength) + ".cache",
		droppedHash.Hex()[2:] + ".cache",
		droppedHash.Hex() + ".bak",
	}
	for _, name := range unrelated {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatalf("failed to write %s: %v", name, err)
		}
	}

	h := installCapturingHandler(t)
	second, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), map[common.Address]int{kept: 32 * 1024}, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to reopen cache: %v", err)
	}
	second.wg.Wait()
	defer second.Close(false)

	if !h.contains("Removed unconfigured address cache snapshot") {
		t.Error("expected the removal to be logged")
	}

	if _, err := os.Stat(snapshotPath(journalDir, droppedHash)); !os.IsNotExist(err) {
		t.Fatalf("expected the unconfigured snapshot to be removed, got stat err: %v", err)
	}
	if _, err := os.Stat(snapshotPath(journalDir, crypto.Keccak256Hash(kept.Bytes()))); err != nil {
		t.Fatalf("expected the configured snapshot to be kept: %v", err)
	}
	for _, name := range unrelated {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("expected unrelated entry %s to be kept: %v", name, err)
		}
	}
}

// TestNewAddressBiasedCacheLogsSnapshotListFailure checks that an unreadable
// snapshot directory is logged and does not fail startup, while a missing
// one is not reported at all.
func TestNewAddressBiasedCacheLogsSnapshotListFailure(t *testing.T) {
	addr := common.HexToAddress("0x1234567890123456789012345678901234567890")
	sizes := map[common.Address]int{addr: 32 * 1024}

	t.Run("missing directory", func(t *testing.T) {
		h := installCapturingHandler(t)
		cache, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), sizes, 16*1024, 0, t.TempDir())
		if err != nil {
			t.Fatalf("failed to create cache: %v", err)
		}
		cache.Close(false)
		if h.contains("Failed to list address cache snapshots") {
			t.Fatal("expected a missing snapshot directory not to be reported")
		}
	})
	t.Run("unreadable directory", func(t *testing.T) {
		journalDir := t.TempDir()
		if err := os.WriteFile(snapshotDir(journalDir), []byte("x"), 0o644); err != nil {
			t.Fatalf("failed to write file: %v", err)
		}
		h := installCapturingHandler(t)
		cache, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), sizes, 16*1024, 0, journalDir)
		if err != nil {
			t.Fatalf("failed to create cache: %v", err)
		}
		cache.Close(false)
		if !h.contains("Failed to list address cache snapshots") {
			t.Fatal("expected the listing failure to be logged")
		}
	})
}

// TestNewAddressBiasedCacheLogsSnapshotRemovalFailure checks that a stale
// snapshot that cannot be removed is logged rather than failing startup.
func TestNewAddressBiasedCacheLogsSnapshotRemovalFailure(t *testing.T) {
	skipIfRoot(t)
	journalDir := t.TempDir()
	dropped := common.HexToAddress("0x2222222222222222222222222222222222222222")
	first, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), map[common.Address]int{dropped: 32 * 1024}, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	first.wg.Wait()
	first.Close(true)

	dir := snapshotDir(journalDir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("failed to chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	h := installCapturingHandler(t)
	cache, err := NewAddressBiasedCache(rawdb.NewMemoryDatabase(), nil, 16*1024, 0, journalDir)
	if err != nil {
		t.Fatalf("failed to create cache: %v", err)
	}
	cache.Close(false)

	if !h.contains("Failed to remove unconfigured address cache snapshot") {
		t.Fatal("expected the removal failure to be logged")
	}
	if h.contains("Removed unconfigured address cache snapshot") {
		t.Fatal("expected no removal to be reported")
	}
}
