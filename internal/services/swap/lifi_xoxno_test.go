package swap

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

// Live /v1/quote responses LI.FI routed through XOXNO. The AQUA one opens
// the destination trustline; the EURC one does not.
const (
	xoxnoEURCFixture  = "lifi_quote_xlm_eurc_xoxno.json"
	xoxnoTrustFixture = "lifi_quote_xlm_aqua_xoxno_trust.json"
	xoxnoTestAccount  = "GDHF3HIKWM5KJAVLZBSZWUFDOEOT7IBMY22UXG4QBE326O354INLPAND"
)

type xoxnoCase struct {
	fixture, toAsset string
	trust            bool
}

var xoxnoCases = []xoxnoCase{
	{xoxnoEURCFixture, "EURC:" + eurcIssuer, false},
	{xoxnoTrustFixture, "AQUA:" + aquaIssuer, true},
}

func xoxnoQuote(t *testing.T, fixture string) LifiQuote {
	t.Helper()
	var q LifiQuote
	require.NoError(t, json.Unmarshal(lifiFixture(t, fixture), &q))
	require.NotNil(t, q.TransactionRequest)
	return q
}

func xoxnoSource(t *testing.T, env xdr.TransactionEnvelope, body []byte, m *metrics.Swap) *LifiSource {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	maxTime := int64(env.V1.Tx.Cond.TimeBounds.MaxTime)
	return NewLifiSource(LifiConfig{
		Client:       NewLifiClient(srv.URL, "", srv.Client()),
		SwapContract: lifiSwapContract,
		FeeRecipient: lifiFeeRecipient,
		PartnerID:    lifiPartnerID,
		RPC:          &fakeDecimalsRPC{fn: decimalsOf(7)},
		Now:          func() time.Time { return time.Unix(maxTime-300, 0) },
	}, m)
}

// xoxnoExpect is the expectation an untouched XOXNO fixture satisfies.
func xoxnoExpect(t *testing.T, c xoxnoCase, env xdr.TransactionEnvelope) lifiExpect {
	t.Helper()
	call, err := decodeLifiCall(env)
	require.NoError(t, err)
	require.Same(t, &lifiXoxno, call.Iface)
	return lifiExpect{
		Account:      xoxnoTestAccount,
		FromContract: contractIDOf(t, "XLM"),
		ToContract:   contractIDOf(t, c.toAsset),
		SwapContract: lifiSwapContract,
		FeeRecipient: lifiFeeRecipient,
		PartnerID:    lifiPartnerID,
		ToClassic:    true,
		Amount:       big.NewInt(1_000_000_000),
		MinOut:       new(big.Int).Set(call.MinAmountOut),
	}
}

func TestLifiXoxnoQuote(t *testing.T) {
	q := xoxnoQuote(t, xoxnoEURCFixture)
	env := decodeEnv(t, q.TransactionRequest.Data)
	m := metrics.NewSwap(prometheus.NewRegistry())
	src := xoxnoSource(t, env, lifiFixture(t, xoxnoEURCFixture), m)
	req := lifiReq("100")
	req.Account, req.ToAsset = xoxnoTestAccount, "EURC:"+eurcIssuer
	rt, err := src.Quote(context.Background(), req)
	require.NoError(t, err)

	assert.Equal(t, "9.447633", rt.ToAmount)
	assert.Contains(t, rt.Fees, types.SwapFee{Name: "XOXNO fee", Amount: "0.2394", Asset: "XLM"})
	// The strategy's one path: XLM to EURC through two Aquarius pools, read
	// from the transaction and sized by what the auth tree moves in.
	require.Len(t, rt.Paths, 1)
	assert.Equal(t, "1", rt.Paths[0].Share)
	require.Len(t, rt.Paths[0].Hops, 2)
	for _, h := range rt.Paths[0].Hops {
		assert.Equal(t, "Aquarius", h.Venue)
		assert.NotEmpty(t, h.Pool)
	}
	assert.Equal(t, "XLM", rt.Paths[0].Hops[0].From)
	assert.Equal(t, rt.Paths[0].Hops[0].To, rt.Paths[0].Hops[1].From)
	assert.Equal(t, "EURC:"+eurcIssuer, rt.Paths[0].Hops[1].To)
	assert.Equal(t, 0, testutil.CollectAndCount(m.UnknownHops), "the route was read, not collapsed")
}

