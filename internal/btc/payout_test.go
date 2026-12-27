package btc

import (
	"encoding/hex"
	"testing"
)

func TestAddressScript(t *testing.T) {
	ok := map[string]string{
		"bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4":                     "0014751e76e8199196d454941c45d1b3a323f1433bd6",
		"bc1p0xlxvlhemja6c4dqv22uapctqupfhlxm9h8z3k2e72q4k9hcz7vqzk5jj0": "512079be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798",
		"1BvBMSEYstWetqTFn5Au4m4GFg7xJaNVN2":                             "76a91477bff20c60e522dfaa3350c39b030a5d004e839a88ac",
		"3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy":                             "a914b472a266d0bd89c13706a4132ccfb16f7c3b9fcb87",
	}
	for a, want := range ok {
		s, err := AddressScript(a)
		if err != nil || hex.EncodeToString(s) != want {
			t.Errorf("%s: %x %v", a, s, err)
		}
	}
	for _, a := range []string{"", "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t5", "1BvBMSEYstWetqTFn5Au4m4GFg7xJaNVN3"} {
		if _, err := AddressScript(a); err == nil {
			t.Errorf("accepted %q", a)
		}
	}
}

func TestPaysMajority(t *testing.T) {
	script, _ := AddressScript("bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4")
	in := "01000000010000000000000000000000000000000000000000000000000000000000000000ffffffff0103ffffffff"
	mine := "16" + hex.EncodeToString(script)
	tx := func(outs string) []byte { b, _ := hex.DecodeString(in + outs + "00000000"); return b }
	if !PaysMajority(tx("01"+"00f2052a01000000"+mine), script) {
		t.Error("valid payout rejected")
	}
	if PaysMajority(tx("02"+"00f2052a01000000"+"0151"+"0000000000000000"+mine), script) {
		t.Error("zero-value decoy accepted")
	}
	if PaysMajority([]byte{1, 2, 3}, script) {
		t.Error("garbage accepted")
	}
}
