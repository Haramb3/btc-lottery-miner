package btc

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
)

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
const base58Charset = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// AddressScript returns the scriptPubKey for a mainnet address
// (P2PKH, P2SH, P2WPKH, P2WSH or P2TR), verifying its checksum.
func AddressScript(addr string) ([]byte, error) {
	bad := errors.New("invalid or unsupported mainnet address")
	low := strings.ToLower(addr)
	if strings.HasPrefix(low, "bc1") {
		if addr != low && addr != strings.ToUpper(addr) {
			return nil, bad
		}
		data := []byte{}
		for _, c := range low[3:] {
			i := strings.IndexRune(bech32Charset, c)
			if i < 0 {
				return nil, bad
			}
			data = append(data, byte(i))
		}
		if len(data) < 7 {
			return nil, bad
		}
		ver := data[0]
		want := uint32(1)
		if ver > 0 {
			want = 0x2bc830a3 // bech32m
		}
		chk := uint32(1)
		for _, v := range append([]byte{3, 3, 0, 2, 3}, data...) {
			top := chk >> 25
			chk = (chk&0x1ffffff)<<5 ^ uint32(v)
			for i, g := range []uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3} {
				if top>>i&1 == 1 {
					chk ^= g
				}
			}
		}
		var acc, bits uint32
		var prog []byte
		for _, v := range data[1 : len(data)-6] {
			acc = acc<<5 | uint32(v)
			bits += 5
			if bits >= 8 {
				bits -= 8
				prog = append(prog, byte(acc>>bits))
			}
		}
		okLen := (ver == 0 && (len(prog) == 20 || len(prog) == 32)) || (ver == 1 && len(prog) == 32)
		if chk != want || !okLen || bits >= 5 || acc&(1<<bits-1) != 0 {
			return nil, bad
		}
		op := ver
		if ver > 0 {
			op += 0x50
		}
		return append([]byte{op, byte(len(prog))}, prog...), nil
	}
	var raw [25]byte
	for _, c := range addr {
		carry := strings.IndexRune(base58Charset, c)
		if carry < 0 {
			return nil, bad
		}
		for i := len(raw) - 1; i >= 0; i-- {
			carry += int(raw[i]) * 58
			raw[i] = byte(carry)
			carry >>= 8
		}
		if carry != 0 {
			return nil, bad
		}
	}
	first := sha256.Sum256(raw[:21])
	sum := sha256.Sum256(first[:])
	if !bytes.Equal(sum[:4], raw[21:]) {
		return nil, bad
	}
	switch raw[0] {
	case 0x00:
		return append(append([]byte{0x76, 0xa9, 0x14}, raw[1:21]...), 0x88, 0xac), nil
	case 0x05:
		return append(append([]byte{0xa9, 0x14}, raw[1:21]...), 0x87), nil
	}
	return nil, bad
}

// PaysMajority reports whether more than half of a non-witness coinbase
// transaction's output value goes to script.
func PaysMajority(tx, script []byte) bool {
	p := 4
	take := func(n uint64) []byte {
		if p < 0 || n > uint64(len(tx)-p) {
			p = -1
			return nil
		}
		b := tx[p : p+int(n)]
		p += int(n)
		return b
	}
	varint := func() uint64 {
		b := take(1)
		if b == nil {
			return 0
		}
		if b[0] < 0xfd {
			return uint64(b[0])
		}
		var le [8]byte
		copy(le[:], take(uint64(2)<<(b[0]-0xfd)))
		return binary.LittleEndian.Uint64(le[:])
	}
	if len(tx) < 4 || varint() != 1 {
		return false
	}
	take(36)
	take(varint())
	take(4)
	n := varint()
	var mine, total uint64
	for i := uint64(0); i < n && p >= 0; i++ {
		v := take(8)
		s := take(varint())
		if p < 0 {
			return false
		}
		amt := binary.LittleEndian.Uint64(v)
		total += amt
		if bytes.Equal(s, script) {
			mine += amt
		}
	}
	take(4)
	return p == len(tx) && mine > total/2
}
