package swap

import (
	"encoding/hex"
	"math/big"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

const lifiSoroswapInterface xdr.ScSymbol = "soroswap_aggregator_v3"

// SoroswapAggregator is Soroswap's aggregator contract on mainnet.
const SoroswapAggregator = "CARVQXFP4JF5ELLXUMQ6DALR346YVGBMQOHB4ENA7SSVXAYABXLBDDC4"

// lifiSoroswap is Soroswap's aggregator. params.args is
// (account, token_in, amount_in, token_out, min_out, distribution, partner).
var lifiSoroswap = lifiInterface{
	Aggregator:   SoroswapAggregator,
	SwapFn:       "swap_exact_in",
	ArgCount:     7,
	checkArgs:    checkSoroswapArgs,
	aggregatorIn: soroswapAggregatorIn,
	paths:        lifiPaths,
}

func checkSoroswapArgs(call *lifiCall, want lifiExpect) error {
	a := call.Args
	if scAddr(a[1]) != want.FromContract {
		return checkFailed("args token in")
	}
	if scAddr(a[3]) != want.ToContract {
		return checkFailed("args token out")
	}
	if argMin, ok := scI128(a[4]); !ok || argMin.Cmp(call.MinAmountOut) != 0 {
		return checkFailed("args min out")
	}
	partnerBps, _ := scField(a[6], "bps")
	if bps, ok := scU32(partnerBps); !ok || bps > lifiMaxFeeBps {
		return checkFailed("partner bps")
	}
	// The aggregator resolves the partner's fee recipient from this id.
	partnerID, _ := scField(a[6], "id")
	if sym, ok := partnerID.GetSym(); !ok || string(sym) != want.PartnerID {
		return checkFailed("partner id")
	}
	return nil
}

// soroswapAggregatorIn reads swap_exact_in(Account, From, y, To, …).
func soroswapAggregatorIn(fn xdr.InvokeContractArgs, _ *lifiCall, want lifiExpect) (*big.Int, bool) {
	if len(fn.Args) < 4 || scAddr(fn.Args[1]) != want.FromContract || scAddr(fn.Args[3]) != want.ToContract {
		return nil, false
	}
	return scI128(fn.Args[2])
}

// lifiVenues maps the aggregator's venue symbols to display names. A symbol
// not listed is displayed as is.
var lifiVenues = map[string]string{"Aqua": "Aquarius", "Sushi": "SushiSwap", "Soroswap": "Soroswap"}

// lifiPaths turns the call's distribution into display paths. An entry with a
// venue the parser does not know becomes one pool-less hop under that venue's
// own name, so its share and the other entries' detail survive; the venue is
// counted as a pass-through. An entry that cannot be read at all collapses the
// whole result to one direct Soroswap path, so the route is still shown, and
// is counted as unknown.
func lifiPaths(call *lifiCall, from, to Asset, fromContract, toContract string, m *metrics.Swap) ([]types.SwapPath, []*big.Int) {
	fallback := func(venue string) ([]types.SwapPath, []*big.Int) {
		metrics.RecordSwapUnknownHop(m, venue)
		return []types.SwapPath{{Share: "1", Hops: []types.SwapHop{{Venue: "Soroswap", From: from.ID, To: to.ID}}}}, nil
	}
	if call == nil || len(call.Args) != 7 {
		return fallback("")
	}
	label := endpointLabel(from, to, fromContract, toContract)

	entries := scVec(call.Args[5])
	// Recorded only when the route is returned: a pass-through in a route that
	// then collapses was never served.
	var passthrough []string
	amounts := make([]*big.Int, len(entries))
	paths := make([]types.SwapPath, len(entries))
	total := new(big.Int)
	for i, e := range entries {
		amtVal, _ := scField(e, "amount_in")
		amt, ok := scI128(amtVal)
		if !ok || amt.Sign() <= 0 {
			return fallback("")
		}
		hopsVal, _ := scField(e, "hops")
		hopVals := scVec(hopsVal)
		if len(hopVals) == 0 {
			return fallback("")
		}
		unknown := ""
		for _, hv := range hopVals {
			hop := scVec(hv)
			if len(hop) != 2 {
				return fallback("")
			}
			venue := scSym(hop[0])
			if venue == "" {
				return fallback("")
			}
			if _, known := lifiVenues[venue]; !known {
				// Only a symbol (32 bytes at most) is passed through to the client.
				if _, isSym := hop[0].GetSym(); !isSym {
					return fallback(venue)
				}
				passthrough = append(passthrough, venue)
				if unknown == "" {
					unknown = venue
				}
				continue
			}
			hops, ok := readHop(venue, hop[1])
			if !ok {
				return fallback(venue)
			}
			for _, h := range hops {
				h.From, h.To = label(h.From), label(h.To)
				paths[i].Hops = append(paths[i].Hops, h)
			}
		}
		if unknown != "" {
			// The unknown hop's tokens are not decoded, so the entry is shown
			// as one hop rather than a chain with a gap in it.
			paths[i].Hops = []types.SwapHop{{Venue: unknown, From: from.ID, To: to.ID}}
		}
		amounts[i] = amt
		total.Add(total, amt)
	}
	if len(entries) == 0 {
		return fallback("")
	}
	for i := range paths {
		paths[i].Share = shareString(amounts[i], total)
	}
	for _, venue := range passthrough {
		metrics.RecordSwapPassthroughHop(m, venue)
	}
	return paths, amounts
}

// readHop reads one venue hop; From/To are contract IDs.
func readHop(venue string, body xdr.ScVal) ([]types.SwapHop, bool) {
	name, known := lifiVenues[venue]
	if !known {
		return nil, false
	}
	field := func(k string) string {
		v, _ := scField(body, k)
		return scAddr(v)
	}
	switch venue {
	case "Soroswap", "Sushi":
		poolKey := "pair"
		if venue == "Sushi" {
			poolKey = "pool"
		}
		h := types.SwapHop{Venue: name, From: field("token_in"), To: field("token_out"), Pool: field(poolKey)}
		if h.From == "" || h.To == "" || h.Pool == "" {
			return nil, false
		}
		return []types.SwapHop{h}, true
	case "Aqua":
		prev := field("token_in")
		stepsVal, _ := scField(body, "steps")
		steps := scVec(stepsVal)
		if prev == "" || len(steps) == 0 {
			return nil, false
		}
		out := make([]types.SwapHop, 0, len(steps))
		for _, sv := range steps {
			step := scVec(sv)
			if len(step) != 3 {
				return nil, false
			}
			hash, ok := step[1].GetBytes()
			next := scAddr(step[2])
			if !ok || len(hash) != 32 || next == "" {
				return nil, false
			}
			out = append(out, types.SwapHop{Venue: name, From: prev, To: next, Pool: hex.EncodeToString(hash[:4]) + "…"})
			prev = next
		}
		return out, true
	}
	return nil, false
}
