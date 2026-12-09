package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/api/httperror"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/services/swap"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

const (
	swapAccount  = "GA5ZSEJYB37JRC5AVCIA5MOP4RHTM335X2KGX3IHOJAPP5RE34K4KZVN"
	swapNativeID = "CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA"
	swapUSDC     = "USDC:" + swapAccount
)

type fakeSwapService struct {
	quote    types.SwapQuotesResponse
	quoteErr error
	build    types.SwapBuildResponse
	buildErr error
	lastQ    types.SwapQuoteRequest
	lastB    types.SwapBuildRequest
	calls    int
}

func (f *fakeSwapService) Quote(_ context.Context, req types.SwapQuoteRequest) (types.SwapQuotesResponse, error) {
	f.calls++
	f.lastQ = req
	return f.quote, f.quoteErr
}

func (f *fakeSwapService) Build(_ context.Context, req types.SwapBuildRequest) (types.SwapBuildResponse, error) {
	f.calls++
	f.lastB = req
	return f.build, f.buildErr
}

var testnetNativeID = func() string {
	id, err := swap.Asset{ID: "XLM"}.ContractID(types.TESTNET)
	if err != nil {
		panic(err)
	}
	return id
}()

func swapQuoteBody(mode, from, to, amount string) string {
	return fmt.Sprintf(`{"account":%q,"mode":%q,"fromAsset":%q,"toAsset":%q,"amount":%q}`, swapAccount, mode, from, to, amount)
}

func swapBuildBody(from, to, amount string) string {
	return fmt.Sprintf(`{"account":%q,"source":"classic","fromAsset":%q,"toAsset":%q,"amount":%q,"minOut":"9.5","fee":"0.00001","slippage":"1","timeout":180}`, swapAccount, from, to, amount)
}

// signedIn adds a Bearer token; the auth middleware has already verified it.
func signedIn(r *http.Request) *http.Request {
	r.Header.Set("Authorization", "Bearer token")
	return r
}

func doQuotes(h *SwapHandler, network, body string) (*httptest.ResponseRecorder, error) {
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/swap/quotes?network="+network, strings.NewReader(body))
	rr := httptest.NewRecorder()
	return rr, h.Quotes(rr, signedIn(req))
}

func doBuild(h *SwapHandler, network, body string) (*httptest.ResponseRecorder, error) {
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/swap/tx?network="+network, strings.NewReader(body))
	rr := httptest.NewRecorder()
	return rr, h.Build(rr, signedIn(req))
}

// Swap needs a Bearer token even under permissive auth.
func TestSwap_RequiresToken(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{}
	h := NewSwapHandler(f)
	for path, call := range map[string]func(http.ResponseWriter, *http.Request) error{
		"/api/v1/swap/quotes": h.Quotes,
		"/api/v1/swap/tx":     h.Build,
	} {
		req, _ := http.NewRequest(http.MethodPost, path+"?network=PUBLIC", strings.NewReader(swapQuoteBody("send", "XLM", swapUSDC, "10")))
		err := call(httptest.NewRecorder(), req)
		require.Error(t, err, path)
		assert.Equal(t, http.StatusUnauthorized, swapStatusOf(t, err), path)
	}
	assert.Zero(t, f.calls)
}

func swapStatusOf(t *testing.T, err error) int {
	t.Helper()
	var he *httperror.HttpError
	require.ErrorAs(t, err, &he)
	return he.HttpStatus()
}

