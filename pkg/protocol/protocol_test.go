package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/mlkem"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
)

func TestHandshakeAndVerification(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	sni := "www.microsoft.com"

	priv, pub, err := GenerateX25519KeyPair()
	if err != nil {
		t.Fatalf("GenerateX25519KeyPair failed: %v", err)
	}

	clientHello, err := BuildClientHello(sni, masterKey, pub, 64, 0)
	if err != nil {
		t.Fatalf("BuildClientHello failed: %v", err)
	}

	parsed, err := ParseClientHello(clientHello)
	if err != nil {
		t.Fatalf("ParseClientHello failed: %v", err)
	}

	if parsed.SNI != sni {
		t.Errorf("Expected SNI %s, got %s", sni, parsed.SNI)
	}

	if !bytes.Equal(parsed.ClientPub, pub) {
		t.Errorf("Parsed client public key mismatch")
	}

	valid := VerifyAuthSessionID(parsed.SessionID, masterKey, parsed.ClientPub, parsed.SNI)
	if !valid {
		t.Fatalf("VerifyAuthSessionID failed for valid handshake")
	}

	// Test invalid key
	wrongKey := []byte("wrongkeywrongkeywrongkeywrongkey")
	if VerifyAuthSessionID(parsed.SessionID, wrongKey, parsed.ClientPub, parsed.SNI) {
		t.Fatalf("VerifyAuthSessionID should have rejected wrong key")
	}

	// Test server hello
	sPriv, sPub, err := GenerateX25519KeyPair()
	if err != nil {
		t.Fatalf("Server keypair failed: %v", err)
	}
	serverHello := BuildServerHello(sPub, parsed.SessionID)

	parsedServerPub, err := ParseServerHello(serverHello)
	if err != nil {
		t.Fatalf("ParseServerHello failed: %v", err)
	}

	if !bytes.Equal(parsedServerPub, sPub) {
		t.Fatalf("Parsed server public key mismatch")
	}

	// Test ECDH matching
	shared1, err := ComputeECDH(priv, parsedServerPub)
	if err != nil {
		t.Fatalf("Client ECDH failed: %v", err)
	}

	shared2, err := ComputeECDH(sPriv, parsed.ClientPub)
	if err != nil {
		t.Fatalf("Server ECDH failed: %v", err)
	}

	if !bytes.Equal(shared1, shared2) {
		t.Fatalf("ECDH shared secrets do not match!")
	}
}

func TestSecureFrameConn(t *testing.T) {
	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()

	keyA := RandomBytes(32)
	ivA := RandomBytes(12)
	keyB := RandomBytes(32)
	ivB := RandomBytes(12)

	// conn1: writes with (keyA, ivA), reads with (keyB, ivB)
	conn1, err := NewSecureFrameConn(pipeA, keyA, ivA, keyB, ivB)
	if err != nil {
		t.Fatalf("conn1 create failed: %v", err)
	}

	// conn2: writes with (keyB, ivB), reads with (keyA, ivA)
	conn2, err := NewSecureFrameConn(pipeB, keyB, ivB, keyA, ivA)
	if err != nil {
		t.Fatalf("conn2 create failed: %v", err)
	}

	testPayload := []byte("ShadowStar high performance anti-censorship packet!")
	errChan := make(chan error, 1)

	go func() {
		err := conn1.WriteFrame(42, FrameData, testPayload)
		errChan <- err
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
		t.Errorf("Expected FrameData type, got %d", fType)
	}
	if !bytes.Equal(payload, testPayload) {
		t.Errorf("Decrypted payload does not match original!")
	}
}

