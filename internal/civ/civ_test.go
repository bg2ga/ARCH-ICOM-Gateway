package civ

import (
	"bytes"
	"testing"

	"ic7300-lan-bridge/internal/config"
)

func TestFramerHandlesSplitsCollisionsAndExtraPreambles(t *testing.T) {
	f := NewFramer()

	// Garbage + collision + triple-FE valid frame + glued second frame split across chunks.
	stream := []byte{
		0x00, 0x11,
		0xFE, 0xFE, 0x94, 0xE0, 0xFC, // collision discarded
		0xFE, 0xFE, 0xFE, 0x94, 0xE0, 0x03, 0xFD, // extra FE collapsed
		0xFE, 0xFE, 0xE0, 0x94,
	}
	got1 := f.Feed(stream)
	if len(got1) != 1 || !bytes.Equal(got1[0], []byte{0xFE, 0xFE, 0x94, 0xE0, 0x03, 0xFD}) {
		t.Fatalf("got1 = %x", got1)
	}

	got2 := f.Feed([]byte{0xFB, 0xFD})
	if len(got2) != 1 || !bytes.Equal(got2[0], []byte{0xFE, 0xFE, 0xE0, 0x94, 0xFB, 0xFD}) {
		t.Fatalf("got2 = %x", got2)
	}
}

func TestMK2ShimSafetyGuards(t *testing.T) {
	shim := NewMK2Shim(ShimOptions{
		EmulatedAddr:  0xB6,
		RealAddr:      0x94,
		EnableMK2Shim: true,
		TXEnabled:     false,
		SpectrumMode:  config.SpectrumPassthrough,
	})

	// 1. Dangerous factory command 1A D0 must ALWAYS be blocked.
	out, reply, blocked := shim.ClientToRadio([]byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1A, 0xD0, 0x01, 0xFD})
	if !blocked || out != nil || !bytes.Equal(reply, []byte{0xFE, 0xFE, 0xE0, 0xB6, 0xFA, 0xFD}) {
		t.Fatalf("dangerous cmd not blocked: out=%x reply=%x blocked=%v", out, reply, blocked)
	}

	// 2. Read-only mode blocks PTT ON (1C 00 01), CW (17), and ATU Tune (1C 01 02).
	for _, cmd := range [][]byte{
		{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x00, 0x01, 0xFD},
		{0xFE, 0xFE, 0xB6, 0xE0, 0x17, 'C', 'Q', 0xFD},
		{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x01, 0x02, 0xFD},
	} {
		if _, _, blocked := shim.ClientToRadio(cmd); !blocked {
			t.Fatalf("expected TX cmd %x to be blocked when TXEnabled=false", cmd)
		}
	}

	// 3. Read-only mode still allows reading TX status (1C 00) and turning PTT OFF (1C 00 00).
	for _, cmd := range [][]byte{
		{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x00, 0xFD},
		{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x00, 0x00, 0xFD},
	} {
		out, _, blocked := shim.ClientToRadio(cmd)
		if blocked || out == nil || out[2] != 0x94 {
			t.Fatalf("safe cmd %x unexpectedly blocked or unmapped: out=%x blocked=%v", cmd, out, blocked)
		}
	}
}

