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
	"io"
	"testing"
)

func TestGzipCompressDecompress(t *testing.T) {
	tests := []struct {
		name  string
		input []byte
	}{
		{"small payload", []byte("hello world")},
		{"compressible", bytes.Repeat([]byte("ABCDEFGHIJ"), 1000)},
		{"binary", []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compressed, err := gzipCompress(tt.input)
			if err != nil {
				t.Fatalf("gzipCompress failed: %v", err)
			}
			if len(compressed) == 0 {
				t.Fatal("compressed output is empty")
			}
			decompressed, err := gzipDecompress(compressed)
			if err != nil {
				t.Fatalf("gzipDecompress failed: %v", err)
			}
			if !bytes.Equal(decompressed, tt.input) {
				t.Fatalf("roundtrip mismatch: got %d bytes, want %d bytes", len(decompressed), len(tt.input))
			}
		})
	}
}

func TestGzipCompressLargePayload(t *testing.T) {
	input := make([]byte, 100000)
	for i := range input {
		input[i] = byte(i % 256)
	}
	compressed, err := gzipCompress(input)
	if err != nil {
		t.Fatalf("gzipCompress failed: %v", err)
	}
	if len(compressed) >= len(input) {
		t.Logf("incompressible data grew: %d → %d (expected for random)", len(input), len(compressed))
	}
	decompressed, err := gzipDecompress(compressed)
	if err != nil {
		t.Fatalf("gzipDecompress failed: %v", err)
	}
	if !bytes.Equal(decompressed, input) {
		t.Fatal("roundtrip mismatch on large payload")
	}
}

func TestEncodeDecodeWithCrypto(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  make([]byte, 32),
		HMacKey: make([]byte, 32),
	}

	env := &Envelope{
		SessionID:  "test-session",
		Seq:        1,
		Payload:    []byte("hello world"),
		TargetAddr: "example.com:80",
	}

	pr, pw := io.Pipe()
	done := make(chan bool)
	var buf bytes.Buffer

	go func() {
		_, _ = io.Copy(&buf, pr)
		done <- true
	}()

	err := env.encodeWithCryptoNoAAD(pw, cfg)
	if err != nil {
		t.Fatalf("EncodeWithCrypto failed: %v", err)
	}
	pw.Close()
	<-done

	decoded, err := decodeEnvelopeWithCryptoNoAAD(&buf, cfg)
	if err != nil {
		t.Fatalf("DecodeEnvelopeWithCrypto failed: %v", err)
	}

	if decoded.SessionID != env.SessionID {
		t.Errorf("SessionID mismatch: got %s, want %s", decoded.SessionID, env.SessionID)
	}
	if decoded.Seq != env.Seq {
		t.Errorf("Seq mismatch: got %d, want %d", decoded.Seq, env.Seq)
	}
	if string(decoded.Payload) != string(env.Payload) {
		t.Errorf("Payload mismatch: got %s, want %s", decoded.Payload, env.Payload)
	}
}

func TestDecodeInvalidHMAC(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  make([]byte, 32),
		HMacKey: make([]byte, 32),
	}

	env := &Envelope{
		SessionID: "test",
		Payload:   []byte("data"),
	}

	pr, pw := io.Pipe()
	go func() {
		_ = env.encodeWithCryptoNoAAD(pw, cfg)
		pw.Close()
	}()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, pr); err != nil {
		t.Fatal(err)
	}

	// Corrupt the HMAC
	data := buf.Bytes()
	if len(data) > 32 {
		data[len(data)-1] ^= 0xFF
	}

	_, err := decodeEnvelopeWithCryptoNoAAD(bytes.NewReader(data), cfg)
	if err == nil {
		t.Fatal("expected HMAC verification to fail")
	}
}

// TestVersionByte verifies version byte at offset 1 validates on decode.
func TestVersionByte(t *testing.T) {
	env := &Envelope{
		SessionID:  "test",
		Seq:        1,
		Payload:    []byte("hello"),
		TargetAddr: "example.com:80",
	}

	data, err := env.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}

	// byte 1 must be VersionByte, not sidLen high byte
	if data[1] != VersionByte {
		t.Errorf("expected version byte 0x%02X at offset 1, got 0x%02X", VersionByte, data[1])
	}

	// Roundtrip via MarshalBinary/UnmarshalBinary
	decoded := &Envelope{}
	n, err := decoded.UnmarshalBinary(data)
	if err != nil {
		t.Fatalf("UnmarshalBinary roundtrip failed: %v", err)
	}
	if n != len(data) {
		t.Errorf("UnmarshalBinary consumed %d bytes, expected %d", n, len(data))
	}
	if decoded.SessionID != env.SessionID {
		t.Errorf("roundtrip SessionID mismatch: got %q, want %q", decoded.SessionID, env.SessionID)
	}

}

