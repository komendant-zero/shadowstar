package server

import (
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/shadowstar/shadowstar/pkg/protocol"
)

// Config represents the server configuration
type Config struct {
	ListenAddr     string      `json:"listen_addr"`
	MasterKey      string      `json:"master_key"`      // 32-byte hex or plain string
	CertFile       string      `json:"cert_file"`       // Path to TLS certificate PEM
	KeyFile        string      `json:"key_file"`        // Path to TLS private key PEM
	ClientCAFile   string      `json:"client_ca_file"`  // Optional CA PEM for mTLS client verification
	FallbackTarget string      `json:"fallback_target"` // e.g. "www.microsoft.com:443"
	SNI            string      `json:"sni"`             // Domain name matching the TLS certificate
	Verbose        bool        `json:"verbose"`
	TLSConfig      *tls.Config `json:"-"` // Optional pre-built TLS config (e.g. for tests)
}

// Server is the ShadowStar proxy server
type Server struct {
	config      *Config
	masterKey   []byte
	tlsConfig   *tls.Config
	listener    net.Listener
	udpListener *protocol.UDPListener
	connLimit   chan struct{}
	mu          sync.Mutex
	closed      bool
	statsActive int64
}

// NewServer creates a new ShadowStar server
func NewServer(cfg *Config) (*Server, error) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":443"
	}

	primaryKey, _ := protocol.NormalizeMasterKey(cfg.MasterKey)

	tlsCfg := cfg.TLSConfig
	if tlsCfg == nil {
		var err error
		tlsCfg, err = protocol.LoadServerTLSConfig(cfg.CertFile, cfg.KeyFile, cfg.ClientCAFile)
		if err != nil {
			return nil, err
		}
	}

	return &Server{
		config:    cfg,
		masterKey: primaryKey,
		tlsConfig: tlsCfg,
		connLimit: make(chan struct{}, 4096),
	}, nil
}

// Start runs the server accept loop (both TCP and UDP transports simultaneously)
func (s *Server) Start() error {
	l, err := net.Listen("tcp", s.config.ListenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen tcp on %s: %w", s.config.ListenAddr, err)
	}
	s.listener = l

	udpL, err := protocol.ListenUDP(s.config.ListenAddr)
	if err != nil {
		log.Printf("[ShadowStar-Server] Notice: UDP transport unavailable on %s: %v", s.config.ListenAddr, err)
	} else {
		s.udpListener = udpL
		log.Printf("[ShadowStar-Server] UDP Transport active on %s (ShadowStar Reliable UDP)", s.config.ListenAddr)
		go s.acceptUDPLoop()
	}

	log.Printf("[ShadowStar-Server] TCP Transport active on %s | Fallback: %s", s.config.ListenAddr, s.config.FallbackTarget)

	for {
		conn, err := l.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			log.Printf("[ShadowStar-Server] TCP Accept error: %v", err)
			continue
		}

		go s.handleConnection(conn)
	}
}

func (s *Server) acceptUDPLoop() {
	for {
		conn, err := s.udpListener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			log.Printf("[ShadowStar-Server] UDP Accept error: %v", err)
			continue
		}

		go s.handleConnection(conn)
	}
}

// Close stops the server
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.udpListener != nil {
		_ = s.udpListener.Close()
	}
	if s.listener != nil {
		return s.listener.Close()
	}
	return nil
}

func (s *Server) handleConnection(clientConn net.Conn) {
	defer clientConn.Close()

	if s.connLimit != nil {
		select {
		case s.connLimit <- struct{}{}:
			defer func() { <-s.connLimit }()
		default:
			if s.config.Verbose {
				log.Printf("[ShadowStar-Server] Connection limit reached. Dropping %s", clientConn.RemoteAddr())
			}
			return
		}
	}

	tlsConn, err := protocol.ServerTLSHandshakeAndAuth(clientConn, s.tlsConfig, s.masterKey)
	if err != nil {
		if s.config.Verbose {
			log.Printf("[Auth-Reject] TLS/auth failed from %s: %v", clientConn.RemoteAddr(), err)
		}
		return
	}
	defer tlsConn.Close()

	if s.config.Verbose {
		log.Printf("[Auth-OK] Verified TLS 1.3 + client auth from %s (SNI: %s)", clientConn.RemoteAddr(), tlsConn.ConnectionState().ServerName)
	}

	frameConn := protocol.NewFrameConn(tlsConn)

	// Initialize multiplexing session over tls.Conn
	muxSession := protocol.NewMuxSession(frameConn, tlsConn, false)
	defer muxSession.Close()

	for {
		stream, err := muxSession.AcceptStream()
		if err != nil {
			return
		}

		go s.handleMuxStream(stream)
	}
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip.IsPrivate() {
		return true
	}
	if len(ip) == net.IPv4len {
		// 0.0.0.0/8
		if ip[0] == 0 {
			return true
		}
		// 100.64.0.0/10 (Carrier-Grade NAT)
		if ip[0] == 100 && (ip[1]&0xc0) == 64 {
			return true
		}
		// 169.254.0.0/16 (Link Local / Cloud Metadata)
		if ip[0] == 169 && ip[1] == 254 {
			return true
		}
		// 100.100.100.200 (Alibaba Cloud metadata)
		if ip[0] == 100 && ip[1] == 100 && ip[2] == 100 && ip[3] == 200 {
			return true
		}
	}
	// AWS IMDSv2 IPv6 metadata
	if ip.String() == "fd00:ec2::254" {
		return true
	}
	return false
}