// A split strategy reads as its paths, with inputs that sum to the net input,
// or to the net input less the swap step's fees when the quote states them.
func TestLifiXoxnoSplitRoute(t *testing.T) {
	env := decodeEnv(t, xoxnoQuote(t, xoxnoTrustFixture).TransactionRequest.Data)
	call, err := decodeLifiCall(env)
	require.NoError(t, err)
	from, _ := ParseAsset("XLM")
	to, _ := ParseAsset("AQUA:" + aquaIssuer)
	paths, amounts := lifiXoxnoPaths(call, from, to, contractIDOf(t, "XLM"), contractIDOf(t, "AQUA:"+aquaIssuer), nil)
	require.Len(t, paths, 2)
	assert.Equal(t, "0.9984", paths[0].Share)
	assert.Equal(t, "0.0016", paths[1].Share)
	assert.Equal(t, []string{"Aquarius", "Aquarius"}, []string{paths[0].Hops[0].Venue, paths[0].Hops[1].Venue})
	assert.Equal(t, []string{"Soroswap", "Aquarius"}, []string{paths[1].Hops[0].Venue, paths[1].Hops[1].Venue})
	assert.Equal(t, big.NewInt(997_500_000), new(big.Int).Add(amounts[0], amounts[1]))

	// With LI.FI's swap step, the split is sized after XOXNO's fee and
	// reproduces the estimate's per-path inputs exactly.
	call.SwapStepIn, call.SwapStepFee = big.NewInt(997_500_000), big.NewInt(2_394_000)
	_, amounts = lifiXoxnoPaths(call, from, to, contractIDOf(t, "XLM"), contractIDOf(t, "AQUA:"+aquaIssuer), nil)
	assert.Equal(t, []*big.Int{big.NewInt(993_466_065), big.NewInt(1_639_935)}, amounts)
}

// xoxnoHopQuote quotes body (an XOXNO fixture, maybe edited) with its middle
// tokens labelled as the SACs they are, so their hops have decimals.
func xoxnoHopQuote(t *testing.T, c xoxnoCase, body []byte) (*types.SwapRoute, *metrics.Swap) {
	t.Helper()
	env := decodeEnv(t, xoxnoQuote(t, c.fixture).TransactionRequest.Data)
	m := metrics.NewSwap(prometheus.NewRegistry())
	req := lifiReq("100")
	req.Account, req.ToAsset = xoxnoTestAccount, c.toAsset
	src := xoxnoSource(t, env, body, m)
	src.cfg.RPC = &fakeDecimalsRPC{fn: decimalsOf(7), ledger: instanceEntries(t, map[string]string{
		"CDFZUVS5YNLXU7VENKOUDEOHCJGKQNVUBWD7KMN6E7ZROKPYPFLRUJFG": "sUSD:GCHW7CWI7GMIYQYFXMFJNJX5645XGWIINIAEQK3SABQO6CAYL5T7JYIH",
		"CBY4MSZXK5L4HDMJHDXQLNLOA5MM5BIGCHQYMRG7ZAFY34UNU4UXPEJJ": "LMNR:GALUVE2YREE6NU4T2746XL7XORCEY5NVDJ7WADGWANUZWQJZ3PTP5PHB",
	})}
	rt, err := src.Quote(context.Background(), req)
	require.NoError(t, err)
	return rt, m
}

// The split is sized after the fee LI.FI's swap step states, which is where
// its hop estimates start, so the amounts are attached.
func TestLifiXoxnoHopAmountsAttached(t *testing.T) {
	for _, c := range xoxnoCases {
		t.Run(c.fixture, func(t *testing.T) {
			rt, m := xoxnoHopQuote(t, c, lifiFixture(t, c.fixture))
			assert.Equal(t, 1.0, testutil.ToFloat64(m.HopAmounts.WithLabelValues("attached")))
			for _, p := range rt.Paths {
				for _, h := range p.Hops {
					assert.NotEmpty(t, h.ToAmount)
				}
			}
		})
	}
}

