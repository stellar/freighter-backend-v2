package swap

import (
	"encoding/json"
	"math/big"

	"github.com/stellar/go-stellar-sdk/strkey"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

// LifiHop is one entry of a step's estimate.hops: a quote-time estimate, not
// part of the transaction.
type LifiHop struct {
	Pool      string `json:"pool"`
	Path      int    `json:"path"`
	FromToken struct {
		Address string `json:"address"`
	} `json:"fromToken"`
	ToToken struct {
		Address string `json:"address"`
	} `json:"toToken"`
	FromAmount string `json:"fromAmount"`
	ToAmount   string `json:"toAmount"`
}

// lifiHopAmounts returns each hop's raw output amount, aligned with paths, or
// nil and the reason. Paths come from the signed transaction, so an estimate
// is used only when its hops match them hop for hop (position, tokens, pool);
// otherwise the route is shown without amounts rather than with numbers for a
// route not being signed. Each path's share of the estimate's input must
// match its share of amounts, not the amount itself: an aggregator can take
// its own fee before splitting, so the estimate's first hops start below the
// input the transaction moves. The estimate's venue names are not
// read: the transaction decides the venues, and a new LI.FI source must not
// withhold amounts. Call it before labelSACHops: it compares contract IDs.
func lifiHopAmounts(q *LifiQuote, paths []types.SwapPath, amounts []*big.Int, label func(string) string) ([][]*big.Int, string) {
	var steps []struct {
		Estimate struct {
			Hops []LifiHop `json:"hops"`
		} `json:"estimate"`
	}
	if len(q.IncludedSteps) > 0 && json.Unmarshal(q.IncludedSteps, &steps) != nil {
		return nil, "mismatch"
	}
	var hops []LifiHop
	for _, s := range steps {
		hops = append(hops, s.Estimate.Hops...)
	}
	if len(hops) == 0 {
		return nil, "missing"
	}
	if len(amounts) != len(paths) {
		return nil, "mismatch"
	}
	out := make([][]*big.Int, len(paths))
	ins := make([]*big.Int, len(paths))
	for _, h := range hops {
		if h.Path < 0 || h.Path >= len(paths) {
			return nil, "mismatch"
		}
		j := len(out[h.Path])
		if j >= len(paths[h.Path].Hops) {
			return nil, "mismatch"
		}
		want := paths[h.Path].Hops[j]
		amt, ok := new(big.Int).SetString(h.ToAmount, 10)
		// Every decoded hop has a pool; lifiPaths' fallback and unknown-venue hops do not.
		// Aquarius pools are only a hash prefix in the transaction, so only
		// contract-ID pools can be compared, and only when the estimate names one.
		poolDiffers := strkey.IsValidContractAddress(want.Pool) && h.Pool != "" && h.Pool != want.Pool
		if want.Pool == "" || poolDiffers || label(h.FromToken.Address) != want.From ||
			label(h.ToToken.Address) != want.To || !ok || amt.Sign() <= 0 {
			return nil, "mismatch"
		}
		if j == 0 {
			in, ok := new(big.Int).SetString(h.FromAmount, 10)
			if !ok || in.Sign() <= 0 {
				return nil, "mismatch"
			}
			ins[h.Path] = in
		}
		out[h.Path] = append(out[h.Path], amt)
	}
	for i := range paths {
		if len(out[i]) != len(paths[i].Hops) || ins[i] == nil {
			return nil, "mismatch"
		}
	}
	if !sameShares(ins, amounts) {
		return nil, "mismatch"
	}
	return out, "attached"
}

// sameShares reports whether each ins[i]/sum(ins) is within 1 bp of
// amounts[i]/sum(amounts); integer rounding of a fee taken before the split
// moves a share by far less.
func sameShares(ins, amounts []*big.Int) bool {
	sumIn, sumAmt := new(big.Int), new(big.Int)
	for i := range ins {
		if amounts[i] == nil || amounts[i].Sign() <= 0 {
			return false
		}
		sumIn.Add(sumIn, ins[i])
		sumAmt.Add(sumAmt, amounts[i])
	}
	// |in*sumAmt - amt*sumIn| * 10000 <= sumIn*sumAmt
	limit := new(big.Int).Mul(sumIn, sumAmt)
	for i := range ins {
		d := new(big.Int).Mul(ins[i], sumAmt)
		d.Sub(d, new(big.Int).Mul(amounts[i], sumIn)).Abs(d).Mul(d, big.NewInt(10000))
		if d.Cmp(limit) > 0 {
			return false
		}
	}
	return true
}

// setHopAmounts formats raw onto the labelled paths, or sets none: a route
// with only some hop amounts would read as complete. A middle token that
// labelSACHops left as a contract ID (not a SAC, or its read failed) has no
// known decimals here.
func setHopAmounts(paths []types.SwapPath, raw [][]*big.Int, from, to Asset, fromDecimals, toDecimals int) string {
	formatted := make([][]string, len(paths))
	for i, p := range paths {
		for j, h := range p.Hops {
			var dec int
			switch {
			case h.To == to.ID:
				dec = toDecimals
			case h.To == from.ID:
				dec = fromDecimals
			case strkey.IsValidContractAddress(h.To):
				return "no_decimals"
			default:
				dec = ClassicDecimals
			}
			formatted[i] = append(formatted[i], FormatUnits(raw[i][j], dec))
		}
	}
	for i := range paths {
		for j := range paths[i].Hops {
			paths[i].Hops[j].ToAmount = formatted[i][j]
		}
	}
	return "attached"
}