func isBlockedTarget(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") ||
		strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".home.arpa") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return isBlockedIP(ip)
	}
	// Pre-resolve hostname to detect DNS rebinding to private IPs
	if ips, err := net.LookupIP(h); err == nil {
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleMuxStream(stream *protocol.MuxStream) {
	defer stream.Close()

	// Read destination address
	target, err := protocol.ReadTargetAddress(stream)
	if err != nil {
		return
	}

	if isBlockedTarget(target.Host) {
		if s.config.Verbose {
			log.Printf("[Proxy-Block] Blocked restricted loopback/metadata target: %s", target.Host)
		}
		return
	}

	if target.Network == protocol.NetUDP {
		s.handleUDPStream(stream, target)
		return
	}

	destAddr := target.String()
	if s.config.Verbose {
		log.Printf("[Proxy-Route] Routing -> %s", destAddr)
	}

	targetConn, err := net.DialTimeout("tcp", destAddr, 10*time.Second)
	if err != nil {
		if s.config.Verbose {
			log.Printf("[Proxy-Route] Dial failed to %s: %v", destAddr, err)
		}
		return
	}

	// Verify connected remote IP against SSRF
	if tcpAddr, ok := targetConn.RemoteAddr().(*net.TCPAddr); ok && isBlockedIP(tcpAddr.IP) {
		targetConn.Close()
		if s.config.Verbose {
			log.Printf("[Proxy-Block] Blocked connection to restricted internal IP %s", tcpAddr.IP)
		}
		return
	}

	var once sync.Once
	closeBoth := func() {
		_ = targetConn.Close()
		_ = stream.Close()
	}

	// Bidirectional data pipe
	var wg sync.WaitGroup
	wg.Add(2)

	// Stream -> Target (Upload)
	go func() {
		defer wg.Done()
		defer once.Do(closeBoth)
		buf := make([]byte, 32768)
		_, _ = io.CopyBuffer(targetConn, stream, buf)
	}()

	// Target -> Stream (Download)
	go func() {
		defer wg.Done()
		defer once.Do(closeBoth)
		buf := make([]byte, 32768)
		_, _ = io.CopyBuffer(stream, targetConn, buf)
	}()

	wg.Wait()
}

func (s *Server) handleUDPStream(stream *protocol.MuxStream, target *protocol.TargetAddress) {
	defer stream.Close()

	if isBlockedTarget(target.Host) {
		return
	}

	destAddr := target.String()
	if s.config.Verbose {
		log.Printf("[UDP-Route] Routing -> %s", destAddr)
	}

	udpConn, err := net.DialTimeout("udp", destAddr, 10*time.Second)
	if err != nil {
		if s.config.Verbose {
			log.Printf("[UDP-Route] Dial failed to %s: %v", destAddr, err)
		}
		return
	}
	defer udpConn.Close()

	if udpAddr, ok := udpConn.RemoteAddr().(*net.UDPAddr); ok && isBlockedIP(udpAddr.IP) {
		if s.config.Verbose {
			log.Printf("[UDP-Block] Blocked connection to restricted internal IP %s", udpAddr.IP)
		}
		return
	}

	var once sync.Once
	closeBoth := func() {
		_ = udpConn.Close()
		_ = stream.Close()
	}

	idleTimeout := 60 * time.Second
	var wg sync.WaitGroup
	wg.Add(2)

	// Stream -> UDP
	go func() {
		defer wg.Done()
		defer once.Do(closeBoth)

		lenBuf := make([]byte, 2)
		for {
			_ = stream.SetReadDeadline(time.Now().Add(idleTimeout))
			if _, err := io.ReadFull(stream, lenBuf); err != nil {
				return
			}
			pktLen := int(binary.BigEndian.Uint16(lenBuf))
			if pktLen <= 0 || pktLen > 65535 {
				return
			}
			pkt := make([]byte, pktLen)
			if _, err := io.ReadFull(stream, pkt); err != nil {
				return
			}
			_ = udpConn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := udpConn.Write(pkt); err != nil {
				return
			}
		}
	}()

	// UDP -> Stream
	go func() {
		defer wg.Done()
		defer once.Do(closeBoth)

		buf := make([]byte, 65535)
		for {
			_ = udpConn.SetReadDeadline(time.Now().Add(idleTimeout))
			n, err := udpConn.Read(buf)
			if err != nil {
				return
			}
			if n > 0 {
				frame := make([]byte, 2+n)
				binary.BigEndian.PutUint16(frame[0:2], uint16(n))
				copy(frame[2:], buf[:n])
				_ = stream.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if _, err := stream.Write(frame); err != nil {
					return
				}
			}
		}
	}()

	wg.Wait()
}

// redirectToFallback handles active probing by transparently piping traffic to a real benign web server
func (s *Server) redirectToFallback(clientConn net.Conn, initialBytes []byte) {
	fallbackConn, err := net.DialTimeout("tcp", s.config.FallbackTarget, 5*time.Second)
	if err != nil {
		return
	}

	// Write initial peeked bytes to the real server
	if len(initialBytes) > 0 {
		if _, err := fallbackConn.Write(initialBytes); err != nil {
			fallbackConn.Close()
			return
		}
	}

	var once sync.Once
	closeBoth := func() {
		_ = fallbackConn.Close()
		_ = clientConn.Close()
	}

	// Transparent bridge
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer once.Do(closeBoth)
		buf := make([]byte, 32768)
		_, _ = io.CopyBuffer(fallbackConn, clientConn, buf)
	}()

	go func() {
		defer wg.Done()
		defer once.Do(closeBoth)
		buf := make([]byte, 32768)
		_, _ = io.CopyBuffer(clientConn, fallbackConn, buf)
	}()

	wg.Wait()
}
