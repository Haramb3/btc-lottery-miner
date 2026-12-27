package btc

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
)

// Diff1TargetHex is Bitcoin's difficulty-1 target (nBits = 0x1d00ffff).
const Diff1TargetHex = "00000000ffff0000000000000000000000000000000000000000000000000000"

var (
	diff1Target = mustBigFromHex(Diff1TargetHex)
	diff1Float  = new(big.Float).SetPrec(256).SetInt(diff1Target)
	maxUint256  = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
)

func mustBigFromHex(h string) *big.Int {
	v, ok := new(big.Int).SetString(h, 16)
	if !ok {
		panic("invalid hex constant: " + h)
	}
	return v
}

// DoubleSHA256 returns sha256(sha256(data)).
func DoubleSHA256(data []byte) [32]byte {
	first := sha256.Sum256(data)
	return sha256.Sum256(first[:])
}

// ParseUint32Hex parses an 8-character big-endian hex string into uint32.
func ParseUint32Hex(h string) (uint32, error) {
	b, err := hex.DecodeString(h)
	if err != nil {
		return 0, fmt.Errorf("decode hex %q: %w", h, err)
	}
	if len(b) != 4 {
		return 0, fmt.Errorf("expected 4 bytes, got %d", len(b))
	}
	return binary.BigEndian.Uint32(b), nil
}

// StratumPrevHashToHeader converts Stratum v1 prevhash (eight 32-bit big-endian
// words) to the 32-byte internal little-endian layout used in block headers.
func StratumPrevHashToHeader(prevHashHex string) ([32]byte, error) {
	var out [32]byte
	b, err := hex.DecodeString(prevHashHex)
	if err != nil {
		return out, fmt.Errorf("decode prevhash: %w", err)
	}
	if len(b) != 32 {
		return out, fmt.Errorf("prevhash must be 32 bytes, got %d", len(b))
	}
	for i := 0; i < 8; i++ {
		off := i * 4
		out[off+0] = b[off+3]
		out[off+1] = b[off+2]
		out[off+2] = b[off+1]
		out[off+3] = b[off+0]
	}
	return out, nil
}

// MerkleRoot computes the raw 32-byte merkle root from a coinbase transaction
// and the list of Stratum merkle branch hashes (already in internal byte order).
func MerkleRoot(coinbase []byte, branches [][32]byte) [32]byte {
	cur := DoubleSHA256(coinbase)
	var buf [64]byte
	for _, br := range branches {
		copy(buf[0:32], cur[:])
		copy(buf[32:64], br[:])
		cur = DoubleSHA256(buf[:])
	}
	return cur
}

// BuildHeader serializes an 80-byte Bitcoin block header.
// prevHash and merkleRoot must already be in internal byte order.
func BuildHeader(version uint32, prevHash [32]byte, merkleRoot [32]byte, ntime uint32, nbits uint32, nonce uint32) [80]byte {
	var hdr [80]byte
	binary.LittleEndian.PutUint32(hdr[0:4], version)
	copy(hdr[4:36], prevHash[:])
	copy(hdr[36:68], merkleRoot[:])
	binary.LittleEndian.PutUint32(hdr[68:72], ntime)
	binary.LittleEndian.PutUint32(hdr[72:76], nbits)
	binary.LittleEndian.PutUint32(hdr[76:80], nonce)
	return hdr
}

// DisplayHash reverses a raw little-endian SHA256d block hash into standard
// Bitcoin big-endian display hex (leading zeros first).
func DisplayHash(hash [32]byte) string {
	var rev [32]byte
	for i := 0; i < 32; i++ {
		rev[i] = hash[31-i]
	}
	return hex.EncodeToString(rev[:])
}

// NBitsToTarget decodes Bitcoin's compact target representation (nBits).
func NBitsToTarget(nbits uint32) *big.Int {
	exp := nbits >> 24
	mant := nbits & 0x007fffff
	if mant == 0 || (nbits&0x00800000) != 0 {
		return big.NewInt(0)
	}
	target := new(big.Int).SetUint64(uint64(mant))
	if exp <= 3 {
		shift := 8 * (3 - exp)
		target.Rsh(target, uint(shift))
	} else {
		shift := 8 * (exp - 3)
		target.Lsh(target, uint(shift))
	}
	if target.Cmp(maxUint256) > 0 {
		return new(big.Int).Set(maxUint256)
	}
	return target
}