func TestMarshalUnmarshal(t *testing.T) {
	env := &Envelope{
		SessionID:  "test-session-123",
		Seq:        42,
		Timestamp:  1700000000123,
		Payload:    []byte("test payload data"),
		TargetAddr: "127.0.0.1:8080",
		Close:      false,
	}

	data, err := env.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary failed: %v", err)
	}

	decoded := &Envelope{}
	n, err := decoded.UnmarshalBinary(data)
	if err != nil {
		t.Fatalf("UnmarshalBinary failed: %v", err)
	}
	if n != len(data) {
		t.Errorf("bytes read mismatch: got %d, want %d", n, len(data))
	}

	if decoded.SessionID != env.SessionID {
		t.Errorf("SessionID mismatch")
	}
	if decoded.Seq != env.Seq {
		t.Errorf("Seq mismatch")
	}
	if decoded.Timestamp != env.Timestamp {
		t.Errorf("Timestamp mismatch: got %d, want %d", decoded.Timestamp, env.Timestamp)
	}
	if string(decoded.Payload) != string(env.Payload) {
		t.Errorf("Payload mismatch")
	}
}

func TestEncodeWithNilCrypto(t *testing.T) {
	env := &Envelope{
		SessionID: "test",
		Payload:   []byte("data"),
	}

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		// Read from pipe to unblock the writer
		_, err := io.Copy(io.Discard, pr)
		done <- err
	}()

	err := env.encodeWithCryptoNoAAD(pw, nil)
	pw.Close()
	if readErr := <-done; readErr != nil {
		t.Fatalf("pipe read: %v", readErr)
	}

	if err != nil {
		t.Fatalf("EncodeWithCrypto with nil cfg should work: %v", err)
	}
}

func TestDecodeWithNilCrypto(t *testing.T) {
	env := &Envelope{
		SessionID: "test",
		Payload:   []byte("data"),
	}

	pr, pw := io.Pipe()
	go func() {
		data, err := env.MarshalBinary()
		if err == nil {
			_, _ = pw.Write(data)
		}
		pw.Close()
	}()

	decoded, err := decodeEnvelopeWithCryptoNoAAD(pr, nil)
	if err != nil {
		t.Fatalf("DecodeEnvelopeWithCrypto with nil cfg failed: %v", err)
	}
	if decoded.SessionID != env.SessionID {
		t.Errorf("SessionID mismatch")
	}
}

// TestDecodeLargePayload rejects a payload length header that exceeds
// MaxMessageSize on both 32-bit and 64-bit builds in the no-crypto path.
func TestDecodeLargePayload(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteByte(MagicByte)
	buf.WriteByte(VersionByte)
	// SessionID length = 0
	buf.WriteByte(0)
	buf.WriteByte(0)
	// Seq = 0
	buf.Write([]byte{0, 0, 0, 0, 0, 0, 0, 0})
	// TargetAddr length = 0
	buf.WriteByte(0)
	buf.WriteByte(0)
	// Close = false
	buf.WriteByte(0)
	// Payload length = 0x80000000 (2 GB)
	plen := make([]byte, 4)
	binary.BigEndian.PutUint32(plen, 0x80000000)
	buf.Write(plen)

	env := &Envelope{}
	if err := env.Decode(&buf); err == nil {
		t.Fatal("expected error for oversized payload length")
	}
}

// TestDecodeEnvelopeWithCryptoLargeLength rejects oversized length (uint32 safe).
func TestDecodeEnvelopeWithCryptoLargeLength(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  make([]byte, 32),
		HMacKey: make([]byte, 32),
	}

	// 0x80000000 (2 GB) is larger than MaxMessageSize and, on 32-bit,
	// wraps to a negative int. The uint32 comparison must reject it.
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, 0x80000000)

	_, err := decodeEnvelopeWithCryptoNoAAD(bytes.NewReader(buf), cfg)
	if err == nil {
		t.Fatal("expected error for oversized length header")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("too large")) {
		t.Fatalf("expected 'too large' error, got: %v", err)
	}
}

// TestCryptoAADBindsFrameToFile verifies a frame cannot be moved to another
// file (e.g. a request reflected back as a response): GCM authenticates the
// AAD, so a different filename fails to decrypt.
func TestCryptoAADBindsFrameToFile(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  bytes.Repeat([]byte{0x01}, 32),
		HMacKey: bytes.Repeat([]byte{0x02}, 32),
	}
	env := &Envelope{SessionID: "sess", Seq: 0, Payload: []byte("request")}
	var buf bytes.Buffer
	if err := env.encodeWithCrypto(&buf, cfg, nil, []byte("rABCD")); err != nil {
		t.Fatalf("encode: %v", err)
	}
	if _, err := decodeEnvelopeWithCrypto(bytes.NewReader(buf.Bytes()), cfg, nil, []byte("sABCD")); err == nil {
		t.Fatal("frame decrypted under a different filename (reflection)")
	}
	if _, err := decodeEnvelopeWithCrypto(bytes.NewReader(buf.Bytes()), cfg, nil, []byte("rABCD")); err != nil {
		t.Fatalf("same-context decode failed: %v", err)
	}
}

