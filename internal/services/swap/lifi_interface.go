package swap

import (
	"math/big"

	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

// lifiInterface is one aggregator LI.FI's swap contract can delegate to,
// named by params.interface in the swap call. What depends on the
// aggregator's own layout lives on its entry; the envelope, fee, auth and
// time checks around it are shared. See the swap README for adding one.
type lifiInterface struct {
	// Aggregator is the mainnet contract the auth tree must call. Pinned,
	// like the other LI.FI addresses, so a change goes through review.
	Aggregator string
	// SwapFn is the aggregator function in the auth tree.
	SwapFn xdr.ScSymbol
	// ArgCount is the length of params.args.
	ArgCount int
	// checkArgs checks params.args past Args[0], the account, which is shared.
	checkArgs func(call *lifiCall, want lifiExpect) error
	// aggregatorIn checks the aggregator call's arguments past Args[0], the
	// account, and returns the input amount its transfer must move.
	aggregatorIn func(fn xdr.InvokeContractArgs, call *lifiCall, want lifiExpect) (*big.Int, bool)
	// paths reads the display route; nil amounts means a stand-in route
	// rather than one read from the transaction.
	paths func(call *lifiCall, from, to Asset, fromContract, toContract string, m *metrics.Swap) ([]types.SwapPath, []*big.Int)
}

// lifiInterfaces is every aggregator the backend can verify, by the symbol
// LI.FI puts in params.interface. A quote through any other is refused.
var lifiInterfaces = map[xdr.ScSymbol]*lifiInterface{
	lifiSoroswapInterface: &lifiSoroswap,
	lifiXoxnoInterface:    &lifiXoxno,
}