func TestSwapQuotes_Success(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{quote: types.SwapQuotesResponse{
		Routes:      []types.SwapRoute{{Source: "classic", FromAmount: "10", ToAmount: "1"}},
		Unavailable: []types.SwapUnavailable{{Source: "lifi", Reason: "timeout"}},
	}}
	rr, err := doQuotes(NewSwapHandler(f), "PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "10"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rr.Code)
	var resp struct {
		Data types.SwapQuotesResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Len(t, resp.Data.Routes, 1)
	assert.Len(t, resp.Data.Unavailable, 1)
	assert.Equal(t, "PUBLIC", f.lastQ.Network)
	assert.Equal(t, "send", f.lastQ.Mode)
}

func TestSwapQuotes_EmptySlicesSerializeAsArrays(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{quote: types.SwapQuotesResponse{Routes: []types.SwapRoute{}, Unavailable: []types.SwapUnavailable{}}}
	rr, err := doQuotes(NewSwapHandler(f), "PUBLIC", swapQuoteBody("receive", "XLM", swapUSDC, "1"))
	require.NoError(t, err)
	assert.Contains(t, rr.Body.String(), `"routes":[]`)
	assert.Contains(t, rr.Body.String(), `"unavailable":[]`)
}

func TestSwapQuotes_Validation(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		network, body string
	}{
		"invalid network":       {"MARS", swapQuoteBody("send", "XLM", swapUSDC, "10")},
		"missing network":       {"", swapQuoteBody("send", "XLM", swapUSDC, "10")},
		"bad account":           {"PUBLIC", strings.Replace(swapQuoteBody("send", "XLM", swapUSDC, "10"), swapAccount+`","mode`, `nope","mode`, 1)},
		"bad from asset":        {"PUBLIC", swapQuoteBody("send", "???", swapUSDC, "10")},
		"bad to asset":          {"PUBLIC", swapQuoteBody("send", "XLM", "USDC", "10")},
		"missing mode":          {"PUBLIC", swapQuoteBody("", "XLM", swapUSDC, "10")},
		"unknown mode":          {"PUBLIC", swapQuoteBody("sell", "XLM", swapUSDC, "10")},
		"same asset":            {"PUBLIC", swapQuoteBody("send", "XLM", "XLM", "10")},
		"native vs contract id": {"PUBLIC", swapQuoteBody("send", "XLM", swapNativeID, "10")},
		"amount zero":           {"PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "0")},
		"amount negative":       {"PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "-1")},
		"amount garbage":        {"PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "abc")},
		"amount too precise":    {"PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "1.12345678")},
		"amount over int64":     {"PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "922337203685.4775808")},
		"body not json":         {"PUBLIC", "{"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{}
			_, err := doQuotes(NewSwapHandler(f), tc.network, tc.body)
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
			assert.Zero(t, f.calls)
		})
	}
}

func TestSwapQuotes_AmountBoundaries(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{}
	_, err := doQuotes(NewSwapHandler(f), "PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "922337203685.4775807"))
	require.NoError(t, err)
	// A non-classic asset's decimals are only known to the source, so the
	// handler leaves the precision to it.
	_, err = doQuotes(NewSwapHandler(f), "PUBLIC", swapQuoteBody("send", swapNativeID, swapUSDC, "1.1234567890123456789012345678901234567"))
	require.NoError(t, err)
}

func TestSwapQuotes_ErrorMapping(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		err  error
		want int
	}{
		"all failed":    {swap.ErrAllSourcesFailed, http.StatusBadGateway},
		"bad request":   {swap.ErrBadRequest, http.StatusBadRequest},
		"unsupported":   {fmt.Errorf("lifi: %w", swap.ErrUnsupportedToken), http.StatusBadRequest},
		"deadline":      {context.DeadlineExceeded, http.StatusServiceUnavailable},
		"canceled":      {context.Canceled, 499},
		"other":         {errors.New("boom"), http.StatusInternalServerError},
		"wrapped moved": {fmt.Errorf("x: %w", swap.ErrQuoteMoved), http.StatusConflict},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{quoteErr: tc.err}
			_, err := doQuotes(NewSwapHandler(f), "PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "10"))
			require.Error(t, err)
			assert.Equal(t, tc.want, swapStatusOf(t, err))
		})
	}
}

func TestSwapQuotes_BodyTooLarge(t *testing.T) {
	t.Parallel()
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/swap/quotes?network=PUBLIC", strings.NewReader(swapQuoteBody("send", "XLM", swapUSDC, "10")))
	rr := httptest.NewRecorder()
	req.Body = http.MaxBytesReader(rr, req.Body, 5)
	err := NewSwapHandler(&fakeSwapService{}).Quotes(rr, signedIn(req))
	require.Error(t, err)
	assert.Equal(t, http.StatusRequestEntityTooLarge, swapStatusOf(t, err))
}

// buildBodyWithPaths is a valid build body carrying paths of hops; every hop is
// filled the way a LI.FI route with icons would be, so sizes are realistic.
func buildBodyWithPaths(paths, hopsPerPath int) string {
	hop := `{"venue":"Aquarius","from":"CAS3J7GYLGXMF6TDJBBYYSE3HQ6BBSMLNUQ34T6TZMYMW2EVH34XOWMA","to":"CCW67TSZV3SSS2HXMBQ5JFGCKJNXKZM7UQUWUZPUTHXSTZLEO7SJMI75","pool":"CBQHNAXSI55GX2GN6D67GK7BHVPSLJUGZQEU7WJ5LKR5PNUCGLIMAO4K","icon":"https://freighter-protocol-icons.stellar.org/protocol-icons/aquarius.png","toAmount":"1234.5678901"}`
	hops := strings.TrimSuffix(strings.Repeat(hop+",", hopsPerPath), ",")
	path := `{"share":"0.5","hops":[` + hops + `]}`
	all := strings.TrimSuffix(strings.Repeat(path+",", paths), ",")
	good := swapBuildBody("XLM", swapUSDC, "10")
	return strings.Replace(good, `"timeout":180}`, `"timeout":180,"paths":[`+all+`]}`, 1)
}

// emptyHopsBody is a valid build body whose route is empty hop objects: the
// smallest encoding of a hop, so a count over the bound still fits the body.
func emptyHopsBody(paths, hopsPerPath int) string {
	hops := strings.TrimSuffix(strings.Repeat("{},", hopsPerPath), ",")
	path := `{"hops":[` + hops + `]}`
	all := strings.TrimSuffix(strings.Repeat(path+",", paths), ",")
	good := swapBuildBody("XLM", swapUSDC, "10")
	return strings.Replace(good, `"timeout":180}`, `"timeout":180,"paths":[`+all+`]}`, 1)
}

// A body of empty hops at the server-wide limit is refused from its declared
// length; without one, the reader limit refuses it. Neither builds a hop.
func TestSwapBuild_BodyTooLarge(t *testing.T) {
	// Not parallel: the allocation measurement needs a quiet heap.
	body := emptyHopsBody(1, (1<<20)/3)
	require.Greater(t, len(body), 1<<20-16)
	f := &fakeSwapService{}
	allocated := bytesAllocatedBy(func() {
		_, err := doBuild(NewSwapHandler(f), "TESTNET", body)
		require.Error(t, err)
		assert.Equal(t, http.StatusRequestEntityTooLarge, swapStatusOf(t, err))
	})
	// 349,000 hops would be 28 MB of structs before slice growth.
	assert.Less(t, allocated, uint64(1<<20), "the hops must not be built")
	assert.Zero(t, f.calls)

	req, _ := http.NewRequest(http.MethodPost, "/api/v1/swap/tx?network=TESTNET", strings.NewReader(body))
	req.ContentLength = -1
	rr := httptest.NewRecorder()
	err := NewSwapHandler(f).Build(rr, signedIn(req))
	require.Error(t, err)
	assert.Equal(t, http.StatusRequestEntityTooLarge, swapStatusOf(t, err))
	assert.Zero(t, f.calls)
}

// A body under the size limit but over the element bound is refused before
// it is decoded: nothing of the route is built. A null element costs the
// decoder a zero value just as an object does, so it counts the same.
func TestSwapBuild_ElementBoundStopsDecoding(t *testing.T) {
	// Not parallel: the allocation measurement needs a quiet heap.
	good := swapBuildBody("XLM", swapUSDC, "10")
	nulls := strings.TrimSuffix(strings.Repeat("null,", 50_000), ",")
	for name, body := range map[string]string{
		"empty hops": emptyHopsBody(1, 60_000),
		"null hops":  strings.Replace(good, `"timeout":180}`, `"timeout":180,"paths":[{"hops":[`+nulls+`]}]}`, 1),
		"null paths": strings.Replace(good, `"timeout":180}`, `"timeout":180,"paths":[`+nulls+`]}`, 1),
	} {
		require.Less(t, len(body), maxSwapBodyBytes, name)
		f := &fakeSwapService{}
		var herr error
		allocated := bytesAllocatedBy(func() { _, herr = doBuild(NewSwapHandler(f), "TESTNET", body) })
		require.Error(t, herr, name)
		assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, herr), name)
		assert.Contains(t, herr.Error(), "too many paths or hops", name)
		// 50,000 elements would be 4 MB of structs before slice growth; the
		// count builds nothing, and what remains is about two copies of the
		// body from buffer growth in io.ReadAll and the decoder.
		assert.Less(t, allocated, uint64(2<<20), name)
		assert.Zero(t, f.calls, name)
	}
}

// Routes beyond anything observed from LI.FI fit the body limit with room:
// XOXNO's strategy format holds up to 48 entries, the longest live quote had
// 10 hops, and a mainnet transaction cannot carry more than a few hundred.
func TestSwapBuild_LargestObservedRoutesFit(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"48 paths of 2 hops": buildBodyWithPaths(48, 2),
		"1 path of 440 hops": buildBodyWithPaths(1, 440),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Less(t, len(body), maxSwapBodyBytes*3/4)
			f := &fakeSwapService{}
			rr, err := doBuild(NewSwapHandler(f), "TESTNET", body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, rr.Code)
			assert.Equal(t, 1, f.calls)
		})
	}
}

