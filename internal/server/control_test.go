package server

import (
	"io"
	"log/slog"
	"net"
	"testing"

	"ic7300-lan-bridge/internal/config"
)

func testControlServer(t *testing.T) (*controlServer, *net.UDPConn) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newControlServer(&config.Config{}, logger, conn, net.IPv4(127, 0, 0, 1), nil, nil, nil, nil, nil, nil), conn
}

func TestControlDataPlaneRequiresActiveStream(t *testing.T) {
	s, conn := testControlServer(t)
	defer conn.Close()
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 40000}
	c := s.getOrCreateClient(remote)
	if c == nil {
		t.Fatal("first client was rejected")
	}
	defer func() { c.peer.Close("test done"); c.peer.Wait() }()
	c.authenticated = true
	if _, ok := s.isAuthorizedIP(remote.IP); ok {
		t.Fatal("unlinked authenticated client gained data-plane access")
	}
	s.mu.Lock()
	c.streaming = true
	s.active = c
	s.mu.Unlock()
	if _, ok := s.isAuthorizedIP(remote.IP); !ok {
		t.Fatal("active streaming client did not gain data-plane access")
	}
}

func TestControlClientLimitPerIP(t *testing.T) {
	s, conn := testControlServer(t)
	defer conn.Close()
	first := s.getOrCreateClient(&net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 40000})
	if first == nil {
		t.Fatal("first client was rejected")
	}
	defer func() { first.peer.Close("test done"); first.peer.Wait() }()
	second := s.getOrCreateClient(&net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 40001})
	if second != nil {
		second.peer.Close("unexpected")
		second.peer.Wait()
		t.Fatal("second client from same IP was accepted")
	}
}
