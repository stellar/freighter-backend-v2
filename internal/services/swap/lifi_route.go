package swap

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/stellar/go-stellar-sdk/xdr"
)

var errNotLifiCall = errors.New("not a LI.FI swap call")

// lifiCall is the decoded argument tree of LI.FI's swap invocation. Iface is
// the aggregator params.interface names; Args is its args vec, laid out as
// that aggregator defines.
type lifiCall struct {
	Swap  xdr.InvokeContractArgs
	Iface *lifiInterface
	Args  []xdr.ScVal
	// Auth is the operation's auth entries, for readers that size the
	// display route from what the tree moves. Unverified on the quote path;
	// only checkLifiAuth, at build, verifies it.
	Auth []xdr.SorobanAuthorizationEntry
	Fees []xdr.ScVal
	// SwapStepIn and SwapStepFee are what LI.FI's quote says its swap step
	// receives and the fees taken from that input; nil when it says neither.
	// Display only: unverified.
	SwapStepIn, SwapStepFee *big.Int
	MinAmountOut            *big.Int
	Receiver                string
}

func decodeLifiCall(env xdr.TransactionEnvelope) (*lifiCall, error) {
	if env.Type != xdr.EnvelopeTypeEnvelopeTypeTx || env.V1 == nil {
		return nil, errNotLifiCall
	}
	ops := env.V1.Tx.Operations
	if len(ops) != 1 || ops[0].Body.InvokeHostFunctionOp == nil {
		return nil, errNotLifiCall
	}
	ic := ops[0].Body.InvokeHostFunctionOp.HostFunction.InvokeContract
	if ic == nil || len(ic.Args) != 2 {
		return nil, errNotLifiCall
	}
	params := ic.Args[0]
	ifaceVal, _ := scField(params, "interface")
	name, _ := ifaceVal.GetSym()
	iface := lifiInterfaces[name]
	argsVal, ok := scField(params, "args")
	args := scVec(argsVal)
	if iface == nil {
		return nil, fmt.Errorf("%w: interface %q not supported", errNotLifiCall, name)
	}
	if !ok || len(args) != iface.ArgCount {
		return nil, errNotLifiCall
	}
	feesVal, ok := scField(params, "fees")
	if !ok {
		return nil, errNotLifiCall
	}
	if _, isVec := feesVal.GetVec(); !isVec {
		return nil, errNotLifiCall
	}
	minVal, ok := scField(params, "min_amount_out")
	if !ok {
		return nil, errNotLifiCall
	}
	minOut, ok := scI128(minVal)
	if !ok {
		return nil, errNotLifiCall
	}
	receiver := scAddr(ic.Args[1])
	if receiver == "" {
		return nil, errNotLifiCall
	}
	return &lifiCall{Swap: *ic, Iface: iface, Args: args, Auth: ops[0].Body.InvokeHostFunctionOp.Auth, Fees: scVec(feesVal), MinAmountOut: minOut, Receiver: receiver}, nil
}

// endpointLabel maps the sold and bought contracts to the IDs the client asked
// for and leaves every other token as its contract ID.
func endpointLabel(from, to Asset, fromContract, toContract string) func(string) string {
	return func(c string) string {
		switch c {
		case fromContract:
			return from.ID
		case toContract:
			return to.ID
		}
		return c
	}
}

// shareString formats n/d with up to 4 decimals, trailing zeros trimmed.
func shareString(n, d *big.Int) string {
	s := new(big.Rat).SetFrac(n, d).FloatString(4)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}