// DiffToTarget converts a floating-point Stratum difficulty into a 256-bit target.
func DiffToTarget(diff float64) *big.Int {
	if diff <= 0 || math.IsNaN(diff) || math.IsInf(diff, 0) {
		return new(big.Int).Set(maxUint256)
	}
	df := new(big.Float).SetPrec(256).SetFloat64(diff)
	q := new(big.Float).SetPrec(256).Quo(diff1Float, df)
	t, _ := q.Int(nil)
	if t == nil || t.Sign() <= 0 {
		return big.NewInt(1)
	}
	if t.Cmp(maxUint256) > 0 {
		return new(big.Int).Set(maxUint256)
	}
	return t
}

// TargetToBytesBE converts a target integer into a big-endian 32-byte array.
func TargetToBytesBE(target *big.Int) [32]byte {
	var out [32]byte
	if target == nil || target.Sign() <= 0 {
		return out
	}
	if target.Cmp(maxUint256) >= 0 {
		for i := range out {
			out[i] = 0xff
		}
		return out
	}
	b := target.Bytes()
	copy(out[32-len(b):], b)
	return out
}

// HashToBigInt interprets a raw SHA256d block hash as a little-endian uint256.
func HashToBigInt(hash [32]byte) *big.Int {
	var rev [32]byte
	for i := 0; i < 32; i++ {
		rev[i] = hash[31-i]
	}
	return new(big.Int).SetBytes(rev[:])
}

// HashDifficulty returns diff1_target / hash as a float64.
func HashDifficulty(hash [32]byte) float64 {
	hi := HashToBigInt(hash)
	if hi.Sign() == 0 {
		return math.Inf(1)
	}
	hf := new(big.Float).SetPrec(256).SetInt(hi)
	q := new(big.Float).SetPrec(256).Quo(diff1Float, hf)
	f, _ := q.Float64()
	return f
}

// NetworkDifficulty returns diff1_target / nBits_target as a float64.
func NetworkDifficulty(nbits uint32) float64 {
	t := NBitsToTarget(nbits)
	if t.Sign() <= 0 {
		return 0
	}
	tf := new(big.Float).SetPrec(256).SetInt(t)
	q := new(big.Float).SetPrec(256).Quo(diff1Float, tf)
	f, _ := q.Float64()
	return f
}

// MeetsTarget returns true if hash (raw little-endian uint256) <= targetBE (big-endian uint256).
// Zero heap allocations for hot-loop use.
func MeetsTarget(hash [32]byte, targetBE [32]byte) bool {
	for i := 0; i < 32; i++ {
		hb := hash[31-i]
		tb := targetBE[i]
		if hb < tb {
			return true
		}
		if hb > tb {
			return false
		}
	}
	return true
}

// ExtractBIP34Height extracts the block height from a coinbase transaction's
// BIP34 scriptSig (works directly on Stratum's coinb1 bytes).
func ExtractBIP34Height(coinb1 []byte) (int64, bool) {
	// Standard non-witness coinbase layout:
	// 0..3: version (4)
	// 4:    input count (1) -> 0x01
	// 5..36: prevout hash (32 zero bytes)
	// 37..40: prevout index (4 bytes 0xffffffff)
	// 41:   scriptSig length (1 byte varint for normal coinbase)
	// 42:   push opcode (number of height bytes, typically 3 for modern mainnet)
	// 43..43+pushLen-1: little-endian block height
	if len(coinb1) < 44 {
		return 0, false
	}
	if coinb1[4] != 0x01 {
		return 0, false
	}
	// Verify prevout is null (32 zeros) and vout is 0xffffffff.
	for i := 5; i < 37; i++ {
		if coinb1[i] != 0 {
			return 0, false
		}
	}
	if coinb1[37] != 0xff || coinb1[38] != 0xff || coinb1[39] != 0xff || coinb1[40] != 0xff {
		return 0, false
	}
	pushLen := int(coinb1[42])
	if pushLen < 1 || pushLen > 8 || 43+pushLen > len(coinb1) {
		return 0, false
	}
	var height int64
	for i := 0; i < pushLen; i++ {
		height |= int64(coinb1[43+i]) << (8 * i)
	}
	if height <= 0 || height > 100_000_000 {
		return 0, false
	}
	return height, true
}

// DecodeBranches decodes Stratum merkle branch hex strings into raw 32-byte arrays.
func DecodeBranches(hexBranches []string) ([][32]byte, error) {
	out := make([][32]byte, len(hexBranches))
	for i, h := range hexBranches {
		b, err := hex.DecodeString(h)
		if err != nil {
			return nil, fmt.Errorf("decode merkle branch %d: %w", i, err)
		}
		if len(b) != 32 {
			return nil, errors.New("merkle branch must be 32 bytes")
		}
		copy(out[i][:], b)
	}
	return out, nil
}