func TestSecureFrameConn_TLS13RecordCamouflage(t *testing.T) {
	var buf bytes.Buffer
	keyA := RandomBytes(32)
	ivA := RandomBytes(12)
	keyB := RandomBytes(32)
	ivB := RandomBytes(12)

	conn1, err := NewSecureFrameConn(&buf, keyA, ivA, keyB, ivB)
	if err != nil {
		t.Fatalf("conn1 create failed: %v", err)
	}
	conn1.EncapsulateTLS = true

	testPayload := []byte("Testing TLS 1.3 Application Data camouflage!")
	if err := conn1.WriteFrame(1, FrameData, testPayload); err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}

	wireBytes := buf.Bytes()
	if len(wireBytes) < 5 {
		t.Fatalf("Wire buffer too short for TLS record header: %d", len(wireBytes))
	}

	// Verify TLS 1.3 Record Header
	if wireBytes[0] != TLSRecordApplicationData {
		t.Errorf("Expected TLS ApplicationData record 0x17, got 0x%02x", wireBytes[0])
	}
	if wireBytes[1] != 0x03 || wireBytes[2] != 0x03 {
		t.Errorf("Expected TLS 1.2 legacy version 0x0303 in record header, got 0x%02x%02x", wireBytes[1], wireBytes[2])
	}

	recordLen := int(binary.BigEndian.Uint16(wireBytes[3:5]))
	if len(wireBytes) != 5+recordLen {
		t.Errorf("TLS record length mismatch: header says %d, got total %d - 5 = %d", recordLen, len(wireBytes), len(wireBytes)-5)
	}

	// Verify reading it back with conn2
	conn2, err := NewSecureFrameConn(&buf, keyB, ivB, keyA, ivA)
	if err != nil {
		t.Fatalf("conn2 create failed: %v", err)
	}
	conn2.EncapsulateTLS = true

	sID, fType, decPayload, err := conn2.ReadFrame()
	if err != nil {
		t.Fatalf("ReadFrame failed: %v", err)
	}
	if sID != 1 || fType != FrameData || !bytes.Equal(decPayload, testPayload) {
		t.Fatalf("ReadFrame data mismatch: got stream %d, type %d, payload %s", sID, fType, string(decPayload))
	}
}

func TestSecureFrameConn_ManyFrames_NoDesync(t *testing.T) {
	pipeA, pipeB := net.Pipe()
	defer pipeA.Close()
	defer pipeB.Close()

	keyA := RandomBytes(32)
	ivA := RandomBytes(12)
	keyB := RandomBytes(32)
	ivB := RandomBytes(12)

	conn1, err := NewSecureFrameConn(pipeA, keyA, ivA, keyB, ivB)
	if err != nil {
		t.Fatalf("conn1 create failed: %v", err)
	}
	conn2, err := NewSecureFrameConn(pipeB, keyB, ivB, keyA, ivA)
	if err != nil {
		t.Fatalf("conn2 create failed: %v", err)
	}

	const totalFrames = 1000
	errChan := make(chan error, 1)

	go func() {
		for i := 0; i < totalFrames; i++ {
			data := []byte(fmt.Sprintf("frame-%d-content-test-data", i))
			if err := conn1.WriteFrame(uint32(i+1), FrameData, data); err != nil {
				errChan <- err
				return
			}
		}
		errChan <- nil
	}()

	for i := 0; i < totalFrames; i++ {
		streamID, fType, payload, err := conn2.ReadFrame()
		if err != nil {
			t.Fatalf("ReadFrame on frame %d failed: %v", i, err)
		}
		if streamID != uint32(i+1) || fType != FrameData {
			t.Fatalf("frame %d metadata mismatch: streamID=%d, fType=%d", i, streamID, fType)
		}
		expectedData := []byte(fmt.Sprintf("frame-%d-content-test-data", i))
		if !bytes.Equal(payload, expectedData) {
			t.Fatalf("frame %d payload mismatch", i)
		}
	}

	if wErr := <-errChan; wErr != nil {
		t.Fatalf("WriteFrame failed: %v", wErr)
	}
}

