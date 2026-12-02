package protocol

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"io"
)

const KeySize = 32

// ComputeAuthTag calculates an HMAC-SHA256 authentication tag.
func ComputeAuthTag(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

// VerifyAuthTag verifies an authentication tag in constant time.
func VerifyAuthTag(key, data, expectedTag []byte) bool {
	if len(expectedTag) < 16 {
		return false
	}
	computed := ComputeAuthTag(key, data)
	if len(computed) < len(expectedTag) {
		return false
	}
	return hmac.Equal(computed[:len(expectedTag)], expectedTag)
}

// NormalizeMasterKey normalizes raw master key strings into a 32-byte key.
func NormalizeMasterKey(rawKey string) (primaryKey []byte, legacyKey []byte) {
	cleanBytes := make([]byte, 0, len(rawKey))
	for i := 0; i < len(rawKey); i++ {
		c := rawKey[i]
		if c > ' ' && c <= '~' {
			cleanBytes = append(cleanBytes, c)
		}
	}
	if len(cleanBytes) == 0 {
		return make([]byte, KeySize), nil
	}

	// 64-char hex string -> 32-byte key
	if len(cleanBytes) == 64 {
		decoded := make([]byte, 32)
		isHex := true
		for i := 0; i < 32; i++ {
			hi := fromHexChar(cleanBytes[2*i])
			lo := fromHexChar(cleanBytes[2*i+1])
			if hi == 255 || lo == 255 {
				isHex = false
				break
			}
			decoded[i] = (hi << 4) | lo
		}
		if isHex {
			return decoded, nil
		}
	}

	if len(cleanBytes) == 32 {
		return cleanBytes, nil
	}

	// Derive fixed 32-byte key via SHA-256 for arbitrary-length passphrases.
	sum := sha256.Sum256(cleanBytes)
	return sum[:], nil
}

func fromHexChar(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10
	}
	return 255
}

// RandomBytes generates n cryptographically secure random bytes.
func RandomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = io.ReadFull(rand.Reader, b)
	return b
}