func TestMK2ShimAddressAndModInputTranslation(t *testing.T) {
	shim := NewMK2Shim(ShimOptions{
		EmulatedAddr:  0xB6,
		RealAddr:      0x94,
		EnableMK2Shim: true,
		TXEnabled:     false,
		SpectrumMode:  config.SpectrumPassthrough,
	})

	// Client sets MK2 DATA1 Mod Input (1A 05 00 85) to LAN (0x05) -> 7300 (1A 05 00 67) USB (0x03).
	out, _, blocked := shim.ClientToRadio([]byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1A, 0x05, 0x00, 0x85, 0x05, 0xFD})
	want := []byte{0xFE, 0xFE, 0x94, 0xE0, 0x1A, 0x05, 0x00, 0x67, 0x03, 0xFD}
	if blocked || !bytes.Equal(out, want) {
		t.Fatalf("client->radio MOD input = %x, want %x", out, want)
	}

	// Radio replies with 7300 DATA1 Mod Input = USB (0x03) -> translated back to MK2 00 85 = LAN (0x05).
	back := shim.RadioToClient([]byte{0xFE, 0xFE, 0xE0, 0x94, 0x1A, 0x05, 0x00, 0x67, 0x03, 0xFD})
	wantBack := []byte{0xFE, 0xFE, 0xE0, 0xB6, 0x1A, 0x05, 0x00, 0x85, 0x05, 0xFD}
	if len(back) != 1 || !bytes.Equal(back[0], wantBack) {
		t.Fatalf("radio->client MOD input = %x, want %x", back, wantBack)
	}

	// Radio echo of client command also rewrites 0x94 -> 0xB6.
	echoBack := shim.RadioToClient([]byte{0xFE, 0xFE, 0x94, 0xE0, 0x03, 0xFD})
	if len(echoBack) != 1 || !bytes.Equal(echoBack[0], []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x03, 0xFD}) {
		t.Fatalf("echo rewrite failed: %x", echoBack)
	}

	// Transceiver ID (0x19 0x00) reply payload 0x94 -> 0xB6.
	idBack := shim.RadioToClient([]byte{0xFE, 0xFE, 0xE0, 0x94, 0x19, 0x00, 0x94, 0xFD})
	if len(idBack) != 1 || !bytes.Equal(idBack[0], []byte{0xFE, 0xFE, 0xE0, 0xB6, 0x19, 0x00, 0xB6, 0xFD}) {
		t.Fatalf("transceiver ID rewrite failed: %x", idBack)
	}

	// MK2 NB Depth (02 65) -> 7300 (01 89) and back.
	nbOut, _, blocked := shim.ClientToRadio([]byte{0xFE, 0xFE, 0xB6, 0xE1, 0x1A, 0x05, 0x02, 0x65, 0xFD})
	if blocked || !bytes.Equal(nbOut, []byte{0xFE, 0xFE, 0x94, 0xE1, 0x1A, 0x05, 0x01, 0x89, 0xFD}) {
		t.Fatalf("NB depth map failed: %x", nbOut)
	}
	nbBack := shim.RadioToClient([]byte{0xFE, 0xFE, 0xE1, 0x94, 0x1A, 0x05, 0x01, 0x89, 0x05, 0xFD})
	if len(nbBack) != 1 || !bytes.Equal(nbBack[0], []byte{0xFE, 0xFE, 0xE1, 0xB6, 0x1A, 0x05, 0x02, 0x65, 0x05, 0xFD}) {
		t.Fatalf("NB depth reverse map failed: %x", nbBack)
	}

	// RX TX-meter short-circuit (15 12 SWR returns 0000 locally while in RX).
	_, swrReply, cached := shim.ClientToRadio([]byte{0xFE, 0xFE, 0xB6, 0xE1, 0x15, 0x12, 0xFD})
	if !cached || !bytes.Equal(swrReply, []byte{0xFE, 0xFE, 0xE1, 0xB6, 0x15, 0x12, 0x00, 0x00, 0xFD}) {
		t.Fatalf("RX SWR cache reply failed: %x cached=%v", swrReply, cached)
	}

	// Antenna query (0x12) returns ANT1 locally.
	_, antReply, antLocal := shim.ClientToRadio([]byte{0xFE, 0xFE, 0xB6, 0xE1, 0x12, 0xFD})
	if !antLocal || !bytes.Equal(antReply, []byte{0xFE, 0xFE, 0xE1, 0xB6, 0x12, 0x00, 0x00, 0xFD}) {
		t.Fatalf("ANT query local reply failed: %x", antReply)
	}
}

func TestScopeReassembly497Bytes(t *testing.T) {
	proc := NewScopeProcessor(config.SpectrumReassemble)

	// Division 1/11: 12-byte header (mode=0x01, edges, outOfRange=0x00).
	div1 := []byte{
		0xFE, 0xFE, 0xE0, 0xB6, 0x27, 0x00, 0x00, 0x01, 0x11,
		0x01, 0x00, 0x00, 0x00, 0x14, 0x00, 0x00, 0x00, 0x35, 0x14, 0x00, 0x00,
		0xFD,
	}
	if got := proc.Process(div1); len(got) != 0 {
		t.Fatalf("div1 should buffer, got %d", len(got))
	}

	// Divisions 2..10 (50 pixels each).
	for seq := 2; seq <= 10; seq++ {
		bcd := byte(((seq / 10) << 4) | (seq % 10))
		f := []byte{0xFE, 0xFE, 0xE0, 0xB6, 0x27, 0x00, 0x00, bcd, 0x11}
		for i := 0; i < 50; i++ {
			f = append(f, byte((seq*10+i)%160))
		}
		f = append(f, 0xFD)
		if got := proc.Process(f); len(got) != 0 {
			t.Fatalf("div%d should buffer, got %d", seq, len(got))
		}
	}

	// Division 11/11 (25 pixels).
	div11 := []byte{0xFE, 0xFE, 0xE0, 0xB6, 0x27, 0x00, 0x00, 0x11, 0x11}
	for i := 0; i < 25; i++ {
		div11 = append(div11, byte(i))
	}
	div11 = append(div11, 0xFD)

	got := proc.Process(div11)
	if len(got) != 1 {
		t.Fatalf("expected 1 combined frame, got %d", len(got))
	}
	combined := got[0]
	if len(combined) != 497 {
		t.Fatalf("combined len=%d, want 497", len(combined))
	}
	if combined[7] != 0x01 || combined[8] != 0x01 || combined[496] != 0xFD {
		t.Fatalf("bad combined markers: seq=%02x total=%02x end=%02x", combined[7], combined[8], combined[496])
	}
}

