package protocol

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"
)

// generateTestTLSConfig creates an ephemeral CA + server certificate for the given DNS names.
func generateTestTLSConfig(t *testing.T, dnsNames []string) (*tls.Config, string) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ShadowStar Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate server key: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}

	tlsCert := tls.Certificate{
		Certificate: [][]byte{srvDER},
		PrivateKey:  srvKey,
	}
	srvTLS := &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ALPNProtocol},
	}
	return srvTLS, string(caPEM)
}

func TestAuthTokenAndReplay(t *testing.T) {
	defaultReplayDetector.Reset()
	masterKey := []byte("01234567890123456789012345678901")

	token := BuildAuthToken(masterKey, 0)
	if len(token) != AuthTokenLen {
		t.Fatalf("expected token len %d, got %d", AuthTokenLen, len(token))
	}

	if !VerifyAuthToken(token, masterKey) {
		t.Fatalf("VerifyAuthToken failed for valid token")
	}
	// Replay must be rejected
	if VerifyAuthToken(token, masterKey) {
		t.Fatalf("VerifyAuthToken should have rejected replayed token")
	}

	wrongKey := []byte("wrongkeywrongkeywrongkeywrongkey")
	fresh := BuildAuthToken(masterKey, 0)
	if VerifyAuthTokenInternal(fresh, wrongKey, false) {
		t.Fatalf("VerifyAuthToken should have rejected wrong key")
	}

	// Expired token outside AuthWindow must be rejected
	expired := BuildAuthToken(masterKey, -(AuthWindow + 30))
	if VerifyAuthTokenInternal(expired, masterKey, false) {
		t.Fatalf("VerifyAuthToken should have rejected expired token")
	}
}

func TestFrameConn(t *testing.T) {
	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()

	conn1 := NewFrameConn(pipeA)
	conn2 := NewFrameConn(pipeB)

	testPayload := []byte("ShadowStar frame payload over TLS")
	errChan := make(chan error, 1)
	go func() {
		errChan <- conn1.WriteFrame(42, FrameData, testPayload)
	}()

	streamID, fType, payload, err := conn2.ReadFrame()
	if err != nil {
		t.Fatalf("ReadFrame failed: %v", err)
	}
	if wErr := <-errChan; wErr != nil {
		t.Fatalf("WriteFrame failed: %v", wErr)
	}

	if streamID != 42 {
		t.Errorf("Expected streamID 42, got %d", streamID)
	}
	if fType != FrameData {
		t.Errorf("Expected FrameData, got %d", fType)
	}
	if !bytes.Equal(payload, testPayload) {
		t.Errorf("Payload mismatch")
	}
}

func TestFrameConn_ManyFrames(t *testing.T) {
	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()

	conn1 := NewFrameConn(pipeA)
	conn2 := NewFrameConn(pipeB)

	const count = 200
	errChan := make(chan error, 1)
	go func() {
		for i := 0; i < count; i++ {
			msg := []byte(fmt.Sprintf("frame-%04d", i))
			if err := conn1.WriteFrame(uint32(i+1), FrameData, msg); err != nil {
				errChan <- err
				return
			}
		}
		errChan <- nil
	}()

	for i := 0; i < count; i++ {
		sid, fType, payload, err := conn2.ReadFrame()
		if err != nil {
			t.Fatalf("frame %d ReadFrame failed: %v", i, err)
		}
		if sid != uint32(i+1) || fType != FrameData {
			t.Fatalf("frame %d metadata mismatch: sid=%d type=%d", i, sid, fType)
		}
		expected := fmt.Sprintf("frame-%04d", i)
		if string(payload) != expected {
			t.Fatalf("frame %d payload mismatch: got %q, want %q", i, string(payload), expected)
		}
	}
	if err := <-errChan; err != nil {
		t.Fatalf("writer error: %v", err)
	}
}