// editSwapStep rewrites the fixture's swap step through edit; with add, it
// appends a copy of the step and edits the copy instead.
func editSwapStep(t *testing.T, fixture string, add bool, edit func(step map[string]any)) []byte {
	t.Helper()
	var raw map[string]any
	require.NoError(t, json.Unmarshal(lifiFixture(t, fixture), &raw))
	steps := raw["includedSteps"].([]any)
	for _, s := range steps {
		if step := s.(map[string]any); step["type"] == "swap" {
			if add {
				b, err := json.Marshal(step)
				require.NoError(t, err)
				step = map[string]any{}
				require.NoError(t, json.Unmarshal(b, &step))
				raw["includedSteps"] = append(steps, step)
			}
			edit(step)
			break
		}
	}
	body, err := json.Marshal(raw)
	require.NoError(t, err)
	return body
}

// A swap step that does not tie to the transaction is not used, so the split
// is sized from the net input and the hop amounts are withheld.
func TestLifiXoxnoHopAmountsWithheldWithoutTheSwapStep(t *testing.T) {
	fee := func(step map[string]any) map[string]any {
		return step["estimate"].(map[string]any)["feeCosts"].([]any)[0].(map[string]any)
	}
	cases := map[string]func(t *testing.T, c xoxnoCase) []byte{
		"step input is not what the auth tree moves in": func(t *testing.T, c xoxnoCase) []byte {
			return editSwapStep(t, c.fixture, false, func(s map[string]any) {
				s["action"].(map[string]any)["fromAmount"] = "997500001"
			})
		},
		"step fee in another token": func(t *testing.T, c xoxnoCase) []byte {
			return editSwapStep(t, c.fixture, false, func(s map[string]any) {
				fee(s)["token"].(map[string]any)["address"] = usdcContract
			})
		},
		"step fee is the whole input": func(t *testing.T, c xoxnoCase) []byte {
			return editSwapStep(t, c.fixture, false, func(s map[string]any) { fee(s)["amount"] = "997500000" })
		},
		// The second step lists no fee and no hops, so only the one-step rule
		// refuses it.
		"two swap steps": func(t *testing.T, c xoxnoCase) []byte {
			return editSwapStep(t, c.fixture, true, func(s map[string]any) {
				est := s["estimate"].(map[string]any)
				est["feeCosts"], est["hops"] = []any{}, []any{}
			})
		},
	}
	for _, c := range xoxnoCases {
		for name, body := range cases {
			t.Run(c.fixture+"/"+name, func(t *testing.T) {
				rt, m := xoxnoHopQuote(t, c, body(t, c))
				assert.Equal(t, 0, testutil.CollectAndCount(m.UnknownHops), "the route was read, not collapsed")
				assert.Equal(t, 1.0, testutil.ToFloat64(m.HopAmounts.WithLabelValues("mismatch")))
				for _, p := range rt.Paths {
					for _, h := range p.Hops {
						assert.Empty(t, h.ToAmount)
					}
				}
			})
		}
	}
}

func TestLifiXoxnoNetInputIsFromTheAuthTree(t *testing.T) {
	env := decodeEnv(t, xoxnoQuote(t, xoxnoEURCFixture).TransactionRequest.Data)
	call, err := decodeLifiCall(env)
	require.NoError(t, err)
	// 100 XLM less LI.FI's 25 bps fee; XOXNO's own fee is taken inside the
	// strategy, so the JSON's fee list would understate the input.
	assert.Equal(t, big.NewInt(997_500_000), xoxnoNetInput(call))
}

