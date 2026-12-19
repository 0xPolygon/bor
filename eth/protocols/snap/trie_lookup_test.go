package snap

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

func TestTrieNodeLookupBudget(t *testing.T) {
	chain := getChain()
	defer chain.Stop()
	address := make([]byte, 20)
	binary.LittleEndian.PutUint64(address, 0x100)
	for _, storage := range []bool{false, true} {
		name := "account"
		if storage {
			name = "storage"
		}
		t.Run(name, func(t *testing.T) {
			for _, count := range []int{2, 2 * maxTrieNodeLookups} {
				paths := make([]TrieNodePathSet, count)
				for i := range paths {
					paths[i] = TrieNodePathSet{[]byte{0x20}}
				}
				if storage {
					pathset := TrieNodePathSet{crypto.Keccak256(address)}
					for range count {
						pathset = append(pathset, []byte{0x20})
					}
					paths = []TrieNodePathSet{pathset}
				}
				nodes, err := ServiceGetTrieNodesQuery(chain, &GetTrieNodesPacket{
					Root: chain.CurrentBlock().Root, Paths: paths, Bytes: softResponseLimit,
				}, time.Now())
				require.NoError(t, err)
				if count < maxTrieNodeLookups {
					require.Len(t, nodes, count)
				} else {
					require.NotEmpty(t, nodes)
					require.LessOrEqual(t, len(nodes), maxTrieNodeLookups+1)
				}
				for _, node := range nodes {
					require.Empty(t, node)
				}
			}
		})
	}
}
