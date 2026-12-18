package keystore

import (
	"os"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
)

// keyFileRemains reports whether a cached key file for addr is still on disk.
// The cache can lag behind the directory, so it isn't trusted on its own.
func (ks *KeyStore) keyFileRemains(addr common.Address) bool {
	ks.cache.mu.Lock()
	accs := slices.Clone(ks.cache.byAddr[addr])
	ks.cache.mu.Unlock()

	for _, acc := range accs {
		if _, err := os.Stat(acc.URL.Path); err == nil {
			return true
		}
	}

	return false
}

func (ks *KeyStore) publishUnlocked(a accounts.Account, key *Key, timeout time.Duration) error {
	ks.mu.Lock()
	defer ks.mu.Unlock()

	// Delete removes the file before locking the account under ks.mu, so a
	// key whose file is gone must not be published.
	if _, err := os.Stat(a.URL.Path); err != nil {
		zeroKey(key.PrivateKey)
		return err
	}

	u, found := ks.unlocked[a.Address]
	if found {
		if u.abort == nil {
			// The address was unlocked indefinitely, so unlocking
			// it with a timeout would be confusing.
			zeroKey(key.PrivateKey)
			return nil
		}
		// Terminate the expire goroutine and replace it below. The goroutine
		// won't zero the key it was holding, and key is always a fresh
		// decrypt, so zero the old one here.
		close(u.abort)
		zeroKey(u.PrivateKey)
	}

	if timeout > 0 {
		u = &unlocked{Key: key, abort: make(chan struct{})}
		go ks.expire(a.Address, u, timeout)
	} else {
		u = &unlocked{Key: key}
	}

	ks.unlocked[a.Address] = u

	return nil
}
