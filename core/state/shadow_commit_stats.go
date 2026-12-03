package state

// DryCommitStats is the LAB-ONLY "write Level 0" measurement of the live
// shadow load test: how much a block's state commit WOULD write, without
// writing anything.
type DryCommitStats struct {
	TrieNodes       int // dirty trie nodes (updated + deleted), all tries
	TrieNodeBytes   int // sum of len(path)+len(blob)+32 (hash) per node
	Accounts        int // mutated accounts
	AccountBytes    int // slim-RLP bytes of mutated accounts
	StorageSlots    int // mutated storage slots
	StorageBytes    int // RLP bytes of mutated slot values
	Codes           int // new contract codes
	CodeBytes       int
	StorageTries    int // storage tries with dirty nodes
	TotalWriteBytes int // TrieNodeBytes + AccountBytes + StorageBytes + CodeBytes
}

// DryCommitStats runs the pure part of a state commit (trie hashing and node
// collection) and returns the sizes it would write. It never calls
// commitAndFlush, never touches the trie database or the snapshot, and does
// not mark the process-wide state meters.
//
// The commit resets the StateDB's mutation tracking, so callers must only use
// it on a StateDB they are about to discard (for example a Copy()).
func (s *StateDB) DryCommitStats(blockNumber uint64, deleteEmptyObjects bool, noStorageWiping bool) (DryCommitStats, error) {
	var st DryCommitStats

	s.dryCommit = true

	ret, err := s.commit(deleteEmptyObjects, noStorageWiping, blockNumber)
	if err != nil {
		return st, err
	}

	if ret.nodes != nil {
		for owner, nodes := range ret.nodes.Nodes() {
			if (owner != [32]byte{}) && len(nodes) > 0 {
				st.StorageTries++
			}

			for path, n := range nodes {
				st.TrieNodes++
				st.TrieNodeBytes += len(path) + len(n.Blob) + 32
			}
		}
	}

	for _, blob := range ret.accounts {
		st.Accounts++
		st.AccountBytes += len(blob)
	}

	for _, slots := range ret.storages {
		for _, v := range slots {
			st.StorageSlots++
			st.StorageBytes += len(v)
		}
	}

	for _, c := range ret.codes {
		st.Codes++
		st.CodeBytes += len(c.blob)
	}

	st.TotalWriteBytes = st.TrieNodeBytes + st.AccountBytes + st.StorageBytes + st.CodeBytes

	return st, nil
}