func TestTLSHandshakeAndMuxOverVerifiedTLS(t *testing.T) {
	defaultReplayDetector.Reset()
	masterKey := []byte("01234567890123456789012345678901")
	srvTLS, caPEM := generateTestTLSConfig(t, []string{"vpn.example.test"})
	rootCAs, err := BuildClientCertPool(caPEM)
	if err != nil {
		t.Fatalf("BuildClientCertPool failed: %v", err)
	}

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	serverErr := make(chan error, 1)
	go func() {
		tlsSrv, err := ServerTLSHandshakeAndAuth(serverConn, srvTLS, masterKey)
		if err != nil {
			serverErr <- err
			return
		}
		defer tlsSrv.Close()

		fc := NewFrameConn(tlsSrv)
		sess := NewMuxSession(fc, tlsSrv, false)
		defer sess.Close()

		stream, err := sess.AcceptStream()
		if err != nil {
			serverErr <- err
			return
		}
		buf := make([]byte, 64)
		n, err := stream.Read(buf)
		if err != nil {
			serverErr <- err
			return
		}
		if string(buf[:n]) != "PING_OVER_TLS13" {
			serverErr <- fmt.Errorf("unexpected payload %q", string(buf[:n]))
			return
		}
		_, err = stream.Write([]byte("PONG_OVER_TLS13"))
		serverErr <- err
	}()

	tlsCli, err := ClientTLSHandshakeAndAuth(clientConn, "vpn.example.test", rootCAs, masterKey, 0)
	if err != nil {
		t.Fatalf("ClientTLSHandshakeAndAuth failed: %v", err)
	}
	defer tlsCli.Close()

	fc := NewFrameConn(tlsCli)
	sess := NewMuxSession(fc, tlsCli, true)
	defer sess.Close()

	stream, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream failed: %v", err)
	}
	if _, err := stream.Write([]byte("PING_OVER_TLS13")); err != nil {
		t.Fatalf("stream.Write failed: %v", err)
	}

	buf := make([]byte, 64)
	n, err := stream.Read(buf)
	if err != nil {
		t.Fatalf("stream.Read failed: %v", err)
	}
	if string(buf[:n]) != "PONG_OVER_TLS13" {
		t.Fatalf("unexpected reply %q", string(buf[:n]))
	}

	if err := <-serverErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

func TestTLSRejectsUntrustedCertAndWrongHostname(t *testing.T) {
	defaultReplayDetector.Reset()
	masterKey := []byte("01234567890123456789012345678901")
	srvTLS, caPEM := generateTestTLSConfig(t, []string{"vpn.example.test"})
	rootCAs, err := BuildClientCertPool(caPEM)
	if err != nil {
		t.Fatalf("BuildClientCertPool failed: %v", err)
	}

	// 1. Wrong hostname must fail standard TLS certificate verification
	c1, s1 := net.Pipe()
	go func() {
		_, _ = ServerTLSHandshakeAndAuth(s1, srvTLS, masterKey)
		s1.Close()
	}()
	if _, err := ClientTLSHandshakeAndAuth(c1, "wrong.example.test", rootCAs, masterKey, 0); err == nil {
		t.Fatalf("expected TLS verification to reject mismatched hostname")
	}
	c1.Close()

	// 2. Untrusted CA (system root pool) must reject self-signed/test CA cert
	c2, s2 := net.Pipe()
	go func() {
		_, _ = ServerTLSHandshakeAndAuth(s2, srvTLS, masterKey)
		s2.Close()
	}()
	if _, err := ClientTLSHandshakeAndAuth(c2, "vpn.example.test", nil, masterKey, 0); err == nil {
		t.Fatalf("expected TLS verification to reject untrusted CA")
	}
	c2.Close()

	// 3. Valid TLS cert but wrong application masterKey must be rejected by server
	wrongKey := []byte("wrongkeywrongkeywrongkeywrongkey")
	c3, s3 := net.Pipe()
	srvErr := make(chan error, 1)
	go func() {
		_, err := ServerTLSHandshakeAndAuth(s3, srvTLS, masterKey)
		srvErr <- err
		s3.Close()
	}()
	if _, err := ClientTLSHandshakeAndAuth(c3, "vpn.example.test", rootCAs, wrongKey, 0); err == nil {
		t.Fatalf("expected server to reject wrong client masterKey")
	}
	c3.Close()
	if err := <-srvErr; err == nil {
		t.Fatalf("expected ServerTLSHandshakeAndAuth to return error on wrong masterKey")
	}
}