func TestLifiXoxnoBuildUntouched(t *testing.T) {
	for _, c := range xoxnoCases {
		t.Run(c.fixture, func(t *testing.T) {
			q := xoxnoQuote(t, c.fixture)
			env := decodeEnv(t, q.TransactionRequest.Data)
			call, err := decodeLifiCall(env)
			require.NoError(t, err)
			src := xoxnoSource(t, env, lifiFixture(t, c.fixture), nil)
			x, err := src.BuildTx(context.Background(), types.SwapBuildRequest{
				Network: types.PUBLIC, Account: xoxnoTestAccount, Source: "lifi",
				FromAsset: "XLM", ToAsset: c.toAsset, Amount: "100",
				MinOut: FormatUnits(call.MinAmountOut, 7), Fee: "0.0001", Slippage: "0.5", Timeout: 180,
			})
			require.NoError(t, err)
			adds, err := AddsTrustline(x, xoxnoTestAccount, contractIDOf(t, c.toAsset))
			require.NoError(t, err)
			assert.Equal(t, c.trust, adds)
		})
	}
}

// setStrategy re-encodes the strategy through edit and writes it to
// params.args[2], and to the aggregator's auth node too when both is set.
func setStrategy(t *testing.T, e *xdr.TransactionEnvelope, both bool, edit func(strategy xdr.ScVal)) {
	t.Helper()
	args := scVec(mustField(t, swapParams(e), "args"))
	payload, ok := args[2].GetBytes()
	require.True(t, ok)
	var strategy xdr.ScVal
	require.NoError(t, xdr.SafeUnmarshal(payload, &strategy))
	edit(strategy)
	b, err := strategy.MarshalBinary()
	require.NoError(t, err)
	bv := xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: (*xdr.ScBytes)(&b)}
	args[2] = bv
	syncRoot(e)
	if both {
		childByFn(t, e, string(xoxnoSwapFn)).Function.ContractFn.Args[2] = bv
	}
}

func strategyMinimum(t *testing.T, strategy xdr.ScVal) *xdr.ScVal {
	t.Helper()
	opsVal := mustField(t, strategy, "ops")
	ops, _ := opsVal.GetBytes()
	return &scVec(mustField(t, strategy, "amounts"))[int(ops[3])]
}

func TestLifiXoxnoChecksTamperFails(t *testing.T) {
	other := keypair.MustRandom().Address()
	cases := []struct {
		name, what string
		mutate     func(t *testing.T, e *xdr.TransactionEnvelope, w *lifiExpect)
	}{
		{"args amount differs from the reviewed amount", "args amount in", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			scVec(mustField(t, swapParams(e), "args"))[1] = i128Val(999_999_999)
			syncRoot(e)
		}},
		{"strategy minimum below min_amount_out", "xoxno min out", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			setStrategy(t, e, true, func(s xdr.ScVal) { *strategyMinimum(t, s) = i128Val(1) })
		}},
		{"strategy minimum above min_amount_out", "xoxno min out", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			setStrategy(t, e, true, func(s xdr.ScVal) {
				m, _ := scI128(*strategyMinimum(t, s))
				*strategyMinimum(t, s) = i128Val(m.Uint64() + 1)
			})
		}},
		{"strategy output is another token", "xoxno strategy", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			setStrategy(t, e, true, func(s xdr.ScVal) {
				opsVal := mustField(t, s, "ops")
				ops, _ := opsVal.GetBytes()
				scVec(mustField(t, s, "assets"))[int(ops[2])] = anyAddrVal(t, "CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75")
			})
		}},
		{"strategy charges another referral's fee", "xoxno referral", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			setStrategy(t, e, true, func(s xdr.ScVal) {
				opsVal := mustField(t, s, "ops")
				ops, _ := opsVal.GetBytes()
				ops[7] = 1
			})
		}},
		{"strategy padded past the size cap", "xoxno strategy", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			setStrategy(t, e, true, func(s xdr.ScVal) {
				assets, _ := mustField(t, s, "assets").GetVec()
				for len(*assets) < xoxnoMaxStrategyBytes/40 {
					*assets = append(*assets, anyAddrVal(t, "CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75"))
				}
			})
		}},
		{"strategy is not a strategy", "xoxno strategy", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			scVec(mustField(t, swapParams(e), "args"))[2] = xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &xdr.ScBytes{1, 2, 3}}
			syncRoot(e)
		}},
		{"aggregator runs a different strategy", "auth aggregator", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			childByFn(t, e, string(xoxnoSwapFn)).Function.ContractFn.Args[2] = xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &xdr.ScBytes{1, 2, 3}}
		}},
		{"aggregator input raised", "auth aggregator", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			childByFn(t, e, string(xoxnoSwapFn)).Function.ContractFn.Args[1] = i128Val(997_500_001)
		}},
		{"aggregator account changed", "auth aggregator", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			childByFn(t, e, string(xoxnoSwapFn)).Function.ContractFn.Args[0] = anyAddrVal(t, other)
		}},
		{"aggregator is Soroswap's", "auth child", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			a := anyAddrVal(t, SoroswapAggregator)
			childByFn(t, e, string(xoxnoSwapFn)).Function.ContractFn.ContractAddress = *a.Address
		}},
		{"aggregator transfer to other", "auth aggregator", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			childByFn(t, e, string(xoxnoSwapFn)).SubInvocations[0].Function.ContractFn.Args[1] = anyAddrVal(t, other)
		}},
		{"fee raised past the cap", "auth fee", func(t *testing.T, e *xdr.TransactionEnvelope, _ *lifiExpect) {
			childByFn(t, e, "transfer").Function.ContractFn.Args[2] = i128Val(2_500_001)
		}},
	}
	for _, c := range xoxnoCases {
		for _, tc := range cases {
			t.Run(c.fixture+"/"+tc.name, func(t *testing.T) {
				env := decodeEnv(t, xoxnoQuote(t, c.fixture).TransactionRequest.Data)
				want := xoxnoExpect(t, c, env)
				require.NoError(t, checkLifiTx(env, want), "untouched")
				tc.mutate(t, &env, &want)
				b64, err := xdr.MarshalBase64(env)
				require.NoError(t, err)
				err = checkLifiTx(decodeEnv(t, b64), want)
				require.ErrorIs(t, err, ErrCheckFailed)
				assert.Contains(t, err.Error(), tc.what)
			})
		}
	}
}

