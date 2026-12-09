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
// nil and the reason. Paths and amounts (each path's amount_in) come from the
// signed transaction, so an estimate is used only when its hops match them hop
// for hop (position, tokens, pool) and each path's first-hop input equals
// amount_in; otherwise the route is shown without amounts rather than with
// numbers for a route not being signed. The estimate's venue names are not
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
	seen := make([]bool, len(paths))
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
			if !ok || in.Cmp(amounts[h.Path]) != 0 {
				return nil, "mismatch"
			}
			seen[h.Path] = true
		}
		out[h.Path] = append(out[h.Path], amt)
	}
	for i := range paths {
		if len(out[i]) != len(paths[i].Hops) || !seen[i] {
			return nil, "mismatch"
		}
	}
	return out, "attached"
}

// lifiSwapStep reads the quote's one swap step: its input and the sum of the
// fees it takes from that input, all in token. It returns nils unless there is
// exactly one swap step and every included fee is in token.
func lifiSwapStep(q *LifiQuote, token string) (in, fee *big.Int) {
	var steps []struct {
		Type   string `json:"type"`
		Action struct {
			FromAmount string `json:"fromAmount"`
			FromToken  struct {
				Address string `json:"address"`
			} `json:"fromToken"`
		} `json:"action"`
		Estimate struct {
			FeeCosts []struct {
				Amount   string `json:"amount"`
				Included bool   `json:"included"`
				Token    struct {
					Address string `json:"address"`
				} `json:"token"`
			} `json:"feeCosts"`
		} `json:"estimate"`
	}
	if json.Unmarshal(q.IncludedSteps, &steps) != nil {
		return nil, nil
	}
	found := false
	fee = new(big.Int)
	for _, s := range steps {
		if s.Type != "swap" {
			continue
		}
		if found || s.Action.FromToken.Address != token {
			return nil, nil
		}
		found = true
		var ok bool
		if in, ok = new(big.Int).SetString(s.Action.FromAmount, 10); !ok || in.Sign() <= 0 {
			return nil, nil
		}
		for _, c := range s.Estimate.FeeCosts {
			if !c.Included {
				continue
			}
			x, ok := new(big.Int).SetString(c.Amount, 10)
			if !ok || x.Sign() < 0 || c.Token.Address != token {
				return nil, nil
			}
			fee.Add(fee, x)
		}
	}
	if !found {
		return nil, nil
	}
	return in, fee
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
