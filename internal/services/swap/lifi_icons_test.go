package swap

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/types"
)

const (
	aquariusIcon = "https://icons.example/protocol-icons/aquarius.png"
	soroswapIcon = "https://icons.example/protocol-icons/soroswap.png"
	curveIcon    = "https://icons.example/protocol-icons/curve.png"
)

// iconsFile writes body as a venue icons file and returns its path.
func iconsFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "venue_icons.json")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoadVenueIcons(t *testing.T) {
	icons, err := LoadVenueIcons(iconsFile(t, `{"Aquarius": "`+aquariusIcon+`", "Aquarius AMM v2": "https://h/a.png"}`))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"Aquarius": aquariusIcon, "Aquarius AMM v2": "https://h/a.png"}, icons)

	icons, err = LoadVenueIcons(iconsFile(t, `{}`))
	require.NoError(t, err)
	assert.Empty(t, icons)

	_, err = LoadVenueIcons(filepath.Join(t.TempDir(), "missing.json"))
	assert.ErrorIs(t, err, fs.ErrNotExist)

	for name, body := range map[string]string{
		"not json":          `{`,
		"null":              `null`,
		"array":             `[{"Aquarius": "` + aquariusIcon + `"}]`,
		"non-string value":  `{"Aquarius": 1}`,
		"empty venue":       `{"": "` + aquariusIcon + `"}`,
		"blank venue":       `{"  ": "` + aquariusIcon + `"}`,
		"padded venue":      `{"SushiSwap ": "` + aquariusIcon + `"}`,
		"relative URL":      `{"Aquarius": "aquarius.png"}`,
		"path only":         `{"Aquarius": "/protocol-icons/aquarius.png"}`,
		"no host":           `{"Aquarius": "https:///aquarius.png"}`,
		"other scheme":      `{"Aquarius": "ftp://icons.example/aquarius.png"}`,
		"cleartext http":    `{"Aquarius": "http://icons.example/aquarius.png"}`,
		"whitespace in URL": `{"Aquarius": "https://icons.example/a quarius.png"}`,
		"empty URL":         `{"Aquarius": ""}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := iconsFile(t, body)
			icons, err := LoadVenueIcons(path)
			require.Error(t, err)
			assert.Contains(t, err.Error(), path)
			assert.Empty(t, icons)
		})
	}
}

// A bad entry is reported, and the others are still returned, so one typo
// in a ConfigMap edit does not strip every icon until it is fixed.
func TestLoadVenueIconsKeepsGoodEntries(t *testing.T) {
	icons, err := LoadVenueIcons(iconsFile(t, `{"Aquarius": "`+aquariusIcon+`", "Curve": "curve.png", "": "`+soroswapIcon+`"}`))
	require.Error(t, err)
	assert.Equal(t, map[string]string{"Aquarius": aquariusIcon}, icons)
	// Every bad entry is named, so one restart fixes them all.
	assert.Contains(t, err.Error(), `"curve.png" for "Curve"`)
	assert.Contains(t, err.Error(), `venue name "" is empty or padded`)

	// A file that does not parse at all has no entries to keep.
	icons, err = LoadVenueIcons(iconsFile(t, `[]`))
	require.Error(t, err)
	assert.Nil(t, icons)
}

// Every hop whose venue is in the file carries that URL; the rest carry none.
func TestLifiQuoteVenueIcons(t *testing.T) {
	path := iconsFile(t, `{"Aquarius": "`+aquariusIcon+`", "Curve": "`+curveIcon+`"}`)
	rt, m, err := hopsQuoteIcons(t, lifiFixture(t, hopsFixture), true, path)
	require.NoError(t, err)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.VenueIconsLoad.WithLabelValues("loaded")))
	require.Len(t, rt.Paths, 2)
	require.Len(t, rt.Paths[0].Hops, 1)
	require.Len(t, rt.Paths[1].Hops, 2)
	assert.Equal(t, "Aquarius", rt.Paths[0].Hops[0].Venue)
	assert.Equal(t, aquariusIcon, rt.Paths[0].Hops[0].Icon)
	assert.Equal(t, "Aquarius", rt.Paths[1].Hops[0].Venue)
	assert.Equal(t, aquariusIcon, rt.Paths[1].Hops[0].Icon)
	assert.Equal(t, "Soroswap", rt.Paths[1].Hops[1].Venue)
	assert.Empty(t, rt.Paths[1].Hops[1].Icon)

	// A pass-through hop is looked up by the name LI.FI gave it.
	body := editTx(t, func(env *xdr.TransactionEnvelope) { setVenueSym(t, env, 1, 1, "Curve") })
	rt, _, err = hopsQuoteIcons(t, body, true, path)
	require.NoError(t, err)
	require.Len(t, rt.Paths, 2)
	assert.Equal(t, []types.SwapHop{{Venue: "Curve", From: "XLM", To: eurcContract, Icon: curveIcon}}, rt.Paths[1].Hops)

	body = editTx(t, func(env *xdr.TransactionEnvelope) { setVenueSym(t, env, 1, 1, "Comet") })
	rt, _, err = hopsQuoteIcons(t, body, true, path)
	require.NoError(t, err)
	require.Len(t, rt.Paths, 2)
	assert.Equal(t, []types.SwapHop{{Venue: "Comet", From: "XLM", To: eurcContract}}, rt.Paths[1].Hops)
}

// The file is read on every quote, so an edit applies to the next one.
func TestLifiQuoteVenueIconsReadPerQuote(t *testing.T) {
	path := iconsFile(t, `{}`)
	rt, _, err := hopsQuoteIcons(t, lifiFixture(t, hopsFixture), true, path)
	require.NoError(t, err)
	assert.Empty(t, rt.Paths[0].Hops[0].Icon)

	require.NoError(t, os.WriteFile(path, []byte(`{"Aquarius": "`+aquariusIcon+`"}`), 0o600))
	rt, _, err = hopsQuoteIcons(t, lifiFixture(t, hopsFixture), true, path)
	require.NoError(t, err)
	assert.Equal(t, aquariusIcon, rt.Paths[0].Hops[0].Icon)

	require.NoError(t, os.Remove(path))
	rt, m, err := hopsQuoteIcons(t, lifiFixture(t, hopsFixture), true, path)
	require.NoError(t, err)
	assert.Empty(t, rt.Paths[0].Hops[0].Icon)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.VenueIconsLoad.WithLabelValues("missing")))
}

// A file with one bad entry still serves the good ones.
func TestLifiQuoteVenueIconsWithBadEntry(t *testing.T) {
	path := iconsFile(t, `{"Aquarius": "`+aquariusIcon+`", "Soroswap": "soroswap.png"}`)
	rt, m, err := hopsQuoteIcons(t, lifiFixture(t, hopsFixture), true, path)
	require.NoError(t, err)
	assert.Equal(t, aquariusIcon, rt.Paths[0].Hops[0].Icon)
	assert.Empty(t, rt.Paths[1].Hops[1].Icon)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.VenueIconsLoad.WithLabelValues("partial")))
}

// No path, a missing file and an unreadable file all quote without icons.
func TestLifiQuoteNoIconsWithoutFile(t *testing.T) {
	for name, tc := range map[string]struct{ path, result string }{
		"no path":      {"", ""},
		"missing file": {filepath.Join(t.TempDir(), "missing.json"), "missing"},
		"bad file":     {iconsFile(t, `[]`), "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			rt, m, err := hopsQuoteIcons(t, lifiFixture(t, hopsFixture), true, tc.path)
			require.NoError(t, err)
			for _, p := range rt.Paths {
				for _, h := range p.Hops {
					assert.Empty(t, h.Icon, h.Venue)
				}
			}
			if tc.result == "" {
				assert.Equal(t, 0, testutil.CollectAndCount(m.VenueIconsLoad))
			} else {
				assert.Equal(t, 1.0, testutil.ToFloat64(m.VenueIconsLoad.WithLabelValues(tc.result)))
			}
		})
	}
}

// The collapse fallback's Soroswap hop is a LI.FI hop too.
func TestVenueIconsOnFallbackPath(t *testing.T) {
	rc := xlmTo(t, "USDC:"+usdcIssuer)
	paths, _ := lifiPaths(nil, rc.from, rc.to, rc.fromContract, rc.toContract, nil)
	setVenueIcons(paths, map[string]string{"Soroswap": soroswapIcon})
	assert.Equal(t, []types.SwapPath{{Share: "1", Hops: []types.SwapHop{{Venue: "Soroswap", From: "XLM", To: rc.to.ID, Icon: soroswapIcon}}}}, paths)
}