// The route reaches the service as the standard decoder reads it.
func TestSwapBuild_PathsDecodeFaithfully(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{}
	_, err := doBuild(NewSwapHandler(f), "TESTNET", buildBodyWithPaths(2, 3))
	require.NoError(t, err)
	require.Len(t, f.lastB.Paths, 2)
	assert.Equal(t, "0.5", f.lastB.Paths[1].Share)
	require.Len(t, f.lastB.Paths[1].Hops, 3)
	assert.Equal(t, "Aquarius", f.lastB.Paths[1].Hops[2].Venue)
	assert.Equal(t, "https://freighter-protocol-icons.stellar.org/protocol-icons/aquarius.png", f.lastB.Paths[1].Hops[2].Icon)
	assert.Equal(t, "1234.5678901", f.lastB.Paths[1].Hops[2].ToAmount)

	good := swapBuildBody("XLM", swapUSDC, "10")
	withPaths := func(paths string) string {
		return strings.Replace(good, `"timeout":180}`, `"timeout":180,"paths":`+paths+`}`, 1)
	}
	for name, body := range map[string]string{
		"no paths":   good,
		"null paths": withPaths(`null`),
		"a route":    withPaths(`[{"share":"1","hops":[{"venue":"stellar-dex","from":"XLM","to":"USDC"}]}]`),
		// Objects outside the route's arrays are not elements and do not count.
		"unknown nested objects": withPaths(`[{"share":"1","meta":{"a":{"b":{"c":{}}}},"hops":[{"venue":"stellar-dex","from":"XLM","to":"USDC","x":{"y":{}}}]}]`),
	} {
		f := &fakeSwapService{}
		_, err := doBuild(NewSwapHandler(f), "TESTNET", body)
		require.NoError(t, err, name)
		assert.Equal(t, 1, f.calls, name)
	}
}