// TestMarshalBinaryPayloadLimit verifies the live payload size check:
// MaxMessageSize is accepted, one byte more is rejected.
func TestMarshalBinaryPayloadLimit(t *testing.T) {
	env := &Envelope{SessionID: "test", Payload: make([]byte, MaxMessageSize)}
	if _, err := env.MarshalBinary(); err != nil {
		t.Fatalf("MarshalBinary failed at MaxMessageSize: %v", err)
	}
	env.Payload = make([]byte, MaxMessageSize+1)
	if _, err := env.MarshalBinary(); err == nil {
		t.Fatal("expected error for payload over MaxMessageSize")
	}
}

// TestEncodeWithCryptoReusableGzipWriter verifies that a reusable gzip.Writer
// can be passed to the internal encodeWithCrypto function and correctly encode
// multiple sequential envelopes without corruption.
func TestEncodeWithCryptoReusableGzipWriter(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  make([]byte, 32),
		HMacKey: make([]byte, 32),
	}
	gw, err := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()

	for i := 0; i < 3; i++ {
		env := &Envelope{
			SessionID: "test-session-reuse-writer",
			Seq:       uint64(i),
			Payload:   bytes.Repeat([]byte("A"), 1000),
		}
		var buf bytes.Buffer
		if err := env.encodeWithCrypto(&buf, cfg, gw, nil); err != nil {
			t.Fatalf("encode %d: %v", i, err)
		}
		decoded, err := decodeEnvelopeWithCryptoNoAAD(&buf, cfg)
		if err != nil {
			t.Fatalf("decode %d: %v", i, err)
		}
		if decoded.Seq != env.Seq || !bytes.Equal(decoded.Payload, env.Payload) {
			t.Fatalf("roundtrip mismatch at seq=%d", i)
		}
	}
}

func TestDecodeEnvelopeTooSmallPayload(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  make([]byte, 32),
		HMacKey: make([]byte, 32),
	}

	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, 1)

	_, err := decodeEnvelopeWithCryptoNoAAD(bytes.NewReader(buf), cfg)
	if err == nil {
		t.Fatal("expected error for too-small payload length")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("too small")) {
		t.Fatalf("expected 'too small' error, got: %v", err)
	}
}

func TestMarshalBinarySessionIDTooLong(t *testing.T) {
	env := &Envelope{
		SessionID:  string(make([]byte, 70000)),
		Seq:        1,
		Payload:    []byte("hello"),
		TargetAddr: "example.com:80",
	}
	_, err := env.MarshalBinary()
	if err == nil {
		t.Fatal("expected error for oversized session ID")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("session ID too long")) {
		t.Fatalf("expected 'session ID too long' error, got: %v", err)
	}
}

// TestDecodeWithCryptoReusableGzipReader verifies that a reusable gzip.Reader
// can be passed to the internal decodeEnvelopeWithCrypto function and correctly
// decode multiple sequential compressed envelopes without corruption.
func TestDecodeWithCryptoReusableGzipReader(t *testing.T) {
	cfg := &CryptoConfig{
		EncKey:  make([]byte, 32),
		HMacKey: make([]byte, 32),
	}
	var gr *gzip.Reader
	{
		var initBuf bytes.Buffer
		w := gzip.NewWriter(&initBuf)
		w.Close()
		gr, _ = gzip.NewReader(&initBuf)
	}
	defer gr.Close()

	payloads := [][]byte{
		bytes.Repeat([]byte("A"), 1000),
		bytes.Repeat([]byte("B"), 2000),
		bytes.Repeat([]byte("C"), 500),
	}
	for _, payload := range payloads {
		env := &Envelope{
			SessionID: "test-reader",
			Payload:   payload,
		}
		var enc bytes.Buffer
		if err := env.encodeWithCryptoNoAAD(&enc, cfg); err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeEnvelopeWithCrypto(&enc, cfg, gr, nil)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !bytes.Equal(decoded.Payload, payload) {
			t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(decoded.Payload), len(payload))
		}
	}
}

func TestDecodeEmptyPlaintextNoPanic(t *testing.T) {
	cfg := &CryptoConfig{EncKey: make([]byte, 32), HMacKey: make([]byte, 32)}
	block, err := aes.NewCipher(cfg.EncKey)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	// Empty plaintext is still a valid AEAD frame: nonce + 16-byte tag.
	ciphertext := make([]byte, len(nonce), len(nonce)+gcm.Overhead())
	copy(ciphertext, nonce)
	ciphertext = gcm.Seal(ciphertext, nonce, nil, nil)
	mac := hmac.New(sha256.New, cfg.HMacKey)
	mac.Write(ciphertext)
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(ciphertext)))
	frame = append(frame, ciphertext...)
	frame = append(frame, mac.Sum(nil)...)

	if _, err := decodeEnvelopeWithCryptoNoAAD(bytes.NewReader(frame), cfg); err == nil {
		t.Fatal("expected error for empty plaintext")
	}
}