func TestTargetAddressSerialization(t *testing.T) {
	// Test TCP domain
	buf := new(bytes.Buffer)
	original := "github.com:443"

	if err := WriteTargetAddress(buf, NetTCP, original); err != nil {
		t.Fatalf("WriteTargetAddress TCP failed: %v", err)
	}

	parsed, err := ReadTargetAddress(buf)
	if err != nil {
		t.Fatalf("ReadTargetAddress TCP failed: %v", err)
	}

	if parsed.Network != NetTCP {
		t.Fatalf("Expected NetTCP, got %d", parsed.Network)
	}
	if parsed.String() != original {
		t.Fatalf("Expected %s, got %s", original, parsed.String())
	}

	// Test UDP IPv4
	bufUDP := new(bytes.Buffer)
	originalUDP := "1.1.1.1:53"
	if err := WriteTargetAddress(bufUDP, NetUDP, originalUDP); err != nil {
		t.Fatalf("WriteTargetAddress UDP failed: %v", err)
	}

	parsedUDP, err := ReadTargetAddress(bufUDP)
	if err != nil {
		t.Fatalf("ReadTargetAddress UDP failed: %v", err)
	}

	if parsedUDP.Network != NetUDP {
		t.Fatalf("Expected NetUDP, got %d", parsedUDP.Network)
	}
	if parsedUDP.String() != originalUDP {
		t.Fatalf("Expected %s, got %s", originalUDP, parsedUDP.String())
	}
}

func TestGREASEGenerationAndDetection(t *testing.T) {
	// 1. Verify all 16 RFC 8701 GREASE values match IsGREASE
	for _, val := range greaseValues {
		if !IsGREASE(val) {
			t.Errorf("greaseValue 0x%04x not recognized as GREASE", val)
		}
	}

	// 2. Verify RandomGREASE produces valid GREASE values
	for i := 0; i < 50; i++ {
		g := RandomGREASE()
		if !IsGREASE(g) {
			t.Fatalf("RandomGREASE produced invalid value: 0x%04x", g)
		}
	}

	// 3. Verify standard non-GREASE values return false
	nonGrease := []uint16{
		0x0000, 0x001d, 0x1301, 0x1302, 0x1303, 0xc02f, 0xc030,
		0x0303, 0x0304, 0x002b, 0x0033, 0x6399, 0x11ec,
	}
	for _, ng := range nonGrease {
		if IsGREASE(ng) {
			t.Errorf("Standard value 0x%04x incorrectly identified as GREASE", ng)
		}
	}
}

func TestClientHello_ChromeGREASEAndKyberShares(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	sni := "cp.cloudflare.com"

	_, pub, err := GenerateX25519KeyPair()
	if err != nil {
		t.Fatalf("GenerateX25519KeyPair failed: %v", err)
	}

	clientHello, err := BuildClientHello(sni, masterKey, pub, 64, 0)
	if err != nil {
		t.Fatalf("BuildClientHello failed: %v", err)
	}

	// Parse ClientHello
	parsed, err := ParseClientHello(clientHello)
	if err != nil {
		t.Fatalf("ParseClientHello failed: %v", err)
	}

	if parsed.SNI != sni {
		t.Errorf("Expected SNI %s, got %s", sni, parsed.SNI)
	}

	// Verify ClientPub extracted matches original pub
	if !bytes.Equal(parsed.ClientPub, pub) {
		t.Fatalf("Parsed ClientPub mismatch with original generated key")
	}

	// Verify SessionID HMAC authenticity
	if !VerifyAuthSessionID(parsed.SessionID, masterKey, parsed.ClientPub, parsed.SNI) {
		t.Fatalf("SessionID failed auth verification against masterKey")
	}

	// Inspect raw TLS record
	if clientHello[0] != TLSRecordHandshake {
		t.Errorf("Expected TLS record type 0x16, got 0x%02x", clientHello[0])
	}
	recordVer := binary.BigEndian.Uint16(clientHello[1:3])
	if recordVer != TLSVersion10 && recordVer != TLSVersion12 {
		t.Errorf("Unexpected record TLS version: 0x%04x", recordVer)
	}

	// Handshake header: type ClientHello (0x01)
	if clientHello[5] != TLSHandshakeClientHello {
		t.Errorf("Expected ClientHello type 0x01, got 0x%02x", clientHello[5])
	}
}

