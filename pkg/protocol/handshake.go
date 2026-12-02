package protocol

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	ALPNProtocol = "shadowstar/1"

	AuthTokenLen     = 32
	AuthTagLen       = 16
	AuthWindow       = 120    // seconds validity window for replay defense
	maxReplayEntries = 100000 // bound replay cache memory against DoS
	authDomainLabel  = "shadowstar-auth-v3"
	authAckByte      = 0x01
)

// ReplayDetector prevents replaying application-level auth tokens within AuthWindow.
type ReplayDetector struct {
	mu      sync.Mutex
	seen    map[[16]byte]int64 // map[ts(8)+salt(8)]unix_sec
	cleanup time.Time
}

var defaultReplayDetector = NewReplayDetector()

func NewReplayDetector() *ReplayDetector {
	return &ReplayDetector{
		seen: make(map[[16]byte]int64),
	}
}

// Reset clears seen history (useful for tests).
func (r *ReplayDetector) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = make(map[[16]byte]int64)
}

// CheckAndAdd checks if (ts, salt) was previously observed within AuthWindow.
func (r *ReplayDetector) CheckAndAdd(token []byte) bool {
	if len(token) != AuthTokenLen {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now().Unix()
	if time.Since(r.cleanup) > 30*time.Second || len(r.seen) >= maxReplayEntries {
		cutoff := now - AuthWindow
		for k, ts := range r.seen {
			if ts < cutoff {
				delete(r.seen, k)
			}
		}
		r.cleanup = time.Now()
	}

	if len(r.seen) >= maxReplayEntries {
		return false
	}

	var key [16]byte
	copy(key[:], token[0:16])
	if _, exists := r.seen[key]; exists {
		return false
	}
	r.seen[key] = now
	return true
}

// BuildAuthToken creates a 32-byte replay-protected application-level auth token.
func BuildAuthToken(masterKey []byte, timeOffsetSec int64) []byte {
	ts := uint64(time.Now().Unix() + timeOffsetSec)
	saltBytes := RandomBytes(8)
	salt := binary.BigEndian.Uint64(saltBytes)

	data := make([]byte, 16+len(authDomainLabel))
	binary.BigEndian.PutUint64(data[0:8], ts)
	binary.BigEndian.PutUint64(data[8:16], salt)
	copy(data[16:], authDomainLabel)

	tag := ComputeAuthTag(masterKey, data)

	token := make([]byte, AuthTokenLen)
	binary.BigEndian.PutUint64(token[0:8], ts)
	binary.BigEndian.PutUint64(token[8:16], salt)
	copy(token[16:32], tag[:AuthTagLen])
	return token
}

// VerifyAuthToken validates an application-level auth token against masterKey and replay window.
func VerifyAuthToken(token, masterKey []byte) bool {
	return VerifyAuthTokenInternal(token, masterKey, true)
}

// VerifyAuthTokenInternal allows toggling replay check for unit tests.
func VerifyAuthTokenInternal(token, masterKey []byte, checkReplay bool) bool {
	if len(token) != AuthTokenLen {
		return false
	}

	ts := binary.BigEndian.Uint64(token[0:8])
	salt := binary.BigEndian.Uint64(token[8:16])
	providedTag := token[16:32]

	now := uint64(time.Now().Unix())
	if ts > now+AuthWindow || ts < now-AuthWindow {
		return false
	}

	data := make([]byte, 16+len(authDomainLabel))
	binary.BigEndian.PutUint64(data[0:8], ts)
	binary.BigEndian.PutUint64(data[8:16], salt)
	copy(data[16:], authDomainLabel)

	if !VerifyAuthTag(masterKey, data, providedTag) {
		return false
	}

	if checkReplay {
		return defaultReplayDetector.CheckAndAdd(token)
	}
	return true
}

// BuildClientCertPool loads a CA certificate from PEM content or a file path.
// When empty, it returns nil so Go's crypto/tls uses the system root CAs.
func BuildClientCertPool(caCertPEMOrPath string) (*x509.CertPool, error) {
	trimmed := strings.TrimSpace(caCertPEMOrPath)
	if trimmed == "" {
		return nil, nil
	}

	var pemBytes []byte
	if strings.Contains(trimmed, "-----BEGIN CERTIFICATE-----") {
		pemBytes = []byte(trimmed)
	} else {
		var err error
		pemBytes, err = os.ReadFile(trimmed)
		if err != nil {
			return nil, fmt.Errorf("read ca_cert %q: %w", trimmed, err)
		}
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, errors.New("failed to parse PEM CA certificate")
	}
	return pool, nil
}

// LoadServerTLSConfig builds a standard TLS 1.3 server configuration from certificate/key files
// and optional client CA file for mTLS.
func LoadServerTLSConfig(certFile, keyFile, clientCAFile string) (*tls.Config, error) {
	if certFile == "" || keyFile == "" {
		return nil, errors.New("server TLS requires cert_file and key_file")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load server TLS keypair: %w", err)
	}

	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ALPNProtocol},
	}

	if strings.TrimSpace(clientCAFile) != "" {
		caPool, err := BuildClientCertPool(clientCAFile)
		if err != nil {
			return nil, fmt.Errorf("load client CA: %w", err)
		}
		cfg.ClientCAs = caPool
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return cfg, nil
}

