package civ

import (
	"bytes"
	"context"
	"math"
	"sync"
	"time"
)

// ScopeInterpolator smooths low-rate (e.g. 4.1 fps) reassembled 497-byte LAN spectrum frames
// into a target display frame rate (e.g. 20 fps) by linear temporal interpolation between
// consecutive real sweeps. Header changes (frequency/span/mode) trigger an immediate hard cut.
type ScopeInterpolator struct {
	targetFPS int
	emit      func(frame []byte)

	mu         sync.Mutex
	hasCurrent bool
	header     []byte // bytes [0:21] = FE FE to from 27 00 sel 01 01 <12B scope header>
	fromPixels [475]byte
	toPixels   [475]byte
	lastEmit   [475]byte
	lastRealAt time.Time
	realPeriod time.Duration
	stepIndex  int
	totalSteps int
	idleTicks  int
}

const (
	scopeCombinedLen    = 497
	scopeHeaderBytes    = 21 // 9B CI-V prefix + 12B scope header
	scopePixelCount     = 475
	scopePixelMaxAmp    = 160
	interpMaxIdleMillis = 600
)

func NewScopeInterpolator(targetFPS int, emit func(frame []byte)) *ScopeInterpolator {
	return &ScopeInterpolator{
		targetFPS:  targetFPS,
		emit:       emit,
		realPeriod: 245 * time.Millisecond,
	}
}

func (s *ScopeInterpolator) Enabled() bool {
	return s.targetFPS > 0
}

// IsCombinedScopeFrame reports whether frame is a 497-byte single-packet LAN spectrum frame.
func IsCombinedScopeFrame(frame []byte) bool {
	return len(frame) == scopeCombinedLen &&
		frame[0] == 0xFE && frame[1] == 0xFE &&
		frame[4] == 0x27 && frame[5] == 0x00 &&
		frame[7] == 0x01 && frame[8] == 0x01 &&
		frame[scopeCombinedLen-1] == 0xFD
}

// Push accepts a new real 497-byte combined spectrum frame from the radio.
func (s *ScopeInterpolator) Push(frame []byte) {
	if !s.Enabled() || !IsCombinedScopeFrame(frame) {
		if s.emit != nil {
			s.emit(frame)
		}
		return
	}

	now := time.Now()
	hdr := frame[:scopeHeaderBytes]
	pixels := frame[scopeHeaderBytes : scopeHeaderBytes+scopePixelCount]

	s.mu.Lock()
	// Hard-cut on first frame or whenever scope header (freq/span/mode/receiver) changes.
	if !s.hasCurrent || !bytes.Equal(s.header, hdr) {
		s.header = append(s.header[:0], hdr...)
		copy(s.fromPixels[:], pixels)
		copy(s.toPixels[:], pixels)
		copy(s.lastEmit[:], pixels)
		s.hasCurrent = true
		s.lastRealAt = now
		s.stepIndex = 0
		s.totalSteps = 0
		s.idleTicks = 0
		s.mu.Unlock()

		if s.emit != nil {
			cp := append([]byte(nil), frame...)
			s.emit(cp)
		}
		return
	}

	// Adaptively track the radio's actual sweep period (clamped to [80ms, 500ms]).
	dt := now.Sub(s.lastRealAt)
	if dt >= 80*time.Millisecond && dt <= 500*time.Millisecond {
		// Mild EWMA smoothing to absorb serial jitter.
		s.realPeriod = (s.realPeriod*3 + dt) / 4
	}
	s.lastRealAt = now
	s.idleTicks = 0

	// Start interpolating smoothly from the last emitted pixels toward the new real sweep.
	copy(s.fromPixels[:], s.lastEmit[:])
	copy(s.toPixels[:], pixels)

	stepDur := time.Second / time.Duration(s.targetFPS)
	steps := int(math.Round(float64(s.realPeriod) / float64(stepDur)))
	if steps < 2 {
		steps = 2
	} else if steps > 16 {
		steps = 16
	}
	s.totalSteps = steps
	s.stepIndex = 0
	s.mu.Unlock()
}

// Run ticks at targetFPS and emits interpolated frames until ctx is cancelled.
func (s *ScopeInterpolator) Run(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	interval := time.Second / time.Duration(s.targetFPS)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	maxIdleTicks := int(interpMaxIdleMillis / int(interval.Milliseconds()))
	if maxIdleTicks < 4 {
		maxIdleTicks = 4
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			frame := s.nextFrame(maxIdleTicks)
			if frame != nil && s.emit != nil {
				s.emit(frame)
			}
		}
	}
}

func (s *ScopeInterpolator) nextFrame(maxIdleTicks int) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.hasCurrent || s.totalSteps == 0 {
		return nil
	}

	if s.stepIndex >= s.totalSteps {
		s.idleTicks++
		if s.idleTicks > maxIdleTicks {
			s.hasCurrent = false
			s.totalSteps = 0
		}
		return nil
	}

	s.stepIndex++
	alpha := float64(s.stepIndex) / float64(s.totalSteps)

	out := make([]byte, scopeCombinedLen)
	copy(out[:scopeHeaderBytes], s.header)
	for i := 0; i < scopePixelCount; i++ {
		v := math.Round(float64(s.fromPixels[i])*(1.0-alpha) + float64(s.toPixels[i])*alpha)
		if v < 0 {
			v = 0
		} else if v > scopePixelMaxAmp {
			v = scopePixelMaxAmp
		}
		b := byte(v)
		s.lastEmit[i] = b
		out[scopeHeaderBytes+i] = b
	}
	out[scopeCombinedLen-1] = 0xFD
	return out
}

func (s *ScopeInterpolator) Reset() {
	s.mu.Lock()
	s.hasCurrent = false
	s.totalSteps = 0
	s.stepIndex = 0
	s.idleTicks = 0
	s.mu.Unlock()
}