// Trailing data after the request object is refused, as json.Unmarshal has it.
func TestSwapBuild_TrailingDataRefused(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{}
	_, err := doBuild(NewSwapHandler(f), "TESTNET", swapBuildBody("XLM", swapUSDC, "10")+`{"paths":[]}`)
	require.Error(t, err)
	assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
	assert.Zero(t, f.calls)
}

// bytesAllocatedBy is the heap bytes fn allocates, GC or not.
func bytesAllocatedBy(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Too many route elements is refused before decoding; the bound counts paths
// and hops together, and a repeated key's elements count too.
func TestSwapBuild_ElementBound(t *testing.T) {
	t.Parallel()
	onePath := func(hops int) string {
		return `{"hops":[` + strings.TrimSuffix(strings.Repeat("{},", hops), ",") + `]}`
	}
	good := swapBuildBody("XLM", swapUSDC, "10")
	over := map[string]string{
		"too many paths":     emptyHopsBody(maxSwapElements/2+1, 1),
		"too many hops":      emptyHopsBody(1, maxSwapElements),
		"split across paths": emptyHopsBody(2, maxSwapElements/2),
		"repeated key":       strings.Replace(good, `"timeout":180}`, `"timeout":180,"paths":[`+onePath(maxSwapElements/2)+`],"paths":[`+onePath(maxSwapElements/2)+`]}`, 1),
		// encoding/json's Token() rejects a number outside float64 range that Unmarshal skips.
		"after an out-of-range number": strings.Replace(emptyHopsBody(1, maxSwapElements), `{`, `{"x":1e999,`, 1),
	}
	for name, body := range over {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.Less(t, len(body), maxSwapBodyBytes, "the bound, not the body limit, must be what refuses it")
			f := &fakeSwapService{}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", body)
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
			assert.Contains(t, err.Error(), "too many paths or hops")
			assert.Zero(t, f.calls)
		})
	}
	// Exactly at the bound builds.
	f := &fakeSwapService{}
	_, err := doBuild(NewSwapHandler(f), "TESTNET", emptyHopsBody(1, maxSwapElements-1))
	require.NoError(t, err)
	assert.Equal(t, 1, f.calls)
}

