package transport

import (
	"bytes"
	"testing"
)

// fuzzSeed returns a valid current-version envelope so the fuzzer starts from
// a parseable input (a hardcoded old-version seed would be rejected at once).
func fuzzSeed() []byte {
	seed, _ := (&Envelope{
		SessionID:  "fuzz-session",
		Seq:        1,
		Timestamp:  1700000000000,
		TargetAddr: "example.com:80",
		Payload:    []byte("hello"),
	}).MarshalBinary()
	return seed
}

func FuzzEnvelopeUnmarshalBinary(f *testing.F) {
	f.Add(fuzzSeed())
	f.Fuzz(func(_ *testing.T, data []byte) {
		var env Envelope
		_, err := env.UnmarshalBinary(data)
		if err != nil {
			return
		}
	})
}

func FuzzEnvelopeDecode(f *testing.F) {
	f.Add(fuzzSeed())
	f.Fuzz(func(_ *testing.T, data []byte) {
		var env Envelope
		r := bytes.NewReader(data)
		err := env.Decode(r)
		if err != nil {
			return
		}
	})
}

func FuzzDecodeEnvelopeWithCryptoNoCrypto(f *testing.F) {
	f.Add(fuzzSeed())
	f.Fuzz(func(_ *testing.T, data []byte) {
		r := bytes.NewReader(data)
		_, err := decodeEnvelopeWithCryptoNoAAD(r, nil)
		if err != nil {
			return
		}
	})
}

func FuzzDecodeEnvelopeWithCrypto(f *testing.F) {
	cfg := &CryptoConfig{EncKey: make([]byte, 32), HMacKey: make([]byte, 32)}
	var seed bytes.Buffer
	env := &Envelope{SessionID: "fuzz-session", Seq: 0, TargetAddr: "example.com:80", Payload: []byte("hello")}
	_ = env.encodeWithCryptoNoAAD(&seed, cfg)
	f.Add(seed.Bytes())
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = decodeEnvelopeWithCryptoNoAAD(bytes.NewReader(data), cfg)
	})
}

func FuzzDecodeEnvelopeWithCryptoAAD(f *testing.F) {
	cfg := &CryptoConfig{EncKey: make([]byte, 32), HMacKey: make([]byte, 32)}
	aad := []byte("file-aad")
	var seed bytes.Buffer
	env := &Envelope{SessionID: "fuzz-session", Seq: 0, TargetAddr: "example.com:80", Payload: []byte("hello")}
	_ = env.encodeWithCrypto(&seed, cfg, nil, aad)
	f.Add(seed.Bytes(), aad)
	f.Fuzz(func(_ *testing.T, data, frameAAD []byte) {
		_, _ = decodeEnvelopeWithCrypto(bytes.NewReader(data), cfg, nil, frameAAD)
	})
}
