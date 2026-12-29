package types

import (
	"bytes"
	"encoding/json"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/stretchr/testify/require"
)

func authorityTransaction(t *testing.T) (*Transaction, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	auth, err := SignSetCode(key, SetCodeAuthorization{Nonce: 1})
	require.NoError(t, err)
	return NewTx(&SetCodeTx{AuthList: []SetCodeAuthorization{auth, auth, {V: 2}}}), crypto.PubkeyToAddress(key.PublicKey)
}

func TestTransactionAuthoritiesCache(t *testing.T) {
	tx, address := authorityTransaction(t)
	want := []common.Address{address}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 20 {
				if got := tx.SetCodeAuthorities(); len(got) != 1 || got[0] != address {
					t.Errorf("authorities = %v, want %v", got, want)
				}
			}
		})
	}
	wg.Wait()
	require.Zero(t, testing.AllocsPerRun(10, func() {
		for got := range tx.RangeSetCodeAuthorities {
			if got != address {
				t.Fatal("unexpected cached authority")
			}
		}
	}))
	tx.SetCodeAuthorities()[0] = common.Address{}
	auths := tx.SetCodeAuthorizations()
	auths[0].V = 2
	require.Equal(t, want, tx.SetCodeAuthorities())
	require.NotEqual(t, auths[0], tx.SetCodeAuthorizations()[0])
	require.Nil(t, NewTx(&LegacyTx{}).SetCodeAuthorities())
	empty := NewTx(&SetCodeTx{AuthList: []SetCodeAuthorization{{V: 2}}})
	require.Empty(t, empty.SetCodeAuthorities())
	require.Zero(t, testing.AllocsPerRun(10, func() { empty.SetCodeAuthorities() }))
}

func TestTransactionAuthoritiesDecode(t *testing.T) {
	for _, format := range []string{"binary", "json", "rlp"} {
		t.Run(format, func(t *testing.T) {
			tx, before := authorityTransaction(t)
			require.Equal(t, []common.Address{before}, tx.SetCodeAuthorities())
			replacement, after := authorityTransaction(t)
			var data []byte
			var err error
			switch format {
			case "binary":
				data, err = replacement.MarshalBinary()
				require.NoError(t, err)
				err = tx.UnmarshalBinary(data)
			case "json":
				data, err = json.Marshal(replacement)
				require.NoError(t, err)
				err = json.Unmarshal(data, tx)
			case "rlp":
				data, err = rlp.EncodeToBytes(replacement)
				require.NoError(t, err)
				err = tx.DecodeRLP(rlp.NewStream(bytes.NewReader(data), 0))
			}
			require.NoError(t, err)
			require.Equal(t, []common.Address{after}, tx.SetCodeAuthorities())
		})
	}
}

func BenchmarkTransactionAuthoritiesCached(b *testing.B) {
	key, err := crypto.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	auth, err := SignSetCode(key, SetCodeAuthorization{})
	if err != nil {
		b.Fatal(err)
	}
	auths := make([]SetCodeAuthorization, 400)
	for i := range auths {
		auths[i] = auth
	}
	tx := NewTx(&SetCodeTx{AuthList: auths})
	tx.SetCodeAuthorities()
	b.ResetTimer()
	for b.Loop() {
		for range tx.RangeSetCodeAuthorities {
		}
	}
}