func TestSwapBuild_Success(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{build: types.SwapBuildResponse{XDR: "AAAA", AddsTrustline: true}}
	rr, err := doBuild(NewSwapHandler(f), "TESTNET", swapBuildBody("XLM", swapUSDC, "10"))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rr.Code)
	var resp struct {
		Data types.SwapBuildResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, "AAAA", resp.Data.XDR)
	assert.True(t, resp.Data.AddsTrustline)
	assert.Equal(t, "TESTNET", f.lastB.Network)
	assert.Equal(t, "classic", f.lastB.Source)
}

func TestSwapBuild_Validation(t *testing.T) {
	t.Parallel()
	good := swapBuildBody("XLM", swapUSDC, "10")
	cases := map[string]string{
		"missing source": strings.Replace(good, `"source":"classic"`, `"source":""`, 1),
		"unknown source": strings.Replace(good, `"source":"classic"`, `"source":"`+strings.Repeat("x", 64<<10)+`"`, 1),
		"bad minOut":     strings.Replace(good, `"minOut":"9.5"`, `"minOut":"x"`, 1),
		"zero minOut":    strings.Replace(good, `"minOut":"9.5"`, `"minOut":"0"`, 1),
		"fee over int64": strings.Replace(good, `"fee":"0.00001"`, `"fee":"922337203685.4775808"`, 1),
		"bad fee":        strings.Replace(good, `"fee":"0.00001"`, `"fee":"x"`, 1),
		"same asset":     swapBuildBody("XLM", testnetNativeID, "10"),
		"zero amount":    swapBuildBody("XLM", swapUSDC, "0"),
		"over int64":     swapBuildBody("XLM", swapUSDC, "922337203685.4775808"),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", body)
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
			assert.Zero(t, f.calls)
		})
	}
}

func TestSwapBuild_Slippage(t *testing.T) {
	t.Parallel()
	good := swapBuildBody("XLM", swapUSDC, "10")
	withSlippage := func(v string) string {
		return strings.Replace(good, `"slippage":"1"`, `"slippage":`+v, 1)
	}
	for _, v := range []string{`""`, `null`, `"11"`, `"-1"`, `"abc"`, `"1e1"`, `"1/2"`, `"10.01"`, `"1,5"`, `".5"`, `"1."`} {
		t.Run("rejects "+v, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", withSlippage(v))
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
			assert.Contains(t, err.Error(), "invalid slippage")
			assert.Zero(t, f.calls)
		})
	}
	for _, v := range []string{"0", "0.5", "1.5", "2", "10", "2.0"} {
		t.Run("accepts "+v, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", withSlippage(`"`+v+`"`))
			require.NoError(t, err)
			assert.Equal(t, v, f.lastB.Slippage)
		})
	}
	t.Run("rejects absent", func(t *testing.T) {
		t.Parallel()
		f := &fakeSwapService{}
		_, err := doBuild(NewSwapHandler(f), "TESTNET", strings.Replace(good, `,"slippage":"1"`, "", 1))
		require.Error(t, err)
		assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
		assert.Contains(t, err.Error(), "invalid slippage")
		assert.Zero(t, f.calls)
	})
}