// The net input is read only from the one auth entry's execute_strategy
// node for this call's strategy.
func TestLifiXoxnoNetInputNeedsTheMatchingNode(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, e *xdr.TransactionEnvelope){
		"second auth entry": func(_ *testing.T, e *xdr.TransactionEnvelope) {
			hostFn(e).Auth = append(hostFn(e).Auth, hostFn(e).Auth[0])
		},
		"other strategy bytes": func(t *testing.T, e *xdr.TransactionEnvelope) {
			childByFn(t, e, string(xoxnoSwapFn)).Function.ContractFn.Args[2] = xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &xdr.ScBytes{1, 2, 3}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := decodeEnv(t, xoxnoQuote(t, xoxnoEURCFixture).TransactionRequest.Data)
			mutate(t, &env)
			call, err := decodeLifiCall(env)
			require.NoError(t, err)
			assert.Nil(t, xoxnoNetInput(call))
		})
	}
}

// A strategy whose instructions the reader cannot follow is still a valid
// swap; it is shown as one XOXNO hop and counted as a collapsed route.
func TestLifiXoxnoUnreadableStrategyIsOneHop(t *testing.T) {
	env := decodeEnv(t, xoxnoQuote(t, xoxnoEURCFixture).TransactionRequest.Data)
	call, err := decodeLifiCall(env)
	require.NoError(t, err)
	call.Auth = nil // no net input to size the route from
	m := metrics.NewSwap(prometheus.NewRegistry())
	from, _ := ParseAsset("XLM")
	to, _ := ParseAsset("EURC:" + eurcIssuer)
	paths, amounts := lifiXoxnoPaths(call, from, to, contractIDOf(t, "XLM"), eurcContract, m)
	assert.Nil(t, amounts)
	assert.Equal(t, []types.SwapPath{{Share: "1", Hops: []types.SwapHop{{Venue: "XOXNO", From: "XLM", To: "EURC:" + eurcIssuer}}}}, paths)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.UnknownHops.WithLabelValues("other")))
}
