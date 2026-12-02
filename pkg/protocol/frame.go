package protocol

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
)

const (
	FrameOpen  byte = 0x01
	FrameData  byte = 0x02
	FrameClose byte = 0x03
	FramePing  byte = 0x04
	FramePong  byte = 0x05

	MaxPayloadSize = 32768
	frameHeaderLen = 7 // StreamID(4) + Type(1) + PayloadLen(2)
)

// FrameConn frames multiplexed protocol messages over an authenticated transport (such as tls.Conn).
// Encryption, integrity, and record framing are handled by the underlying TLS connection.
type FrameConn struct {
	conn    io.ReadWriter
	muWrite sync.Mutex
	muRead  sync.Mutex
}

// NewFrameConn creates a FrameConn over an io.ReadWriter (typically *tls.Conn).
func NewFrameConn(rw io.ReadWriter) *FrameConn {
	return &FrameConn{conn: rw}
}

// WriteFrame writes a multiplexed frame: StreamID(4) | Type(1) | PayloadLen(2) | Payload.
func (f *FrameConn) WriteFrame(streamID uint32, frameType byte, payload []byte) error {
	if len(payload) > MaxPayloadSize {
		return errors.New("payload exceeds maximum size")
	}

	f.muWrite.Lock()
	defer f.muWrite.Unlock()

	buf := make([]byte, frameHeaderLen+len(payload))
	binary.BigEndian.PutUint32(buf[0:4], streamID)
	buf[4] = frameType
	binary.BigEndian.PutUint16(buf[5:7], uint16(len(payload)))
	copy(buf[frameHeaderLen:], payload)

	_, err := f.conn.Write(buf)
	return err
}

// ReadFrame reads the next multiplexed frame from the underlying connection.
func (f *FrameConn) ReadFrame() (streamID uint32, frameType byte, payload []byte, err error) {
	f.muRead.Lock()
	defer f.muRead.Unlock()

	var hdr [frameHeaderLen]byte
	if _, err := io.ReadFull(f.conn, hdr[:]); err != nil {
		return 0, 0, nil, err
	}

	streamID = binary.BigEndian.Uint32(hdr[0:4])
	frameType = hdr[4]
	payloadLen := int(binary.BigEndian.Uint16(hdr[5:7]))
	if payloadLen > MaxPayloadSize {
		return 0, 0, nil, errors.New("frame payload length out of bounds")
	}

	if payloadLen == 0 {
		return streamID, frameType, nil, nil
	}

	payload = make([]byte, payloadLen)
	if _, err := io.ReadFull(f.conn, payload); err != nil {
		return 0, 0, nil, err
	}

	return streamID, frameType, payload, nil
}