func TestSwapBuild_Timeout(t *testing.T) {
	t.Parallel()
	good := swapBuildBody("XLM", swapUSDC, "10")
	withTimeout := func(v string) string {
		return strings.Replace(good, `"timeout":180`, `"timeout":`+v, 1)
	}
	for _, v := range []string{"0", "-1", "86401", "null"} {
		t.Run("rejects "+v, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", withTimeout(v))
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, swapStatusOf(t, err))
			assert.Contains(t, err.Error(), "invalid timeout")
			assert.Zero(t, f.calls)
		})
	}
	for _, v := range []int64{1, 180, 86400} {
		t.Run(fmt.Sprint("accepts ", v), func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", withTimeout(fmt.Sprint(v)))
			require.NoError(t, err)
			assert.Equal(t, v, f.lastB.Timeout)
		})
	}
	t.Run("rejects absent", func(t *testing.T) {
		t.Parallel()
		f := &fakeSwapService{}
		_, err := doBuild(NewSwapHandler(f), "TESTNET", strings.Replace(good, `,"timeout":180`, "", 1))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid timeout")
		assert.Zero(t, f.calls)
	})
}

func TestSwapBuild_ErrorMapping(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		err  error
		want int
	}{
		"quote moved":          {swap.ErrQuoteMoved, http.StatusConflict},
		"no route":             {swap.ErrNoRoute, http.StatusConflict},
		"insufficient balance": {swap.ErrInsufficientBalance, http.StatusConflict},
		"check failed":         {swap.ErrCheckFailed, http.StatusBadGateway},
		"lifi missing tx":      {swap.ErrLifiMissingTx, http.StatusBadGateway},
		"account not found":    {swap.ErrAccountNotFound, http.StatusBadRequest},
		"bad request":          {swap.ErrBadRequest, http.StatusBadRequest},
		"unsupported token":    {fmt.Errorf("lifi: %w", swap.ErrUnsupportedToken), http.StatusBadRequest},
		"all failed":           {swap.ErrAllSourcesFailed, http.StatusBadGateway},
		"upstream error":       {fmt.Errorf("lifi: %w", &metrics.UpstreamError{Kind: "http_error", Code: 424, Err: errors.New("x")}), http.StatusBadGateway},
		"rate limited":         {swap.ErrRateLimited, http.StatusBadGateway},
		"deadline":             {context.DeadlineExceeded, http.StatusServiceUnavailable},
		"upstream deadline":    {&metrics.UpstreamError{Kind: "http_error", Err: fmt.Errorf("lifi /quote: %w", context.DeadlineExceeded)}, http.StatusServiceUnavailable},
		"canceled":             {context.Canceled, 499},
		"other":                {errors.New("boom"), http.StatusInternalServerError},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSwapService{buildErr: tc.err}
			_, err := doBuild(NewSwapHandler(f), "TESTNET", swapBuildBody("XLM", swapUSDC, "10"))
			require.Error(t, err)
			assert.Equal(t, tc.want, swapStatusOf(t, err))
		})
	}
}

// The message must say the token is the problem: "invalid swap request" and
// a 502 both send the user back to retry.
func TestSwapQuotes_UnsupportedTokenMessage(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{quoteErr: fmt.Errorf("lifi: %w", swap.ErrUnsupportedToken)}
	_, err := doQuotes(NewSwapHandler(f), "PUBLIC", swapQuoteBody("send", "XLM", swapUSDC, "10"))
	var he *httperror.HttpError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, http.StatusBadRequest, he.HttpStatus())
	assert.Contains(t, he.Message, "unsupported token")
}

func TestSwapBuild_AccountNotFoundMessage(t *testing.T) {
	t.Parallel()
	f := &fakeSwapService{buildErr: swap.ErrAccountNotFound}
	_, err := doBuild(NewSwapHandler(f), "TESTNET", swapBuildBody("XLM", swapUSDC, "10"))
	var he *httperror.HttpError
	require.ErrorAs(t, err, &he)
	assert.Equal(t, http.StatusBadRequest, he.HttpStatus())
	assert.Contains(t, he.Message, "account not found")
}
