package server

import (
	"crypto/hmac"
	"crypto/mlkem"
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
	ListenAddr     string `json:"listen_addr"`
	MasterKey      string `json:"master_key"`      // 32-byte hex or plain string
	FallbackTarget string `json:"fallback_target"` // e.g. "www.microsoft.com:443"
	SNI            string `json:"sni"`             // expected SNI or allowed decoy
	Verbose        bool   `json:"verbose"`
}

// Server is the ShadowStar proxy server
type Server struct {
	config      *Config
	masterKey   []byte
	legacyKey   []byte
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
	if cfg.FallbackTarget == "" {
		cfg.FallbackTarget = "www.microsoft.com:443"
	}

	primaryKey, legacyKey := protocol.NormalizeMasterKey(cfg.MasterKey)

	return &Server{
		config:    cfg,
		masterKey: primaryKey,
		legacyKey: legacyKey,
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
		log.Printf("[ShadowStar-Server] UDP Transport active on %s (DTLS Camouflage)", s.config.ListenAddr)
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

	// Read initial TLS record header (5 bytes)
	header := make([]byte, 5)
	_ = clientConn.SetReadDeadline(time.Now().Add(7 * time.Second))
	if _, err := io.ReadFull(clientConn, header); err != nil {
		return
	}

	// Check if this looks like a TLS handshake (0x16 0x03 ...)
	isTLS := (header[0] == protocol.TLSRecordHandshake && header[1] == 0x03)
	if !isTLS {
		// Not TLS - redirect immediately to fallback decoy
		s.redirectToFallback(clientConn, header)
		return
	}

	recordLen := int(binary.BigEndian.Uint16(header[3:5]))
	if recordLen > 16384 {
		s.redirectToFallback(clientConn, header)
		return
	}

	body := make([]byte, recordLen)
	if _, err := io.ReadFull(clientConn, body); err != nil {
		s.redirectToFallback(clientConn, header)
		return
	}
	_ = clientConn.SetReadDeadline(time.Time{})

	fullHello := append(header, body...)
	parsed, err := protocol.ParseClientHello(fullHello)
	if err != nil || parsed == nil || len(parsed.ClientPub) != 32 {
		// Malformed or unknown TLS handshake -> Active Probing decoy redirect!
		s.redirectToFallback(clientConn, fullHello)
		return
	}

	// Verify authentication tag embedded in TLS SessionID (with legacy key fallback)
	activeKey := s.masterKey
	validAuth := protocol.VerifyAuthSessionID(parsed.SessionID, activeKey, parsed.ClientPub, parsed.SNI)
	if !validAuth && len(s.legacyKey) > 0 {
		if protocol.VerifyAuthSessionID(parsed.SessionID, s.legacyKey, parsed.ClientPub, parsed.SNI) {
			validAuth = true
			activeKey = s.legacyKey
		}
	}
	if !validAuth {
		if s.config.Verbose {
			log.Printf("[Probe-Shield] Active probe or unauthenticated TLS from %s (SNI: %s). Redirecting to %s",
				clientConn.RemoteAddr(), parsed.SNI, s.config.FallbackTarget)
		}
		s.redirectToFallback(clientConn, fullHello)
		return
	}

	// Authenticated client!
	if s.config.Verbose {
		log.Printf("[Auth-OK] Valid ShadowStar handshake from %s (SNI: %s)", clientConn.RemoteAddr(), parsed.SNI)
	}

	// Generate Server's Ephemeral X25519 Keypair
	serverPriv, serverPub, err := protocol.GenerateX25519KeyPair()
	if err != nil {
		log.Printf("[ShadowStar-Server] KeyGen error: %v", err)
		return
	}

	// Compute X25519 Shared Secret via ECDH
	x25519Shared, err := protocol.ComputeECDH(serverPriv, parsed.ClientPub)
	if err != nil {
		log.Printf("[ShadowStar-Server] ECDH error: %v", err)
		return
	}

	// Perform ML-KEM-768 encapsulation if client sent X25519MLKEM768 hybrid share
	sharedSecret := x25519Shared
	var mlkemCiphertext []byte
	serverKeyShare := serverPub
	if len(parsed.ClientMLKEMPub) == protocol.MLKEM768PubKeyLen {
		ek, err := mlkem.NewEncapsulationKey768(parsed.ClientMLKEMPub)
		if err != nil {
			s.redirectToFallback(clientConn, fullHello)
			return
		}
		var mlkemShared []byte
		mlkemShared, mlkemCiphertext = ek.Encapsulate()

		serverKeyShare = make([]byte, protocol.MLKEM768HybridServerShareLen)
		copy(serverKeyShare[:protocol.MLKEM768CiphertextLen], mlkemCiphertext)
		copy(serverKeyShare[protocol.MLKEM768CiphertextLen:], serverPub)

		sharedSecret = protocol.CombineHybridSharedSecret(mlkemShared, x25519Shared, parsed.ClientPub, parsed.ClientMLKEMPub, serverKeyShare)
	}

	// Derive Bidirectional Session Keys & Finished Keys bound to handshake transcript
	transcriptHash := protocol.ComputeTranscriptHash(parsed.SessionID, parsed.ClientPub, parsed.ClientMLKEMPub, serverKeyShare)
	clientKey, serverKey, clientIV, serverIV, err := protocol.DeriveSessionKeysWithTranscript(sharedSecret, activeKey, transcriptHash)
	if err != nil {
		log.Printf("[ShadowStar-Server] DeriveSessionKeys error: %v", err)
		return
	}
	clientFinishedKey, serverFinishedKey, err := protocol.DeriveFinishedKeys(sharedSecret, activeKey, transcriptHash)
	if err != nil {
		log.Printf("[ShadowStar-Server] DeriveFinishedKeys error: %v", err)
		return
	}

	// Send authenticated ServerHello + ChangeCipherSpec
	serverHello := protocol.BuildAuthenticatedServerHello(activeKey, serverPub, mlkemCiphertext, parsed.SessionID, parsed.ClientPub, parsed.ClientMLKEMPub)
	if _, err := clientConn.Write(serverHello); err != nil {
		log.Printf("[ShadowStar-Server] ServerHello write error: %v", err)
		return
	}

	// Initialize secure frame connection with TLS 1.3 ApplicationData record encapsulation
	frameConn, err := protocol.NewSecureFrameConn(clientConn, serverKey, serverIV, clientKey, clientIV)
	if err != nil {
		log.Printf("[ShadowStar-Server] FrameConn error: %v", err)
		return
	}
	frameConn.EncapsulateTLS = true

	// Send transcript-bound Server Finished MAC (mimics TLS 1.3 encrypted server flight)
	serverFinished := protocol.ComputeFinishedMAC(serverFinishedKey, "shadowstar-server-finished", transcriptHash)
	if err := frameConn.WriteFrame(0, protocol.FramePong, serverFinished); err != nil {
		return
	}

	// Wait for and verify client's transcript-bound Finished MAC
	_ = clientConn.SetReadDeadline(time.Now().Add(7 * time.Second))
	_, fType, finPayload, err := frameConn.ReadFrame()
	_ = clientConn.SetReadDeadline(time.Time{})
	expectedClientFinished := protocol.ComputeFinishedMAC(clientFinishedKey, "shadowstar-client-finished", transcriptHash)
	if err != nil || fType != protocol.FramePong || !hmac.Equal(finPayload, expectedClientFinished) {
		return
	}

	// Initialize multiplexing session
	muxSession := protocol.NewMuxSession(frameConn, clientConn, false)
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