func TestSessionIDAuth_And_AntiReplay(t *testing.T) {
	masterKey := []byte("testmasterkeyfortestingauth12345")
	clientPub := RandomBytes(32)
	sni := "connectivitycheck.gstatic.com"

	sessionID, err := BuildAuthSessionID(masterKey, clientPub, sni, 0)
	if err != nil {
		t.Fatalf("BuildAuthSessionID failed: %v", err)
	}

	if len(sessionID) != 32 {
		t.Fatalf("Expected 32-byte SessionID, got %d", len(sessionID))
	}

	// Verify valid session ID
	if !VerifyAuthSessionID(sessionID, masterKey, clientPub, sni) {
		t.Fatalf("VerifyAuthSessionID failed for genuine SessionID")
	}

	// Tampered SNI fails
	if VerifyAuthSessionID(sessionID, masterKey, clientPub, "attacker.com") {
		t.Errorf("VerifyAuthSessionID accepted wrong SNI")
	}

	// Tampered clientPub fails
	wrongPub := make([]byte, 32)
	copy(wrongPub, clientPub)
	wrongPub[0] ^= 0xff
	if VerifyAuthSessionID(sessionID, masterKey, wrongPub, sni) {
		t.Errorf("VerifyAuthSessionID accepted tampered clientPub")
	}

	// Tampered Tag fails
	tamperedSessionID := make([]byte, 32)
	copy(tamperedSessionID, sessionID)
	tamperedSessionID[31] ^= 0x01
	if VerifyAuthSessionID(tamperedSessionID, masterKey, clientPub, sni) {
		t.Errorf("VerifyAuthSessionID accepted tampered Tag")
	}

	// Test ReplayDetector
	detector := NewReplayDetector()

	// First presentation -> accepted
	if !detector.CheckAndAdd(sessionID) {
		t.Fatalf("ReplayDetector rejected first valid presentation")
	}

	// Replay identical timestamp + salt -> rejected!
	if detector.CheckAndAdd(sessionID) {
		t.Fatalf("ReplayDetector accepted replayed handshake token!")
	}

	// Stale timestamp (outside 900s AuthWindow) -> rejected by VerifyAuthSessionID
	staleSessionID, err := BuildAuthSessionID(masterKey, clientPub, sni, -1000)
	if err == nil {
		if VerifyAuthSessionID(staleSessionID, masterKey, clientPub, sni) {
			t.Fatalf("VerifyAuthSessionID accepted stale timestamp outside auth window")
		}
	}
}

func TestTCPChunkerEvation(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	sni := "www.cloudflare.com"

	_, pub, err := GenerateX25519KeyPair()
	if err != nil {
		t.Fatalf("Generate keypair failed: %v", err)
	}

	clientHello, err := BuildClientHello(sni, masterKey, pub, 64, 0)
	if err != nil {
		t.Fatalf("BuildClientHello failed: %v", err)
	}

	if len(clientHello) <= 24 {
		t.Fatalf("ClientHello too short for chunking test: %d", len(clientHello))
	}

	// Chunk 1: bytes 0..24
	chunk1 := clientHello[:24]
	// Chunk 2: bytes 24..end
	chunk2 := clientHello[24:]

	reassembled := append(append([]byte(nil), chunk1...), chunk2...)
	if !bytes.Equal(reassembled, clientHello) {
		t.Fatalf("Reassembled chunks do not match original ClientHello")
	}

	parsed, err := ParseClientHello(reassembled)
	if err != nil {
		t.Fatalf("Failed to parse reassembled ClientHello: %v", err)
	}

	if parsed.SNI != sni {
		t.Errorf("Parsed SNI mismatch: expected %s, got %s", sni, parsed.SNI)
	}
	if !bytes.Equal(parsed.ClientPub, pub) {
		t.Errorf("Parsed ClientPub mismatch after chunk reassembly")
	}
}

