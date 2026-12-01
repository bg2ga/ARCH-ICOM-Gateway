package session

import (
	"sync"
	"time"

	"ic7300-lan-bridge/internal/protocol"
)

const (
	defaultMaxGap          = 50
	defaultMaxRetxAttempts = 4
)

// seqAfter reports whether a is strictly ahead of b in 16-bit wraparound arithmetic.
func seqAfter(a, b uint16) bool {
	return int16(a-b) > 0
}

// nextSeq returns the next non-zero tracked sequence number (0xFFFF wraps to 0x0001).
func nextSeq(s uint16) uint16 {
	s++
	if s == 0 {
		s = 1
	}
	return s
}

type missingInfo struct {
	firstSeen time.Time
	attempts  int
}

// RxOrder reorders incoming tracked packets and detects missing sequence gaps.
type RxOrder struct {
	mu           sync.Mutex
	initialized  bool
	nextExpected uint16
	pending      map[uint16][]byte
	missing      map[uint16]*missingInfo
	maxGap       int
	holdWindow   time.Duration
}

func NewRxOrder(holdWindow time.Duration) *RxOrder {
	if holdWindow <= 0 {
		holdWindow = 100 * time.Millisecond
	}
	return &RxOrder{
		pending:    make(map[uint16][]byte),
		missing:    make(map[uint16]*missingInfo),
		maxGap:     defaultMaxGap,
		holdWindow: holdWindow,
	}
}

// Push inserts an incoming tracked packet and returns all packets that are now ready to deliver in order.
func (o *RxOrder) Push(seq uint16, data []byte, now time.Time) [][]byte {
	o.mu.Lock()
	defer o.mu.Unlock()

	cp := make([]byte, len(data))
	copy(cp, data)

	if !o.initialized {
		o.initialized = true
		o.nextExpected = nextSeq(seq)
		return [][]byte{cp}
	}

	// Exact match: deliver immediately and flush contiguous pending packets.
	if seq == o.nextExpected {
		delete(o.missing, seq)
		out := [][]byte{cp}
		o.nextExpected = nextSeq(o.nextExpected)
		out = append(out, o.flushContiguousLocked()...)
		return out
	}

	// Duplicate or stale packet behind expected window.
	if !seqAfter(seq, o.nextExpected) {
		return nil
	}

	gap := int(int16(seq - o.nextExpected))
	if gap > o.maxGap {
		// Too large a gap (peer reset / long outage): flush and resync to seq.
		o.pending = make(map[uint16][]byte)
		o.missing = make(map[uint16]*missingInfo)
		o.nextExpected = nextSeq(seq)
		return [][]byte{cp}
	}

	// Future packet within window: buffer it and record missing seqs in [nextExpected, seq).
	o.pending[seq] = cp
	delete(o.missing, seq)
	for cur := o.nextExpected; cur != seq; cur = nextSeq(cur) {
		if _, ok := o.pending[cur]; !ok {
			if _, exists := o.missing[cur]; !exists {
				o.missing[cur] = &missingInfo{firstSeen: now}
			}
		}
	}
	return nil
}

// PollRetransmits returns sequence ranges to request retransmission for and advances past expired gaps.
func (o *RxOrder) PollRetransmits(now time.Time) (ranges []protocol.SeqRange, ready [][]byte) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if !o.initialized || len(o.missing) == 0 {
		return nil, nil
	}

	// Advance past head missing entries that have exceeded holdWindow or max attempts.
	for {
		m, isMissing := o.missing[o.nextExpected]
		if !isMissing {
			break
		}
		if m.attempts < defaultMaxRetxAttempts && now.Sub(m.firstSeen) < o.holdWindow*4 {
			break
		}
		// Give up on this packet and move window forward.
		delete(o.missing, o.nextExpected)
		o.nextExpected = nextSeq(o.nextExpected)
		ready = append(ready, o.flushContiguousLocked()...)
	}

	// Collect remaining missing seqs in order into contiguous ranges.
	var seqs []uint16
	for cur := o.nextExpected; len(seqs) < o.maxGap; cur = nextSeq(cur) {
		m, ok := o.missing[cur]
		if ok {
			if m.attempts < defaultMaxRetxAttempts {
				m.attempts++
				seqs = append(seqs, cur)
			}
		} else if _, hasPending := o.pending[cur]; !hasPending {
			// Reached past the highest buffered packet.
			if len(o.missing) == len(seqs) {
				break
			}
			// Check if any missing remains ahead.
			if !o.hasMissingAheadLocked(cur) {
				break
			}
		}
	}

	if len(seqs) == 0 {
		return nil, ready
	}
	start := seqs[0]
	end := seqs[0]
	for i := 1; i < len(seqs); i++ {
		if nextSeq(end) == seqs[i] {
			end = seqs[i]
		} else {
			ranges = append(ranges, protocol.SeqRange{Start: start, End: end})
			start = seqs[i]
			end = seqs[i]
		}
	}
	ranges = append(ranges, protocol.SeqRange{Start: start, End: end})
	return ranges, ready
}

func (o *RxOrder) hasMissingAheadLocked(after uint16) bool {
	for s := range o.missing {
		if seqAfter(s, after) {
			return true
		}
	}
	return false
}

func (o *RxOrder) flushContiguousLocked() [][]byte {
	var out [][]byte
	for {
		pkt, ok := o.pending[o.nextExpected]
		if !ok {
			break
		}
		delete(o.pending, o.nextExpected)
		delete(o.missing, o.nextExpected)
		out = append(out, pkt)
		o.nextExpected = nextSeq(o.nextExpected)
	}
	return out
}

func (o *RxOrder) Reset() {
	o.mu.Lock()
	o.initialized = false
	o.pending = make(map[uint16][]byte)
	o.missing = make(map[uint16]*missingInfo)
	o.mu.Unlock()
}
