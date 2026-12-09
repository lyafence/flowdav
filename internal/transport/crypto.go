package transport

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/lyafence/flowdav/internal/logger"
)

const (
	compressFlagNone    = 0x00
	compressFlagGzip    = 0x01
	compressFlagPadding = 0x02 // authenticated padding frame: clean end of stream
	compressMinBytes    = 256  // minimum raw payload to bother compressing
)

// CryptoConfig holds the AES-256-GCM encryption key and HMAC-SHA256 key.
// Must be passed by pointer — contains sync.Once and must not be copied.
type CryptoConfig struct {
	EncKey  []byte
	HMacKey []byte

	aead     cipher.AEAD
	aeadOnce sync.Once
	aeadErr  error
}

func (c *CryptoConfig) getAEAD() (cipher.AEAD, error) {
	c.aeadOnce.Do(func() {
		block, err := aes.NewCipher(c.EncKey)
		if err != nil {
			c.aeadErr = err
			return
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			c.aeadErr = err
			return
		}
		c.aead = gcm
	})
	if c.aeadErr != nil {
		return nil, c.aeadErr
	}
	return c.aead, nil
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func gzipDecompress(data []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, int64(MaxMessageSize)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxMessageSize {
		return nil, fmt.Errorf("decompressed payload exceeds max message size")
	}
	return b, nil
}

// encodeWithCrypto encrypts and writes the envelope to the writer.
// If gw is non-nil, it is reused for gzip compression; otherwise a fresh
// gzip.Writer is allocated for each compressible payload.
// Payloads ≥256 bytes are gzip-compressed before encryption; the flag byte
// tells the decoder whether to gunzip.
func (e *Envelope) encodeWithCrypto(w io.Writer, cfg *CryptoConfig, gw *gzip.Writer, aad []byte) error {
	data, err := e.MarshalBinary()
	if err != nil {
		return err
	}

	if cfg == nil {
		_, err = w.Write(data)
		return err
	}

	// Compress (if beneficial) and prepend a 1-byte flag
	var payload []byte
	if len(data) >= compressMinBytes {
		if gw == nil {
			compressed, cerr := gzipCompress(data)
			if cerr != nil {
				return cerr
			}
			if len(compressed) < len(data) {
				payload = append([]byte{compressFlagGzip}, compressed...)
				logger.Debug("Crypto: compressed %d → %d bytes", len(data), len(compressed))
			}
		} else {
			var compressedBuf bytes.Buffer
			gw.Reset(&compressedBuf)
			if _, err := gw.Write(data); err != nil {
				return err
			}
			if err := gw.Close(); err != nil {
				return err
			}
			if compressedBuf.Len() < len(data) {
				compressed := compressedBuf.Bytes()
				payload = append([]byte{compressFlagGzip}, compressed...)
				logger.Debug("Crypto: compressed %d → %d bytes", len(data), len(compressed))
			}
		}
	}
	if payload == nil {
		payload = append([]byte{compressFlagNone}, data...)
	}

	gcm, err := cfg.getAEAD()
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	// aad binds the frame to its file (direction + random name): a frame
	// copied to another file or reflected to the other direction fails to
	// decrypt even though the keys match.
	ciphertext := gcm.Seal(nonce, nonce, payload, aad)

	h := hmac.New(sha256.New, cfg.HMacKey)
	h.Write(ciphertext)
	hmacBytes := h.Sum(nil)

	lenBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(lenBuf, uint32(len(ciphertext)))
	if _, err := w.Write(lenBuf); err != nil {
		return err
	}
	if _, err := w.Write(ciphertext); err != nil {
		return err
	}
	if _, err := w.Write(hmacBytes); err != nil {
		return err
	}
	logger.Debug("Crypto: encoded envelope %s seq=%d (%d bytes)", e.SessionID, e.Seq, len(data))
	return nil
}

// DefaultMaxMessageSize is the default maximum envelope payload size.
const DefaultMaxMessageSize = 16 * 1024 * 1024

// MaxMessageSize is the maximum envelope payload size (OOM prevention).
// Set once at startup. Read-only afterwards.
var MaxMessageSize = DefaultMaxMessageSize

// decodeEnvelopeWithCrypto reads and decrypts an envelope from the reader.
// If gr is non-nil, it is reused for gzip decompression; otherwise a fresh
// gzip.Reader is allocated for each compressed payload.
func decodeEnvelopeWithCrypto(r io.Reader, cfg *CryptoConfig, gr *gzip.Reader, aad []byte) (*Envelope, error) {
	if cfg == nil {
		// No crypto: unmarshal directly from the reader
		env := &Envelope{}
		if err := env.Decode(r); err != nil {
			return nil, err
		}
		return env, nil
	}

	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(r, lenBuf); err != nil {
		return nil, err
	}
	dataLen := binary.BigEndian.Uint32(lenBuf)

	// Validate dataLen to prevent overflow and OOM. Compare as uint32 before
	// converting to int so 32-bit builds cannot bypass the check via sign wrap.
	if dataLen > uint32(MaxMessageSize) {
		return nil, fmt.Errorf("message too large: %d bytes (max %d)", dataLen, MaxMessageSize)
	}
	if dataLen < 32 {
		return nil, fmt.Errorf("message too small: %d bytes (min 32 for HMAC)", dataLen)
	}

	totalLen := dataLen + 32 // HMAC-SHA256 is 32 bytes
	// Check for uint32 overflow
	if totalLen < dataLen {
		return nil, fmt.Errorf("invalid data length: overflow")
	}
	data := make([]byte, totalLen)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	ciphertext := data[:dataLen]
	hmacReceived := data[dataLen:]

	// Verify HMAC
	h := hmac.New(sha256.New, cfg.HMacKey)
	h.Write(ciphertext)
	hmacExpected := h.Sum(nil)
	if !hmac.Equal(hmacExpected, hmacReceived) {
		return nil, fmt.Errorf("HMAC verification failed")
	}

	// Decrypt
	gcm, err := cfg.getAEAD()
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, fmt.Errorf("ciphertext too short for nonce: %d < %d", len(ciphertext), nonceSize)
	}
	nonce := ciphertext[:nonceSize]
	ciphertext = ciphertext[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, err
	}
	if len(plaintext) == 0 {
		return nil, errors.New("empty plaintext")
	}

	var wire []byte
	switch plaintext[0] {
	case compressFlagGzip:
		if gr == nil {
			wire, err = gzipDecompress(plaintext[1:])
		} else {
			if err := gr.Reset(bytes.NewReader(plaintext[1:])); err != nil {
				return nil, fmt.Errorf("gzip reset error: %w", err)
			}
			wire, err = io.ReadAll(io.LimitReader(gr, int64(MaxMessageSize)+1))
		}
		if err != nil {
			return nil, fmt.Errorf("decompress error: %w", err)
		}
		if len(wire) > MaxMessageSize {
			return nil, fmt.Errorf("decompressed payload exceeds max message size")
		}
	case compressFlagNone:
		wire = plaintext[1:]
	case compressFlagPadding:
		// Authenticated tail padding: the rest of the file is random bytes.
		// Treat it as a clean end of stream instead of a decode error.
		return nil, io.EOF
	default:
		return nil, fmt.Errorf("unknown compression flag: 0x%02X", plaintext[0])
	}

	env := &Envelope{}
	if _, err := env.UnmarshalBinary(wire); err != nil {
		return nil, err
	}
	return env, nil
}

