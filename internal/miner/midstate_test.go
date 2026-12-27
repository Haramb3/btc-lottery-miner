package miner

import (
	"crypto/sha256"
	"testing"
)

func TestHeaderHasherMatchesSHA256d(t *testing.T) {
	var hdr [80]byte
	for i := range hdr {
		hdr[i] = byte(i * 7)
	}
	var m headerHasher
	m.reset(&hdr)
	for n := 0; n < 1000; n++ {
		hdr[76], hdr[77] = byte(n), byte(n>>8)
		var first, got [32]byte
		m.sum(&hdr, &first, &got)
		a := sha256.Sum256(hdr[:])
		if want := sha256.Sum256(a[:]); got != want {
			t.Fatalf("nonce %d mismatch", n)
		}
	}
}
