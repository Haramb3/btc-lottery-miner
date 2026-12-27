package miner

import (
	"crypto/sha256"
	"encoding"
	"hash"
)

// headerHasher computes SHA256d of an 80-byte header, reusing the SHA-256
// state of the first 64 bytes, which do not change with the nonce.
type headerHasher struct {
	h   hash.Hash
	mid []byte
}

func (m *headerHasher) reset(hdr *[80]byte) {
	m.h = sha256.New()
	m.h.Write(hdr[:64])
	// The standard library's SHA-256 always supports state marshalling.
	mid, err := m.h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		panic(err)
	}
	m.mid = mid
}

func (m *headerHasher) sum(hdr *[80]byte, first, out *[32]byte) {
	if err := m.h.(encoding.BinaryUnmarshaler).UnmarshalBinary(m.mid); err != nil {
		panic(err)
	}
	m.h.Write(hdr[64:])
	m.h.Sum(first[:0])
	*out = sha256.Sum256(first[:])
}