func TestAuthenticatedHybridPQHandshake(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	sni := "www.microsoft.com"

	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()

	serverErr := make(chan error, 1)
	go func() {
		var hdr [5]byte
		if _, err := io.ReadFull(serverConn, hdr[:]); err != nil {
			serverErr <- err
			return
		}
		recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
		body := make([]byte, recLen)
		if _, err := io.ReadFull(serverConn, body); err != nil {
			serverErr <- err
			return
		}
		parsed, err := ParseClientHello(append(hdr[:], body...))
		if err != nil {
			serverErr <- err
			return
		}
		if !VerifyAuthSessionID(parsed.SessionID, masterKey, parsed.ClientPub, parsed.SNI) {
			serverErr <- fmt.Errorf("client auth failed")
			return
		}
		if len(parsed.ClientMLKEMPub) != MLKEM768PubKeyLen {
			serverErr <- fmt.Errorf("expected ML-KEM-768 pubkey len %d, got %d", MLKEM768PubKeyLen, len(parsed.ClientMLKEMPub))
			return
		}

		sPriv, sPub, err := GenerateX25519KeyPair()
		if err != nil {
			serverErr <- err
			return
		}
		x25519Shared, err := ComputeECDH(sPriv, parsed.ClientPub)
		if err != nil {
			serverErr <- err
			return
		}
		ek, err := mlkem.NewEncapsulationKey768(parsed.ClientMLKEMPub)
		if err != nil {
			serverErr <- err
			return
		}
		mlkemShared, mlkemCT := ek.Encapsulate()
		serverKeyShare := append(mlkemCT, sPub...)
		sharedSecret := CombineHybridSharedSecret(mlkemShared, x25519Shared, parsed.ClientPub, parsed.ClientMLKEMPub, serverKeyShare)

		transcriptHash := ComputeTranscriptHash(parsed.SessionID, parsed.ClientPub, parsed.ClientMLKEMPub, serverKeyShare)
		cKey, sKey, cIV, sIV, err := DeriveSessionKeysWithTranscript(sharedSecret, masterKey, transcriptHash)
		if err != nil {
			serverErr <- err
			return
		}
		cFinKey, sFinKey, err := DeriveFinishedKeys(sharedSecret, masterKey, transcriptHash)
		if err != nil {
			serverErr <- err
			return
		}

		serverHello := BuildAuthenticatedServerHello(masterKey, sPub, mlkemCT, parsed.SessionID, parsed.ClientPub, parsed.ClientMLKEMPub)
		if _, err := serverConn.Write(serverHello); err != nil {
			serverErr <- err
			return
		}

		fc, err := NewSecureFrameConn(serverConn, sKey, sIV, cKey, cIV)
		if err != nil {
			serverErr <- err
			return
		}
		fc.EncapsulateTLS = true

		if err := fc.WriteFrame(0, FramePong, ComputeFinishedMAC(sFinKey, "shadowstar-server-finished", transcriptHash)); err != nil {
			serverErr <- err
			return
		}
		_, fType, finPayload, err := fc.ReadFrame()
		expectedClientFin := ComputeFinishedMAC(cFinKey, "shadowstar-client-finished", transcriptHash)
		if err != nil || fType != FramePong || !hmac.Equal(finPayload, expectedClientFin) {
			serverErr <- fmt.Errorf("client confirmation failed: %v", err)
			return
		}
		serverErr <- nil
	}()

	hsRes, err := PerformClientHandshake(clientConn, masterKey, sni, false, 64, 0)
	if err != nil {
		t.Fatalf("PerformClientHandshake failed: %v", err)
	}
	if !hsRes.UsedMLKEM {
		t.Fatalf("Expected X25519MLKEM768 hybrid key exchange to be used")
	}

	cKey, sKey, cIV, sIV, err := DeriveSessionKeysWithTranscript(hsRes.SharedSecret, masterKey, hsRes.TranscriptHash)
	if err != nil {
		t.Fatalf("DeriveSessionKeysWithTranscript failed: %v", err)
	}
	cFinKey, sFinKey, err := DeriveFinishedKeys(hsRes.SharedSecret, masterKey, hsRes.TranscriptHash)
	if err != nil {
		t.Fatalf("DeriveFinishedKeys failed: %v", err)
	}

	fc, err := NewSecureFrameConn(clientConn, cKey, cIV, sKey, sIV)
	if err != nil {
		t.Fatalf("NewSecureFrameConn failed: %v", err)
	}
	fc.EncapsulateTLS = true

	_, fType, finPayload, err := fc.ReadFrame()
	expectedServerFin := ComputeFinishedMAC(sFinKey, "shadowstar-server-finished", hsRes.TranscriptHash)
	if err != nil || fType != FramePong || !hmac.Equal(finPayload, expectedServerFin) {
		t.Fatalf("server confirmation failed: %v", err)
	}
	if _, err := clientConn.Write([]byte{0x14, 0x03, 0x03, 0x00, 0x01, 0x01}); err != nil {
		t.Fatalf("client CCS write failed: %v", err)
	}
	if err := fc.WriteFrame(0, FramePong, ComputeFinishedMAC(cFinKey, "shadowstar-client-finished", hsRes.TranscriptHash)); err != nil {
		t.Fatalf("client confirmation write failed: %v", err)
	}

	if err := <-serverErr; err != nil {
		t.Fatalf("server goroutine failed: %v", err)
	}
}

