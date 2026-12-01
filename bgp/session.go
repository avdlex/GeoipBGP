package bgp

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"ros-geo-bgp/geo"
)

// PeerConfig is one BGP peer (MikroTik side).
type PeerConfig struct {
	Name       string `json:"name"`
	RemoteAddr string `json:"remote_addr"`
	RemoteAS   uint32 `json:"remote_as"`
}

// Session is a single BGP peering session to one peer.
type Session struct {
	cfg        PeerConfig
	localAS    uint16
	holdTime   uint16
	keepInt    time.Duration
	routerID   net.IP
	conn       net.Conn
	r          *bufio.Reader
	wmu        sync.Mutex
	stop       chan struct{}
	advertised map[geo.Prefix]struct{}
	mu         sync.Mutex
}

// NewSession creates a session (not connected).
func NewSession(cfg PeerConfig, localAS uint16, holdTime uint16, routerID net.IP) *Session {
	return &Session{
		cfg:        cfg,
		localAS:    localAS,
		holdTime:   holdTime,
		keepInt:    time.Duration(holdTime/3) * time.Second,
		routerID:   routerID,
		stop:       make(chan struct{}),
		advertised: make(map[geo.Prefix]struct{}),
	}
}

// addrs returns the dial/listen address list for the peer.
func (s *Session) addrs() []string {
	host := s.cfg.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return []string{net.JoinHostPort(host, "179"), net.JoinHostPort(host, "1179")}
}

