package exa

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
)

// dollarsToNano preserves exact reported costs, including an explicit zero.
// Missing, malformed, negative, overflowing or sub-nano amounts remain unknown;
// they must never wrap, truncate or masquerade as a known zero cost.
func dollarsToNano(n json.Number) *int64 {
	raw := n.String()
	if len(raw) == 0 || len(raw) > 100 || !json.Valid([]byte(raw)) {
		return nil
	}
	if i := strings.IndexAny(raw, "eE"); i >= 0 {
		exponent, err := strconv.Atoi(raw[i+1:])
		if err != nil || exponent < -18 || exponent > 18 {
			return nil
		}
	}
	amount, ok := new(big.Rat).SetString(raw)
	if !ok || amount.Sign() < 0 {
		return nil
	}
	amount.Mul(amount, big.NewRat(1_000_000_000, 1))
	if !amount.IsInt() || !amount.Num().IsInt64() {
		return nil
	}
	value := amount.Num().Int64()
	return &value
}
