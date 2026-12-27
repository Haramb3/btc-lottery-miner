package btc

import (
	"encoding/hex"
	"math"
	"testing"
)

// TestGenesisBlock verifies header serialization, double-SHA256, display hash,
// target decoding, and difficulty calculation against the real Bitcoin genesis block.
func TestGenesisBlock(t *testing.T) {
	var prevHash [32]byte // All zeros for genesis block.

	// Genesis merkle root in standard display hex:
	// 4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b
	merkleDisplay, err := hex.DecodeString("4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b")
	if err != nil {
		t.Fatal(err)
	}
	var merkleInternal [32]byte
	for i := 0; i < 32; i++ {
		merkleInternal[i] = merkleDisplay[31-i]
	}

	hdr := BuildHeader(
		1,
		prevHash,
		merkleInternal,
		1231006505,
		0x1d00ffff,
		2083236893,
	)

	hash := DoubleSHA256(hdr[:])
	gotDisplay := DisplayHash(hash)
	wantDisplay := "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f"
	if gotDisplay != wantDisplay {
		t.Fatalf("genesis hash mismatch:\n got: %s\nwant: %s", gotDisplay, wantDisplay)
	}

	target := NBitsToTarget(0x1d00ffff)
	targetBE := TargetToBytesBE(target)
	if !MeetsTarget(hash, targetBE) {
		t.Fatal("genesis block hash should meet diff-1 target")
	}

	// Verify difficulty math: 0x00000000ffff0000... / 0x000000000019d668... ≈ 2536.4263.
	diff := HashDifficulty(hash)
	if math.Abs(diff-2536.4263) > 0.01 {
		t.Fatalf("unexpected genesis hash difficulty: %f", diff)
	}

	netDiff := NetworkDifficulty(0x1d00ffff)
	if math.Abs(netDiff-1.0) > 1e-9 {
		t.Fatalf("expected diff-1 network difficulty = 1.0, got %f", netDiff)
	}
}

func TestStratumPrevHashConversion(t *testing.T) {
	// Word-swapped representation of a known 32-byte hash.
	stratumPrev := "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c00000000"
	got, err := StratumPrevHashToHeader(stratumPrev)
	if err != nil {
		t.Fatal(err)
	}
	wantHex := "04030201080706050c0b0a09100f0e0d14131211181716151c1b1a1900000000"
	if hex.EncodeToString(got[:]) != wantHex {
		t.Fatalf("prevhash mismatch:\n got: %s\nwant: %s", hex.EncodeToString(got[:]), wantHex)
	}
}

func TestExtractBIP34Height(t *testing.T) {
	// Synthetic coinb1 for height 840000 (0x0cd140 -> LE: 40 d1 0c, pushLen=3).
	coinb1Hex := "01000000" + // version
		"01" + // vin count
		"0000000000000000000000000000000000000000000000000000000000000000" + // null prevout
		"ffffffff" + // vout
		"10" + // scriptSig len
		"03" + "40d10c" + // BIP34 height push (840000)
		"00" // extra byte
	b, err := hex.DecodeString(coinb1Hex)
	if err != nil {
		t.Fatal(err)
	}
	h, ok := ExtractBIP34Height(b)
	if !ok || h != 840000 {
		t.Fatalf("expected height 840000, got (%d, %v)", h, ok)
	}
}

func TestDiffToTargetMonotonic(t *testing.T) {
	t1 := DiffToTarget(1)
	t10 := DiffToTarget(10)
	if t10.Cmp(t1) >= 0 {
		t.Fatal("higher difficulty must produce strictly smaller target")
	}
	f1, _ := t1.Float64()
	f10, _ := t10.Float64()
	ratio := f1 / f10
	if math.Abs(ratio-10.0) > 0.01 {
		t.Fatalf("expected ratio ~10, got %f", ratio)
	}

	// Verify exact target boundary equality and +/- 1.
	be := TargetToBytesBE(t10)
	var eqHash [32]byte
	for i := 0; i < 32; i++ {
		eqHash[31-i] = be[i]
	}
	if !MeetsTarget(eqHash, be) {
		t.Fatal("hash equal to target should meet target")
	}
	above := eqHash
	above[0]++
	if MeetsTarget(above, be) {
		t.Fatal("hash strictly greater than target must not meet target")
	}
}