// ClientTLSHandshakeAndAuth upgrades conn to standard verified TLS 1.3 (never skipping verification)
// and performs application-level client authentication over the encrypted tls.Conn.
func ClientTLSHandshakeAndAuth(conn net.Conn, serverName string, rootCAs *x509.CertPool, masterKey []byte, timeOffsetSec int64) (*tls.Conn, error) {
	if strings.TrimSpace(serverName) == "" {
		return nil, errors.New("tls server_name (SNI) is required for certificate verification")
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		RootCAs:    rootCAs,
		NextProtos: []string{ALPNProtocol},
		// InsecureSkipVerify is intentionally false: server certificate must be valid.
	}

	tlsConn := tls.Client(conn, tlsCfg)
	_ = tlsConn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("tls handshake failed: %w", err)
	}

	if proto := tlsConn.ConnectionState().NegotiatedProtocol; proto != ALPNProtocol {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("unexpected ALPN %q (expected %q)", proto, ALPNProtocol)
	}

	token := BuildAuthToken(masterKey, timeOffsetSec)
	if _, err := tlsConn.Write(token); err != nil {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("auth token write failed: %w", err)
	}

	var ack [1]byte
	if _, err := io.ReadFull(tlsConn, ack[:]); err != nil {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("auth ack read failed: %w", err)
	}
	_ = tlsConn.SetDeadline(time.Time{})

	if ack[0] != authAckByte {
		return nil, errors.New("server rejected client authentication")
	}

	return tlsConn, nil
}

// ServerTLSHandshakeAndAuth performs standard TLS 1.3 handshake and verifies the client's
// application-level auth token over the resulting tls.Conn.
func ServerTLSHandshakeAndAuth(conn net.Conn, tlsCfg *tls.Config, masterKey []byte) (*tls.Conn, error) {
	tlsConn := tls.Server(conn, tlsCfg)
	_ = tlsConn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("tls handshake failed: %w", err)
	}

	var token [AuthTokenLen]byte
	if _, err := io.ReadFull(tlsConn, token[:]); err != nil {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("auth token read failed: %w", err)
	}

	if !VerifyAuthToken(token[:], masterKey) {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, errors.New("client authentication failed")
	}

	if _, err := tlsConn.Write([]byte{authAckByte}); err != nil {
		_ = tlsConn.SetDeadline(time.Time{})
		return nil, fmt.Errorf("auth ack write failed: %w", err)
	}
	_ = tlsConn.SetDeadline(time.Time{})

	return tlsConn, nil
}
