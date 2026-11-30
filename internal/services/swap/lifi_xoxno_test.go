package swap

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

	input := contractIDOf(t, "XLM")
	*childByFn(t, &env, "transfer") = contractCall(t, input, "transfer", account, anyAddrVal(t, lifiFeeRecipient), i128Val(250000))
	invoke := contractCall(t, xoxnoTestRouter, "execute_strategy", account, i128Val(99750000), bytesVal(strategy))
	invoke.SubInvocations = []xdr.SorobanAuthorizedInvocation{
		contractCall(t, input, "transfer", account, anyAddrVal(t, xoxnoTestRouter), i128Val(99750000)),
	}
	*childByFn(t, &env, "swap_exact_in") = invoke
	return env
}

func TestLifiXoxnoQuoteAndBuild(t *testing.T) {
	env := xoxnoTestEnvelope(t)
	var response LifiQuote
	require.NoError(t, json.Unmarshal(lifiFixture(t, "lifi_quote_xlm_usdc_trust.json"), &response))
	response.Estimate.ToAmount = "12108454"
	response.Estimate.ToAmountMin = "12047911"
	response.Estimate.FeeCosts = response.Estimate.FeeCosts[:1]
	var err error
	response.TransactionRequest.Data, err = xdr.MarshalBase64(env)
	require.NoError(t, err)
	body, err := json.Marshal(response)
	require.NoError(t, err)
	source := lifiBuildSource(t, env, http.StatusOK, body)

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
	built := decodeEnv(t, x)
	assert.Equal(t, env.V1.Tx.Operations, built.V1.Tx.Operations)
	assert.Equal(t, uint32(built.V1.Tx.Ext.SorobanData.ResourceFee)+1000, uint32(built.V1.Tx.Fee))
	assert.Empty(t, built.V1.Signatures)
	request.MinOut = "1.2047912"
	_, err = source.BuildTx(context.Background(), request)
	assert.ErrorIs(t, err, ErrQuoteMoved)
}

func TestLifiXoxnoAuthWithNestedTrust(t *testing.T) {
	env := xoxnoTestEnvelope(t)
	want := trustExpect(t, env)
	trust := *childByFn(t, &env, "trust")
	aggregator := childByFn(t, &env, "execute_strategy")
	aggregator.SubInvocations = append(aggregator.SubInvocations, trust)
	children := rootChildren(&env)
	*children = []xdr.SorobanAuthorizedInvocation{*childByFn(t, &env, "transfer"), *aggregator}
	require.NoError(t, checkLifiTx(env, want))

	want.ToClassic = false
	assert.ErrorIs(t, checkLifiTx(env, want), ErrCheckFailed)
	want.ToClassic = true
	*children = append(*children, trust)
	assert.ErrorIs(t, checkLifiTx(env, want), ErrCheckFailed)
}

func TestLifiXoxnoBuildRejectsIncorrectParamsAndAuth(t *testing.T) {
	tests := []struct {
		name   string
		check  string
		change func(*testing.T, *xdr.TransactionEnvelope)
	}{
		{"unknown interface", "swap params", func(t *testing.T, env *xdr.TransactionEnvelope) {
			setField(t, swapParams(env), "interface", symVal("unknown"))
		}},
		{"wrong input amount", "args amount in", func(t *testing.T, env *xdr.TransactionEnvelope) {
			scVec(mustField(t, swapParams(env), "args"))[1] = i128Val(99999999)
		}},
		{"wrong payload token", "swap params", func(t *testing.T, env *xdr.TransactionEnvelope) {
			setField(t, swapParams(env), "token_out", addrVal(t, otherContract))
		}},
		{"malformed payload", "swap params", func(t *testing.T, env *xdr.TransactionEnvelope) {
			scVec(mustField(t, swapParams(env), "args"))[2] = bytesVal([]byte{1, 2, 3})
		}},
		{"fee above cap", "fee bps", func(t *testing.T, env *xdr.TransactionEnvelope) {
			fee := scVec(mustField(t, swapParams(env), "fees"))[0]
			setField(t, fee, "fee_bps", i128Val(26))
		}},
		{"wrong aggregator", "auth child", func(t *testing.T, env *xdr.TransactionEnvelope) {
			fn := childByFn(t, env, "execute_strategy").Function.ContractFn
			fn.ContractAddress = addrVal(t, otherContract).MustAddress()
		}},
		{"different authorized payload", "auth aggregator", func(t *testing.T, env *xdr.TransactionEnvelope) {
			fn := childByFn(t, env, "execute_strategy").Function.ContractFn
			fn.Args[2] = bytesVal([]byte{1, 2, 3})
		}},
		{"wrong transfer recipient", "auth aggregator", func(t *testing.T, env *xdr.TransactionEnvelope) {
			transfer := childByFn(t, env, "execute_strategy").SubInvocations[0].Function.ContractFn
			transfer.Args[1] = addrVal(t, otherContract)
		}},
		{"wrong total debit", "auth sum", func(t *testing.T, env *xdr.TransactionEnvelope) {
			fee := childByFn(t, env, "transfer").Function.ContractFn
			fee.Args[2] = i128Val(249999)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := xoxnoTestEnvelope(t)
			want := trustExpect(t, env)
			tc.change(t, &env)
			syncRoot(&env)
			err := checkLifiTx(env, want)
			require.ErrorIs(t, err, ErrCheckFailed)
			assert.ErrorContains(t, err, tc.check)
		})
	}
}
