package swap

import (
	"math/big"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

const (
	xoxnoHeaderLen = 10
	xoxnoOpLen     = 5
	xoxnoWeightLen = 3
	xoxnoAll       = 0
	xoxnoPrev      = 1
	xoxnoFixedBase = 2
	xoxnoPPMBase   = 128
	xoxnoPPM       = 1_000_000
)

var xoxnoVenues = [8]string{"Soroswap", "Aquarius", "Phoenix", "SushiSwap", "CometDex", "", "", "Curve"}

type xoxnoStrategy struct {
	version      byte
	ops, weights []byte
	assets       []xdr.ScVal
	amounts      []xdr.ScVal
}

func decodeXoxnoStrategy(value xdr.ScVal, from, to string) *xoxnoStrategy {
	payload, ok := value.GetBytes()
	var strategy xdr.ScVal
	if !ok || from == "" || to == "" || from == to || xdr.SafeUnmarshal(payload, &strategy) != nil {
		return nil
	}
	opsVal, _ := scField(strategy, "ops")
	ops, _ := opsVal.GetBytes()
	if len(ops) < xoxnoHeaderLen || (ops[0] != 1 && ops[0] != 2) {
		return nil
	}
	count, weights := int(ops[8]), int(ops[9])
	weightsAt := xoxnoHeaderLen + xoxnoOpLen*count
	if count == 0 || count > 48 || weights > 32 || len(ops) != weightsAt+xoxnoWeightLen*weights {
		return nil
	}
	assetsVal, _ := scField(strategy, "assets")
	amountsVal, _ := scField(strategy, "amounts")
	assets, amounts := scVec(assetsVal), scVec(amountsVal)
	input, output, minimum := int(ops[1]), int(ops[2]), int(ops[3])
	if input >= len(assets) || output >= len(assets) || minimum >= len(amounts) {
		return nil
	}
	minOut, ok := scI128(amounts[minimum])
	if !ok || minOut.Sign() <= 0 || scAddr(assets[input]) != from || scAddr(assets[output]) != to {
		return nil
	}
	return &xoxnoStrategy{ops[0], ops[xoxnoHeaderLen:weightsAt], ops[weightsAt:], assets, amounts}
}

func lifiXoxnoPaths(call *lifiCall, from, to Asset, fromContract, toContract string, net *big.Int) ([]types.SwapPath, []*big.Int) {
	strategy := decodeXoxnoStrategy(call.Args[2], fromContract, toContract)
	if strategy != nil && strategy.version == 1 && net.Sign() > 0 {
		label := endpointLabel(from, to, fromContract, toContract)
		if paths, amounts := strategy.paths(fromContract, toContract, net, label); len(paths) > 0 {
			return paths, amounts
		}
	}
	return []types.SwapPath{{Share: "1", Hops: []types.SwapHop{{Venue: "XOXNO", From: from.ID, To: to.ID}}}}, nil
}

// Each forward swap path starts by drawing from the input token's remaining
// balance. Prev instructions then spend the preceding hop's output.
func (s *xoxnoStrategy) paths(from, to string, net *big.Int, label func(string) string) ([]types.SwapPath, []*big.Int) {
	var paths []types.SwapPath
	var amounts []*big.Int
	remaining := new(big.Int).Set(net)
	prev := to
	for at := 0; at < len(s.ops); at += xoxnoOpLen {
		op := s.ops[at : at+xoxnoOpLen]
		venue, mode, pool, in, out := int(op[0]), op[1], int(op[2]), int(op[3]), int(op[4])
		if venue >= len(xoxnoVenues) || xoxnoVenues[venue] == "" ||
			pool >= len(s.assets) || in >= len(s.assets) || out >= len(s.assets) {
			return nil, nil
		}
		hop := types.SwapHop{Venue: xoxnoVenues[venue], Pool: scAddr(s.assets[pool]), From: scAddr(s.assets[in]), To: scAddr(s.assets[out])}
		if hop.Pool == "" || hop.From == "" || hop.To == "" || hop.From == hop.To || hop.From == to || hop.To == from {
			return nil, nil
		}
		if mode == xoxnoPrev {
			if len(paths) == 0 || hop.From != prev {
				return nil, nil
			}
		} else {
			if prev != to || hop.From != from {
				return nil, nil
			}
			amount := s.pathInput(mode, remaining)
			if amount == nil || amount.Sign() <= 0 || amount.Cmp(remaining) > 0 {
				return nil, nil
			}
			remaining.Sub(remaining, amount)
			amounts = append(amounts, amount)
			paths = append(paths, types.SwapPath{Share: shareString(amount, net)})
		}
		prev = hop.To
		hop.From, hop.To = label(hop.From), label(hop.To)
		path := &paths[len(paths)-1]
		path.Hops = append(path.Hops, hop)
	}
	if prev != to || remaining.Sign() != 0 {
		return nil, nil
	}
	return paths, amounts
}

func (s *xoxnoStrategy) pathInput(mode byte, remaining *big.Int) *big.Int {
	switch {
	case mode == xoxnoAll:
		return new(big.Int).Set(remaining)
	case mode >= xoxnoPPMBase:
		at := int(mode-xoxnoPPMBase) * xoxnoWeightLen
		if at >= len(s.weights) {
			return nil
		}
		w := s.weights[at : at+xoxnoWeightLen]
		ppm := int64(w[0])<<16 | int64(w[1])<<8 | int64(w[2])
		if ppm > xoxnoPPM {
			return nil
		}
		amount := new(big.Int).Mul(remaining, big.NewInt(ppm))
		return amount.Quo(amount, big.NewInt(xoxnoPPM))
	default:
		idx := int(mode - xoxnoFixedBase)
		if idx >= len(s.amounts) {
			return nil
		}
		amount, _ := scI128(s.amounts[idx])
		return amount
	}
}
