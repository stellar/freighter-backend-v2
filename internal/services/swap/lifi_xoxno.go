package swap

import (
	"bytes"
	"math/big"

	"github.com/stellar/go-stellar-sdk/xdr"
)

// LI.FI mainnet router proposal 19 registers this contract under xoxno.
const xoxnoAggregator = "CCVENFSVCBYDHVOACFZXMNNYVOZ3LKXPZYU5LUI4N7KTXOKRVYD7F3TR"

// validXoxnoStrategy reads the token pair and minimum from the StrategyPayload
// header. The pinned XOXNO contract validates the instructions and enforces its
// minimum. LI.FI independently enforces the reviewed minimum on the outer swap.
func validXoxnoStrategy(value xdr.ScVal, from, to string) bool {
	payload, ok := value.GetBytes()
	if !ok || from == "" || to == "" || from == to {
		return false
	}
	var strategy xdr.ScVal
	if err := xdr.SafeUnmarshal(payload, &strategy); err != nil {
		return false
	}
	opsVal, _ := scField(strategy, "ops")
	ops, ok := opsVal.GetBytes()
	const headerLen = 10
	if !ok || len(ops) < headerLen || (ops[0] != 1 && ops[0] != 2) {
		return false
	}
	// Versions 1 and 2 use five bytes per instruction and three per split weight.
	count, weights := int(ops[8]), int(ops[9])
	if count == 0 || count > 48 || weights > 32 || len(ops) != headerLen+5*count+3*weights {
		return false
	}
	assetsVal, _ := scField(strategy, "assets")
	amountsVal, _ := scField(strategy, "amounts")
	assets, amounts := scVec(assetsVal), scVec(amountsVal)
	input, output, minimum := int(ops[1]), int(ops[2]), int(ops[3])
	if input >= len(assets) || output >= len(assets) || minimum >= len(amounts) {
		return false
	}
	minOut, ok := scI128(amounts[minimum])
	return ok && minOut.Sign() > 0 && scAddr(assets[input]) == from && scAddr(assets[output]) == to
}

// xoxnoAmount checks execute_strategy and the account's nested authorizations.
// LI.FI replaces argument 1 with the net input after its own fee.
func xoxnoAmount(inv xdr.SorobanAuthorizedInvocation, fn xdr.InvokeContractArgs, call *lifiCall, want lifiExpect) (*big.Int, bool) {
	if len(fn.Args) != 3 || scAddr(fn.Args[0]) != want.Account {
		return nil, false
	}
	amount, ok := scI128(fn.Args[1])
	if !ok || amount.Sign() <= 0 {
		return nil, false
	}
	payload, ok := fn.Args[2].GetBytes()
	outer, _ := call.Args[2].GetBytes()
	if !ok || !bytes.Equal(payload, outer) {
		return nil, false
	}
	var sawTransfer, sawTrust bool
	for _, child := range inv.SubInvocations {
		sub, ok := contractFn(child)
		if !ok || len(child.SubInvocations) != 0 {
			return nil, false
		}
		contract := addrString(sub.ContractAddress)
		switch {
		case contract == want.FromContract && sub.FunctionName == "transfer":
			moved, ok := transferAmount(sub, want.Account, xoxnoAggregator)
			if !ok || sawTransfer || moved.Cmp(amount) != 0 {
				return nil, false
			}
			sawTransfer = true
		case contract == want.ToContract && sub.FunctionName == "trust":
			if sawTrust || !want.ToClassic || len(sub.Args) != 1 || scAddr(sub.Args[0]) != want.Account {
				return nil, false
			}
			sawTrust = true
		default:
			return nil, false
		}
	}
	if !sawTransfer {
		return nil, false
	}
	return amount, sawTrust
}
