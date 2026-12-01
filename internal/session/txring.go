package session

import "sync"

const DefaultTxRingSize = 512

type txEntry struct {
	seq             uint16
	data            []byte
	valid           bool
	retransmitCount int
}

// TxRing is a fixed-capacity ring buffer of recently sent tracked UDP packets for 0x01 retransmission.
type TxRing struct {
	mu      sync.Mutex
	entries []txEntry
	mask    uint16
	maxRetx int
}

func NewTxRing(size int) *TxRing {
	// Round up to power of two for fast masking.
	n := 1
	for n < size {
		n <<= 1
	}
	return &TxRing{
		entries: make([]txEntry, n),
		mask:    uint16(n - 1),
		maxRetx: 8,
	}
}

func (r *TxRing) Put(seq uint16, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)

	r.mu.Lock()
	idx := seq & r.mask
	r.entries[idx] = txEntry{
		seq:             seq,
		data:            cp,
		valid:           true,
		retransmitCount: 0,
	}
	r.mu.Unlock()
}

// Get returns a copy of the cached packet for seq, or nil if absent or retransmit cap exceeded.
func (r *TxRing) Get(seq uint16) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := &r.entries[seq&r.mask]
	if !e.valid || e.seq != seq || e.retransmitCount >= r.maxRetx {
		return nil
	}
	e.retransmitCount++
	cp := make([]byte, len(e.data))
	copy(cp, e.data)
	return cp
}

func (r *TxRing) Clear() {
	r.mu.Lock()
	for i := range r.entries {
		r.entries[i] = txEntry{}
	}
	r.mu.Unlock()
}
