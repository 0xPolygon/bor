package core

import (
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/blockstm"
)

// Lab-only: V2 executor stats handed from ExecuteV2BlockSTM to the shadow
// import that ran it, keyed by block hash. Bounded, because real imports run
// the same executor and never pick their entry up.
var shadowV2 = struct {
	sync.Mutex
	m     map[common.Hash]*blockstm.ShadowV2Stats
	order []common.Hash
}{m: make(map[common.Hash]*blockstm.ShadowV2Stats)}

const shadowV2Keep = 64

func shadowV2Put(h common.Hash, s *blockstm.ShadowV2Stats) {
	if s == nil {
		return
	}
	shadowV2.Lock()
	defer shadowV2.Unlock()
	if _, ok := shadowV2.m[h]; !ok {
		shadowV2.order = append(shadowV2.order, h)
	}
	shadowV2.m[h] = s
	for len(shadowV2.order) > shadowV2Keep {
		delete(shadowV2.m, shadowV2.order[0])
		shadowV2.order = shadowV2.order[1:]
	}
}

func shadowV2Take(h common.Hash) *blockstm.ShadowV2Stats {
	shadowV2.Lock()
	defer shadowV2.Unlock()
	s := shadowV2.m[h]
	delete(shadowV2.m, h)

	return s
}
