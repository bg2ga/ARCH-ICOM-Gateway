package mockclient

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"ic7300-lan-bridge/internal/protocol"
)

// StreamConn is a minimal test client UDP helper implementing the common Icom 16B handshake & tracked seq.
type StreamConn struct {
	Conn      *net.UDPConn
	LocalSID  [4]byte
	RemoteSID [4]byte
	TxSeq     uint16
}

func DialStream(addr *net.UDPAddr) (*StreamConn, error) {
	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		return nil, err
	}
	laddr := conn.LocalAddr().(*net.UDPAddr)
	return &StreamConn{
		Conn:     conn,
		LocalSID: protocol.MakeSID(laddr.IP, uint16(laddr.Port)),
		TxSeq:    1,
	}, nil
}

func (c *StreamConn) Close() error {
	if c.Conn != nil {
		_ = c.SendUntracked(protocol.EncodeControlPacket(protocol.TypeDisconnect, 0, c.LocalSID, c.RemoteSID))
		return c.Conn.Close()
	}
	return nil
}

// DropWithoutDisconnect closes the UDP socket abruptly to simulate network outage / crash.
func (c *StreamConn) DropWithoutDisconnect() error {
	if c.Conn != nil {
		return c.Conn.Close()
	}
	return nil
}

func (c *StreamConn) SendUntracked(pkt []byte) error {
	_, err := c.Conn.Write(pkt)
	return err
}

func (c *StreamConn) SendTracked(pkt []byte) error {
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	binary.LittleEndian.PutUint16(cp[6:8], c.TxSeq)
	copy(cp[8:12], c.LocalSID[:])
	copy(cp[12:16], c.RemoteSID[:])
	c.TxSeq++
	if c.TxSeq == 0 {
		c.TxSeq = 1
	}
	_, err := c.Conn.Write(cp)
	return err
}

func (c *StreamConn) ReadPacket(timeout time.Duration) ([]byte, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 2048)
	n, err := c.Conn.Read(buf)
	if err != nil {
		return nil, err
	}
	// Automatically reply to server pings so tests stay clean.
	if protocol.IsPingPacket(buf[:n]) {
		p, err := protocol.ParsePingPacket(buf[:n])
		if err == nil && p.Reply == 0x00 {
			resp := protocol.PingPacket{
				Header: protocol.Header{
					Len:    protocol.PingSize,
					Type:   protocol.TypePing,
					Seq:    p.Header.Seq,
					SentID: c.LocalSID,
					RcvdID: c.RemoteSID,
				},
				Reply:   0x01,
				Counter: p.Counter,
			}
			_ = c.SendUntracked(resp.Encode())
		}
	}
	out := make([]byte, n)
	copy(out, buf[:n])
	return out, nil
}

func (c *StreamConn) ReadMatching(timeout time.Duration, pred func([]byte) bool) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, errors.New("timeout waiting for matching packet")
		}
		pkt, err := c.ReadPacket(rem)
		if err != nil {
			return nil, err
		}
		if pred(pkt) {
			return pkt, nil
		}
	}
}

func (c *StreamConn) Handshake(timeout time.Duration) error {
	// 1. Are-you-there (0x03) -> I-am-here (0x04)
	if err := c.SendUntracked(protocol.EncodeControlPacket(protocol.TypeAreYouThere, 0, c.LocalSID, [4]byte{})); err != nil {
		return err
	}
	pkt4, err := c.ReadMatching(timeout, func(b []byte) bool {
		return len(b) == protocol.ControlSize && binary.LittleEndian.Uint16(b[4:6]) == protocol.TypeIAmHere
	})
	if err != nil {
		return fmt.Errorf("wait pkt4: %w", err)
	}
	copy(c.RemoteSID[:], pkt4[8:12])

	// 2. Are-you-ready (0x06) -> Ready (0x06)
	if err := c.SendUntracked(protocol.EncodeControlPacket(protocol.TypeReady, 1, c.LocalSID, c.RemoteSID)); err != nil {
		return err
	}
	_, err = c.ReadMatching(timeout, func(b []byte) bool {
		return len(b) == protocol.ControlSize && binary.LittleEndian.Uint16(b[4:6]) == protocol.TypeReady
	})
	if err != nil {
		return fmt.Errorf("wait pkt6: %w", err)
	}
	return nil
}

func BuildLoginPacket(username, password, clientName string, innerSeq uint16) ([]byte, [2]byte) {
	b := make([]byte, protocol.LoginSize)
	binary.LittleEndian.PutUint32(b[0:4], protocol.LoginSize)
	binary.BigEndian.PutUint32(b[0x10:0x14], protocol.LoginSize-protocol.ControlSize)
	b[0x14] = protocol.ReqReplyRequest
	b[0x15] = 0x00
	binary.BigEndian.PutUint16(b[0x16:0x18], innerSeq)

	var tokReq [2]byte
	_, _ = rand.Read(tokReq[:])
	copy(b[0x1A:0x1C], tokReq[:])

	u := protocol.EncodePasscode(username)
	p := protocol.EncodePasscode(password)
	copy(b[0x40:0x50], u[:])
	copy(b[0x50:0x60], p[:])
	copy(b[0x60:0x70], clientName)
	return b, tokReq
}

func BuildTokenPacket(reqType byte, innerSeq uint16, tokReq [2]byte, token [4]byte) []byte {
	var inSeq [2]byte
	binary.BigEndian.PutUint16(inSeq[:], innerSeq)
	return protocol.TokenPacket{
		RequestReply: protocol.ReqReplyRequest,
		RequestType:  reqType,
		InnerSeq:     inSeq,
		TokRequest:   tokReq,
		Token:        token,
	}.Encode()
}

func BuildConnInfoRequest(
	innerSeq uint16,
	tokReq [2]byte,
	token [4]byte,
	guid [16]byte,
	modelName, username string,
	rxEnable, txEnable, rxCodec, txCodec byte,
	rxSample, txSample uint32,
	civPort, audioPort uint16,
) []byte {
	b := make([]byte, protocol.ConnInfoSize)
	binary.LittleEndian.PutUint32(b[0:4], protocol.ConnInfoSize)
	binary.BigEndian.PutUint32(b[0x10:0x14], protocol.ConnInfoSize-protocol.ControlSize)
	b[0x14] = protocol.ReqReplyRequest
	b[0x15] = protocol.TokenTypeStreamReq
	binary.BigEndian.PutUint16(b[0x16:0x18], innerSeq)
	copy(b[0x1A:0x1C], tokReq[:])
	copy(b[0x1C:0x20], token[:])
	copy(b[0x20:0x30], guid[:])
	copy(b[0x40:0x60], modelName)
	u := protocol.EncodePasscode(username)
	copy(b[0x60:0x70], u[:])
	b[0x70] = rxEnable
	b[0x71] = txEnable
	b[0x72] = rxCodec
	b[0x73] = txCodec
	binary.BigEndian.PutUint32(b[0x74:0x78], rxSample)
	binary.BigEndian.PutUint32(b[0x78:0x7C], txSample)
	binary.BigEndian.PutUint32(b[0x7C:0x80], uint32(civPort))
	binary.BigEndian.PutUint32(b[0x80:0x84], uint32(audioPort))
	binary.BigEndian.PutUint32(b[0x84:0x88], 100) // txbuffer 100ms
	b[0x88] = 0x01
	return b
}
