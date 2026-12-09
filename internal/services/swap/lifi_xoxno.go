package swap

import (
	"bytes"
	"encoding/binary"
	"math/big"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

const (
	lifiXoxnoInterface xdr.ScSymbol = "xoxno"
	xoxnoSwapFn        xdr.ScSymbol = "execute_strategy"
)

// XoxnoAggregator is XOXNO's aggregator contract on mainnet.
const XoxnoAggregator = "CCVENFSVCBYDHVOACFZXMNNYVOZ3LKXPZYU5LUI4N7KTXOKRVYD7F3TR"

// xoxnoLifiReferral is LI.FI's referral on XOXNO's aggregator. The strategy
// names the referral whose on-chain fee the aggregator charges, and other
// referrals charge more, so it is pinned like Soroswap's partner id.
const xoxnoLifiReferral = 3

// lifiXoxno is XOXNO's aggregator. params.args is (account, amount_in,
// strategy), where the strategy is an XDR-encoded instruction stream the
// aggregator executes; the auth tree calls execute_strategy(account, net,
// strategy) with the same strategy bytes.
var lifiXoxno = lifiInterface{
	Aggregator:   XoxnoAggregator,
	SwapFn:       xoxnoSwapFn,
	ArgCount:     3,
	checkArgs:    checkXoxnoArgs,
	aggregatorIn: xoxnoAggregatorIn,
	paths:        lifiXoxnoPaths,
}

func checkXoxnoArgs(call *lifiCall, want lifiExpect) error {
	if amount, ok := scI128(call.Args[1]); !ok || amount.Cmp(want.Amount) != 0 {
		return checkFailed("args amount in")
	}
	strategy := decodeXoxnoStrategy(call.Args[2], want.FromContract, want.ToContract)
	if strategy == nil {
		return checkFailed("xoxno strategy")
	}
	// The aggregator enforces the strategy's own minimum, so it must be the
	// one the user reviewed, as Soroswap's args[4] must.
	if strategy.minOut.Cmp(call.MinAmountOut) != 0 {
		return checkFailed("xoxno min out")
	}
	if strategy.referral != xoxnoLifiReferral {
		return checkFailed("xoxno referral")
	}
	return nil
}

// xoxnoAggregatorIn reads execute_strategy(Account, y, strategy), whose
// strategy must be byte-for-byte the one in params.args.
func xoxnoAggregatorIn(fn xdr.InvokeContractArgs, call *lifiCall, _ lifiExpect) (*big.Int, bool) {
	if len(fn.Args) != 3 {
		return nil, false
	}
	inner, ok := fn.Args[2].GetBytes()
	outer, ok2 := call.Args[2].GetBytes()
	if !ok || !ok2 || !bytes.Equal(inner, outer) {
		return nil, false
	}
	return scI128(fn.Args[1])
}

const (
	xoxnoHeaderLen = 10
	xoxnoOpLen     = 5
	xoxnoWeightLen = 3
	xoxnoAll       = 0
	xoxnoPrev      = 1
	xoxnoFixedBase = 2
	xoxnoPPMBase   = 128
	xoxnoPPM       = 1_000_000
	// xoxnoMaxOps and xoxnoMaxWeights bound the instruction stream; the
	// aggregator rejects longer ones.
	xoxnoMaxOps     = 48
	xoxnoMaxWeights = 32
	// xoxnoMaxStrategyBytes bounds the strategy before its own decode; the
	// envelope around it is bounded only by the 1 MiB response cap. One-byte
	// indexes limit a real strategy to 256 assets and amounts, well under this.
	xoxnoMaxStrategyBytes = 32 << 10
)

// xoxnoVenues maps XOXNO's venue ids to display names; a blank id is one we
// have not seen named, and a route through it is shown as one XOXNO hop.
var xoxnoVenues = [8]string{"Soroswap", "Aquarius", "Phoenix", "SushiSwap", "Comet", "", "", "Curve"}

type xoxnoStrategy struct {
	version      byte
	referral     uint32
	ops, weights []byte
	assets       []xdr.ScVal
	amounts      []xdr.ScVal
	minOut       *big.Int
}

// decodeXoxnoStrategy reads the strategy's header and the fields it names:
// the input and output assets, which must be from and to, the minimum
// output and the referral. It does not interpret the instructions: LI.FI's
// swap contract refuses a swap that delivers the receiver less than
// min_amount_out, whatever the aggregator runs (swap README).
func decodeXoxnoStrategy(value xdr.ScVal, from, to string) *xoxnoStrategy {
	payload, ok := value.GetBytes()
	var strategy xdr.ScVal
	if !ok || len(payload) > xoxnoMaxStrategyBytes || from == "" || to == "" || from == to ||
		xdr.SafeUnmarshal(payload, &strategy) != nil {
		return nil
	}
	opsVal, _ := scField(strategy, "ops")
	ops, _ := opsVal.GetBytes()
	if len(ops) < xoxnoHeaderLen || (ops[0] != 1 && ops[0] != 2) {
		return nil
	}
	count, weights := int(ops[8]), int(ops[9])
	weightsAt := xoxnoHeaderLen + xoxnoOpLen*count
	if count == 0 || count > xoxnoMaxOps || weights > xoxnoMaxWeights || len(ops) != weightsAt+xoxnoWeightLen*weights {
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
	return &xoxnoStrategy{ops[0], binary.BigEndian.Uint32(ops[4:8]), ops[xoxnoHeaderLen:weightsAt], ops[weightsAt:], assets, amounts, minOut}
}

// lifiXoxnoPaths reads a version 1 strategy into display paths, sized from
// the net input the auth tree moves into the aggregator, less the fees LI.FI's
// swap step states when that step ties to it. Anything it cannot read is
// shown as one XOXNO hop and counted as a collapsed route.
func lifiXoxnoPaths(call *lifiCall, from, to Asset, fromContract, toContract string, m *metrics.Swap) ([]types.SwapPath, []*big.Int) {
	if call != nil {
		strategy := decodeXoxnoStrategy(call.Args[2], fromContract, toContract)
		net := xoxnoNetInput(call)
		// XOXNO takes its fee from net before splitting it, and LI.FI's hop
		// estimates start after the fee; sizing the split from net would
		// make every hop amount a mismatch.
		if net != nil && call.SwapStepIn != nil && call.SwapStepIn.Cmp(net) == 0 && call.SwapStepFee.Cmp(net) < 0 {
			net = new(big.Int).Sub(net, call.SwapStepFee)
		}
		if strategy != nil && strategy.version == 1 && net != nil && net.Sign() > 0 {
			label := endpointLabel(from, to, fromContract, toContract)
			if paths, amounts := strategy.paths(fromContract, toContract, net, label); len(paths) > 0 {
				return paths, amounts
			}
		}
	}
	metrics.RecordSwapUnknownHop(m, "")
	return []types.SwapPath{{Share: "1", Hops: []types.SwapHop{{Venue: "XOXNO", From: from.ID, To: to.ID}}}}, nil
}

// xoxnoNetInput is the amount the auth tree moves into the aggregator for
// this call's strategy; display only.
func xoxnoNetInput(call *lifiCall) *big.Int {
	if len(call.Auth) != 1 {
		return nil
	}
	for _, child := range call.Auth[0].RootInvocation.SubInvocations {
		fn, ok := contractFn(child)
		if !ok || addrString(fn.ContractAddress) != XoxnoAggregator || fn.FunctionName != xoxnoSwapFn {
			continue
		}
		if y, ok := xoxnoAggregatorIn(fn, call, lifiExpect{}); ok {
			return y
		}
	}
	return nil
}

// paths walks the instructions. Each forward path starts by drawing from the
// input token's remaining balance; a Prev instruction spends the preceding
// hop's output.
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
		if at+xoxnoWeightLen > len(s.weights) {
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