// writePaddingFrame brings the file to a bucket boundary with one authenticated
// frame that the decoder reads as a clean io.EOF.
func writePaddingFrame(w *bytes.Buffer, cfg *CryptoConfig, bucket, maxSize int, aad []byte) error {
	if cfg == nil || bucket <= 0 {
		return nil
	}
	cur := w.Len()
	if cur >= maxSize {
		return nil
	}
	gcm, err := cfg.getAEAD()
	if err != nil {
		return err
	}
	// length prefix + nonce + flag byte + GCM tag + HMAC
	overhead := 4 + gcm.NonceSize() + 1 + gcm.Overhead() + sha256.Size

	target := bucket - (cur % bucket)
	var r [1]byte
	if _, err := rand.Read(r[:]); err != nil {
		return err
	}
	target += int(r[0]) // random slack breaks exact bucket alignment
	if target < overhead {
		// Tiny bucket: jump to the first boundary where a frame fits. Staying
		// on a bucket multiple keeps the size hiding intact.
		target += (overhead - target + bucket - 1) / bucket * bucket
	}
	if cur+target > maxSize {
		target = maxSize - cur
	}
	// The decoder rejects ciphertext shorter than 32 bytes, and the ciphertext
	// is nonce(12) + flag(1) + padLen + tag(16) = 29 + padLen: at least 3
	// padding bytes are required for the frame to be readable at all.
	const minPadLen = 3
	padLen := target - overhead
	if padLen < minPadLen {
		need := minPadLen - padLen
		padLen += (need + bucket - 1) / bucket * bucket
		if cur+overhead+padLen > maxSize {
			return nil
		}
	}

	plaintext := make([]byte, 1+padLen)
	plaintext[0] = compressFlagPadding
	if _, err := rand.Read(plaintext[1:]); err != nil {
		return err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	ciphertext := gcm.Seal(nonce, nonce, plaintext, aad)

	h := hmac.New(sha256.New, cfg.HMacKey)
	h.Write(ciphertext)
	mac := h.Sum(nil)

	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ciphertext)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return err
	}
	if _, err := w.Write(ciphertext); err != nil {
		return err
	}
	_, err = w.Write(mac)
	return err
}
