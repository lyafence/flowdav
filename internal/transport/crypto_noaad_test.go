package transport

import "io"

// encodeWithCryptoNoAAD writes an AAD-free frame for tests, benchmarks and
// fuzz seeds. Production frames always carry the storage filename as AAD.
func (e *Envelope) encodeWithCryptoNoAAD(w io.Writer, cfg *CryptoConfig) error {
	return e.encodeWithCrypto(w, cfg, nil, nil)
}

func decodeEnvelopeWithCryptoNoAAD(r io.Reader, cfg *CryptoConfig) (*Envelope, error) {
	return decodeEnvelopeWithCrypto(r, cfg, nil, nil)
}
