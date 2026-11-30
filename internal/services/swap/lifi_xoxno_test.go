package swap

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

const (
	xoxnoTestRouter = "CCVENFSVCBYDHVOACFZXMNNYVOZ3LKXPZYU5LUI4N7KTXOKRVYD7F3TR"
	// XOXNO quote API routeXdr for 9.975 XLM to USDC at 0.5% slippage.
	xoxnoTestRoute = "AAAAEQAAAAEAAAADAAAADwAAAAdhbW91bnRzAAAAABAAAAABAAAAAQAAAAoAAAAAAAAAAAAAAAAAt9YnAAAADwAAAAZhc3NldHMAAAAAABAAAAABAAAAAwAAABIAAAABJbT82FmuwvpjSEOMSJs8PBDJi20hvk/TyzDLaJU++XcAAAASAAAAAa3vzlmu5Slo92Bh1JTCUlt1ZZ+kKWpl9JnvKeVkd+SWAAAAEgAAAAFOKMq33nPyGnLDFPIU2W2jUUiShHdABJPjEW7pvCVp4AAAAA8AAAADb3BzAAAAAA0AAAAPAQABAAAAAAABAAIAAgABAA=="
)

func xoxnoTestEnvelope(t *testing.T) xdr.TransactionEnvelope {
	t.Helper()
	env := decodeEnv(t, trustFixtureXDR(t))
	strategy, err := base64.StdEncoding.DecodeString(xoxnoTestRoute)
	require.NoError(t, err)
	account := anyAddrVal(t, lifiTestAccount)
	setField(t, swapParams(&env), "interface", symVal("xoxno"))
	setField(t, swapParams(&env), "args", vecVal(account, i128Val(100000000), bytesVal(strategy)))
	setField(t, swapParams(&env), "min_amount_out", i128Val(12047911))
	syncRoot(&env)

	invoke := contractCall(t, xoxnoTestRouter, "execute_strategy", account, i128Val(99750000), bytesVal(strategy))
	invoke.SubInvocations = []xdr.SorobanAuthorizedInvocation{
		contractCall(t, contractIDOf(t, "XLM"), "transfer", account, anyAddrVal(t, xoxnoTestRouter), i128Val(99750000)),
		*childByFn(t, &env, "trust"),
	}
	*rootChildren(&env) = []xdr.SorobanAuthorizedInvocation{*childByFn(t, &env, "transfer"), invoke}
	return env
}

func xoxnoTestSource(t *testing.T, env xdr.TransactionEnvelope) *LifiSource {
	t.Helper()
	encoded, err := xdr.MarshalBase64(env)
	require.NoError(t, err)
	body := fmt.Appendf(nil, `{
		"action": {"fromAmount": "100000000"},
		"estimate": {"toAmount": "12108454", "toAmountMin": "12047911"},
		"transactionRequest": {"data": %q}
	}`, encoded)
	return lifiBuildSource(t, env, http.StatusOK, body)
}

func TestLifiXoxnoQuoteAndBuild(t *testing.T) {
	env := xoxnoTestEnvelope(t)
	source := xoxnoTestSource(t, env)

	route, err := source.Quote(context.Background(), lifiReq("10"))
	require.NoError(t, err)
	assert.Equal(t, "lifi", route.Source)
	assert.Equal(t, "1.2108454", route.ToAmount)
	assert.Equal(t, []types.SwapPath{{Share: "1", Hops: []types.SwapHop{{
		Venue: "XOXNO", From: "XLM", To: "USDC:" + usdcIssuer,
	}}}}, route.Paths)

	request := lifiBuildReq(t, env)
	x, err := source.BuildTx(context.Background(), request)
	require.NoError(t, err)
	assert.Equal(t, env.Operations(), decodeEnv(t, x).Operations())
	request.MinOut = "1.2047912"
	_, err = source.BuildTx(context.Background(), request)
	assert.ErrorIs(t, err, ErrQuoteMoved)
}

func TestLifiXoxnoBuildRejectsIncorrectParamsAndAuth(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *xdr.TransactionEnvelope){
		"wrong aggregator": func(t *testing.T, env *xdr.TransactionEnvelope) {
			fn := childByFn(t, env, "execute_strategy").Function.ContractFn
			fn.ContractAddress = addrVal(t, otherContract).MustAddress()
		},
		"different authorized strategy": func(t *testing.T, env *xdr.TransactionEnvelope) {
			fn := childByFn(t, env, "execute_strategy").Function.ContractFn
			fn.Args[2] = bytesVal([]byte{1, 2, 3})
		},
		"wrong strategy token": func(t *testing.T, env *xdr.TransactionEnvelope) {
			args := scVec(mustField(t, swapParams(env), "args"))
			var strategy xdr.ScVal
			require.NoError(t, xdr.SafeUnmarshal(args[2].MustBytes(), &strategy))
			assets := scVec(mustField(t, strategy, "assets"))
			assets[1] = addrVal(t, otherContract)
			encoded, err := strategy.MarshalBinary()
			require.NoError(t, err)
			args[2] = bytesVal(encoded)
			childByFn(t, env, "execute_strategy").Function.ContractFn.Args[2] = args[2]
			syncRoot(env)
		},
		"duplicate trust": func(t *testing.T, env *xdr.TransactionEnvelope) {
			trust := childByFn(t, env, "execute_strategy").SubInvocations[1]
			*rootChildren(env) = append(*rootChildren(env), trust)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := xoxnoTestEnvelope(t)
			request := lifiBuildReq(t, env)
			change(t, &env)
			_, err := xoxnoTestSource(t, env).BuildTx(context.Background(), request)
			assert.ErrorIs(t, err, ErrCheckFailed)
		})
	}
}