func TestScopeInterpolatorSmoothAndHardCut(t *testing.T) {
	var emitted [][]byte
	interp := NewScopeInterpolator(20, func(frame []byte) {
		emitted = append(emitted, frame)
	})

	makeFrame := func(edgeByte byte, pixelVal byte) []byte {
		f := make([]byte, 497)
		f[0], f[1], f[2], f[3] = 0xFE, 0xFE, 0xE1, 0xB6
		f[4], f[5], f[6], f[7], f[8] = 0x27, 0x00, 0x00, 0x01, 0x01
		f[10] = edgeByte
		for i := 0; i < 475; i++ {
			f[21+i] = pixelVal
		}
		f[496] = 0xFD
		return f
	}

	// First frame emits immediately (hard cut).
	interp.Push(makeFrame(0x14, 20))
	if len(emitted) != 1 || emitted[0][21] != 20 {
		t.Fatalf("first push should emit immediately with pixel=20, got len=%d", len(emitted))
	}

	// Second frame with same header sets up interpolation 20 -> 100.
	interp.Push(makeFrame(0x14, 100))
	var steps []byte
	for i := 0; i < 10; i++ {
		if f := interp.nextFrame(10); f != nil {
			steps = append(steps, f[21])
		}
	}
	if len(steps) < 2 || steps[len(steps)-1] != 100 || steps[0] <= 20 || steps[0] >= 100 {
		t.Fatalf("unexpected interpolated steps: %v", steps)
	}

	// Header change (band/span changed) must hard-cut immediately without blending.
	before := len(emitted)
	interp.Push(makeFrame(0x07, 50))
	if len(emitted) != before+1 || emitted[before][21] != 50 {
		t.Fatalf("header change should hard-cut immediately to 50")
	}
}

func TestMK2ShimBlocksUnmappedMenuWrites(t *testing.T) {
	shim := NewMK2Shim(ShimOptions{
		EmulatedAddr:  0xB6,
		RealAddr:      0x94,
		EnableMK2Shim: true,
		TXEnabled:     false,
		SpectrumMode:  config.SpectrumPassthrough,
	})
	cmd := []byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1A, 0x05, 0x00, 0x99, 0x01, 0xFD}
	out, reply, blocked := shim.ClientToRadio(cmd)
	if !blocked || out != nil || len(reply) != 6 || reply[4] != 0xFA {
		t.Fatalf("unmapped menu must be locally NAKed, got out=%x reply=%x blocked=%v", out, reply, blocked)
	}
	if shim.BlockedUnmapped.Load() != 1 {
		t.Fatalf("unmapped counter=%d, want 1", shim.BlockedUnmapped.Load())
	}
}

func TestSafetyFrameClassificationAndPTTOffState(t *testing.T) {
	for _, cmd := range [][]byte{
		{0xFE, 0xFE, 0x94, 0xE0, 0x1C, 0x00, 0x01, 0xFD},
		{0xFE, 0xFE, 0x94, 0xE0, 0x1C, 0x01, 0x02, 0xFD},
		{0xFE, 0xFE, 0x94, 0xE0, 0x18, 0x00, 0xFD},
		{0xFE, 0xFE, 0x94, 0xE0, 0x17, 'C', 'Q', 0xFD},
	} {
		if !IsSafetyCriticalFrame(cmd) {
			t.Fatalf("expected safety-critical classification for %x", cmd)
		}
	}
	if IsSafetyCriticalFrame([]byte{0xFE, 0xFE, 0x94, 0xE0, 0x03, 0xFD}) {
		t.Fatal("read-only frequency query must not be safety-critical")
	}
	shim := NewMK2Shim(ShimOptions{EmulatedAddr: 0xB6, RealAddr: 0x94, EnableMK2Shim: true, TXEnabled: true})
	_, _, _ = shim.ClientToRadio([]byte{0xFE, 0xFE, 0xB6, 0xE0, 0x1C, 0x00, 0x01, 0xFD})
	if !shim.IsInTX() {
		t.Fatal("PTT ON state was not tracked")
	}
	shim.MarkPTTOff()
	if shim.IsInTX() {
		t.Fatal("PTT OFF state was not applied")
	}
}