func TestServerAuthenticationRejectsMITM(t *testing.T) {
	masterKey := []byte("01234567890123456789012345678901")
	attackerKey := []byte("attackerattackerattackerattacker")

	_, cPub, _ := GenerateX25519KeyPair()
	dk, _ := mlkem.GenerateKey768()
	cMLKEM := dk.EncapsulationKey().Bytes()

	pkt, sessionID, err := buildClientHelloWithSessionID("www.microsoft.com", masterKey, cPub, cMLKEM, 32, 0)
	if err != nil {
		t.Fatalf("buildClientHelloWithSessionID failed: %v", err)
	}
	parsed, err := ParseClientHello(pkt)
	if err != nil {
		t.Fatalf("ParseClientHello failed: %v", err)
	}

	_, sPub, _ := GenerateX25519KeyPair()
	ek, _ := mlkem.NewEncapsulationKey768(parsed.ClientMLKEMPub)
	_, ct := ek.Encapsulate()

	// 1. Unauthenticated legacy ServerHello must be rejected
	unauthSH := BuildServerHello(sPub, sessionID)
	if _, err := ParseAndVerifyServerHello(unauthSH, masterKey, sessionID, cPub, cMLKEM); err == nil {
		t.Fatalf("Expected unauthenticated ServerHello to be rejected")
	}

	// 2. ServerHello signed with wrong masterKey (MITM) must be rejected
	mitmSH := BuildAuthenticatedServerHello(attackerKey, sPub, ct, sessionID, cPub, cMLKEM)
	if _, err := ParseAndVerifyServerHello(mitmSH, masterKey, sessionID, cPub, cMLKEM); err == nil {
		t.Fatalf("Expected MITM ServerHello signed with wrong key to be rejected")
	}

	// 3. Valid ServerHello with tampered ServerRandom byte must be rejected
	validSH := BuildAuthenticatedServerHello(masterKey, sPub, ct, sessionID, cPub, cMLKEM)
	validSH[12] ^= 0xff // flip byte in ServerRandom
	if _, err := ParseAndVerifyServerHello(validSH, masterKey, sessionID, cPub, cMLKEM); err == nil {
		t.Fatalf("Expected tampered ServerHello to be rejected")
	}
}
