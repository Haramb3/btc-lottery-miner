package main

import (
	"fmt"
	"math"
)

// formatOdds estimates the chance of solving a block at a constant hashrate.
func formatOdds(hps, netDiff float64) string {
	if hps <= 0 || netDiff <= 0 {
		return "No odds yet: waiting for a hashrate and a pool job."
	}
	perDay := hps * 86400 / (netDiff * math.Pow(2, 32))
	oneIn := func(days float64) string {
		p := -math.Expm1(-perDay * days)
		return fmtExactInt(uint64(math.Round(1 / p)))
	}
	return fmt.Sprintf("🎲 <b>Your odds</b> at <code>%s</code>\nPer day: <code>1 in %s</code>\nPer year: <code>1 in %s</code>",
		fmtHashrate(hps), oneIn(1), oneIn(365))
}
