package main

import (
	"strings"
	"testing"
)

func TestFormatOdds(t *testing.T) {
	// 2^32 H/s for a day at difficulty 86400*100 is 1 expected block per 100 days.
	got := formatOdds(1<<32, 86400*100)
	if !strings.Contains(got, "Per day: <code>1 in 101</code>") {
		t.Fatal(got)
	}
	if !strings.Contains(formatOdds(0, 1), "No odds yet") {
		t.Fatal("zero hashrate")
	}
}