// Connect dials the peer (active) and performs OPEN handshake.
func (s *Session) Connect(timeout time.Duration) error {
	var lastErr error
	for _, a := range s.addrs() {
		d := net.Dialer{Timeout: timeout}
		conn, err := d.Dial("tcp", a)
		if err != nil {
			lastErr = err
			continue
		}
		if err := s.handshake(conn); err != nil {
			conn.Close()
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// Listen accepts inbound peers (passive) and performs OPEN handshake.
func (s *Session) Listen(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			if err := s.handshake(c); err != nil {
				c.Close()
			}
		}(conn)
	}
}

// RemoteHost returns the peer host without port.
func (s *Session) RemoteHost() string {
	h := s.cfg.RemoteAddr
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	return h
}

// Handshake runs OPEN handshake on an accepted conn and starts keepalive.
func (s *Session) Handshake(conn net.Conn) error {
	return s.handshake(conn)
}

// handshake sends OPEN and waits for KEEPALIVE, then starts keepalive + read loops.
func (s *Session) handshake(conn net.Conn) error {
	s.mu.Lock()
	s.conn = conn
	s.r = bufio.NewReader(conn)
	s.advertised = make(map[geo.Prefix]struct{})
	s.mu.Unlock()
	if _, err := conn.Write(OpenMessage(s.localAS, s.holdTime, s.routerID)); err != nil {
		return err
	}
	for {
		msg, err := s.readMessage()
		if err != nil {
			return err
		}
		if len(msg) < 19 {
			continue
		}
		switch msg[18] {
		case msgOpen:
			// respond to peer OPEN with KEEPALIVE
			if _, err := conn.Write(KeepaliveMessage()); err != nil {
				return err
			}
		case msgKeepalive:
			go s.keepaliveLoop()
			go s.readLoop()
			return nil
		case msgNotification:
			return errors.New("bgp: notification during handshake")
		}
	}
}

// readLoop reads incoming messages; on EOF/error closes conn and resets so IsConnected() is false.
func (s *Session) readLoop() {
	for {
		_, err := s.readMessage()
		if err != nil {
			s.mu.Lock()
			if s.conn != nil {
				s.conn.Close()
				s.conn = nil
			}
			s.mu.Unlock()
			return
		}
	}
}

func (s *Session) keepaliveLoop() {
	t := time.NewTicker(s.keepInt)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			s.mu.Lock()
			c := s.conn
			s.mu.Unlock()
			if c == nil {
				return
			}
			s.wmu.Lock()
			_, err := c.Write(KeepaliveMessage())
			s.wmu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// readMessage reads one BGP message (19-byte header + body).
func (s *Session) readMessage() ([]byte, error) {
	hdr := make([]byte, 19)
	if _, err := io.ReadFull(s.r, hdr); err != nil {
		return nil, err
	}
	for i := 0; i < 16; i++ {
		if hdr[i] != 0xFF {
			return nil, errors.New("bgp: bad marker")
		}
	}
	l := binary.BigEndian.Uint16(hdr[16:])
	if l < 19 || l > 4096 {
		return nil, errors.New("bgp: bad length")
	}
	body := make([]byte, l-19)
	if _, err := io.ReadFull(s.r, body); err != nil {
		return nil, err
	}
	return append(hdr, body...), nil
}

// send writes a packet.
func (s *Session) send(pkt []byte) error {
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	if c == nil {
		return nil
	}
	s.wmu.Lock()
	_, err := c.Write(pkt)
	s.wmu.Unlock()
	return err
}

// Announce sends chunks of 200 prefixes then End-of-RIB.
func (s *Session) Announce(prefixes []geo.Prefix, nextHop net.IP, community uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.conn
	if c == nil {
		return nil
	}
	for i := 0; i < len(prefixes); i += 200 {
		end := i + 200
		if end > len(prefixes) {
			end = len(prefixes)
		}
		chunk := make([]packedPrefix, 0, end-i)
		for _, p := range prefixes[i:end] {
			chunk = append(chunk, packedPrefix{ip: p.IP, mask: p.Mask})
		}
		pkt := AnnounceUpdate(s.localAS, nextHop, community, chunk)
		s.wmu.Lock()
		_, err := c.Write(pkt)
		s.wmu.Unlock()
		if err != nil {
			return err
		}
	}
	s.wmu.Lock()
	_, err := c.Write(EndOfRIB())
	s.wmu.Unlock()
	if err != nil {
		return err
	}
	if s.advertised == nil {
		s.advertised = make(map[geo.Prefix]struct{}, len(prefixes))
	}
	for _, p := range prefixes {
		s.advertised[p] = struct{}{}
	}
	return nil
}

// Withdraw sends withdraw updates in chunks of 200.
func (s *Session) Withdraw(prefixes []geo.Prefix) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.conn
	if c == nil {
		return nil
	}
	for i := 0; i < len(prefixes); i += 200 {
		end := i + 200
		if end > len(prefixes) {
			end = len(prefixes)
		}
		chunk := make([]packedPrefix, 0, end-i)
		for _, p := range prefixes[i:end] {
			chunk = append(chunk, packedPrefix{ip: p.IP, mask: p.Mask})
			delete(s.advertised, p)
		}
		pkt := WithdrawUpdate(chunk)
		s.wmu.Lock()
		_, err := c.Write(pkt)
		s.wmu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// Sync computes diff vs currently advertised and applies withdraw/announce.
func (s *Session) Sync(cur []geo.Prefix, nextHop net.IP, community uint32) error {
	if !s.IsConnected() {
		return nil
	}
	added, removed := geo.DiffPrefixes(s.advertisedList(), cur)
	if len(removed) > 0 {
		if err := s.Withdraw(removed); err != nil {
			return err
		}
	}
	if len(added) > 0 {
		if err := s.Announce(added, nextHop, community); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) advertisedList() []geo.Prefix {
	out := make([]geo.Prefix, 0, len(s.advertised))
	for p := range s.advertised {
		out = append(out, p)
	}
	return out
}

// Close stops keepalive and closes conn.
func (s *Session) Close() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	s.mu.Lock()
	if s.conn != nil {
		s.conn.Close()
		s.conn = nil
	}
	s.mu.Unlock()
}

// IsConnected reports conn != nil.
func (s *Session) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn != nil
}