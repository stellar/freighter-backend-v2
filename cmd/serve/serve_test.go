package serve

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stellar/freighter-backend-v2/internal/api"
	"github.com/stellar/freighter-backend-v2/internal/api/handlers"
	"github.com/stellar/freighter-backend-v2/internal/config"
	"github.com/stellar/freighter-backend-v2/internal/services"
)

func TestServeCmd_Command(t *testing.T) {
	t.Parallel()

	mockConfig := &config.Config{
		AppConfig: config.AppConfig{
			FreighterBackendHost: "test_host",
			FreighterBackendPort: 3002,
			Mode:                 "test_mode",
		},
	}

	serveCmd := &ServeCmd{
		Cfg: mockConfig,
	}

	cmd := serveCmd.Command()
	assert.Equal(t, "serve", cmd.Use)
	assert.NotEmpty(t, cmd.Short)
	assert.True(t, cmd.Flags().HasFlags())

	// Test flags are registered
	hostFlag, _ := cmd.Flags().GetString("freighter-backend-host")
	assert.Equal(t, mockConfig.AppConfig.FreighterBackendHost, hostFlag)
	portFlag, _ := cmd.Flags().GetInt("freighter-backend-port")
	assert.Equal(t, mockConfig.AppConfig.FreighterBackendPort, portFlag)
	modeFlag, _ := cmd.Flags().GetString("mode")
	assert.Equal(t, mockConfig.AppConfig.Mode, modeFlag)

	// Test flag default values
	redisHostFlag, _ := cmd.Flags().GetString("redis-host")
	assert.Equal(t, "localhost", redisHostFlag)
	redisPortFlag, _ := cmd.Flags().GetInt("redis-port")
	assert.Equal(t, 6379, redisPortFlag)
}

func TestServeCmd_Execute(t *testing.T) {
	t.Parallel()

	// Override the RunE function for the test
	var configUsed bool

	serveCmd := &ServeCmd{
		Cfg: &config.Config{},
	}

	// Get the command but override its RunE function
	cmd := serveCmd.Command()
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		configUsed = true

		// This will print to the buffer you set with cmd.SetOut(b)
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "freighter-backend-host=%s\n", cmd.Flag("freighter-backend-host").Value)
		require.NoError(t, err)
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "mode=%s\n", cmd.Flag("mode").Value)
		require.NoError(t, err)

		return nil
	}

	b := bytes.NewBufferString("")
	cmd.SetOut(b)
	cmd.SetArgs([]string{"--freighter-backend-host", "test_host", "--mode", "test_mode", "--database-url", "postgres://localhost/test"})
	err := cmd.Execute()
	require.NoError(t, err)

	out, err := io.ReadAll(b)
	require.NoError(t, err)
	assert.Contains(t, string(out), "freighter-backend-host=test_host")
	assert.Contains(t, string(out), "mode=test_mode")
	assert.True(t, configUsed)
}

func TestServeCmd_RejectsEmptyDatabaseURL(t *testing.T) {
	// No t.Parallel(): t.Setenv is incompatible with parallel tests. Clear
	// DATABASE_URL so utils.InitializeConfig can't bind it into --database-url
	// from the surrounding shell, which would mask the missing-config path.
	t.Setenv("DATABASE_URL", "")

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	// No --database-url provided: the DB is a hard dependency, so boot must fail fast.
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database-url")
}

func TestServeCmd_DBEnabledDefaultsTrue(t *testing.T) {
	t.Parallel()

	cmd := (&ServeCmd{Cfg: &config.Config{}}).Command()
	dbEnabled, err := cmd.Flags().GetBool("db-enabled")
	require.NoError(t, err)
	assert.True(t, dbEnabled, "db-enabled should default to true")
}

func TestServeCmd_AllowsEmptyDatabaseURLWhenDBDisabled(t *testing.T) {
	// No t.Parallel(): t.Setenv is incompatible with parallel tests. Clear
	// DATABASE_URL so it can't be bound into --database-url from the shell.
	t.Setenv("DATABASE_URL", "")

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	// With the DB disabled, an empty DATABASE_URL must NOT fail boot.
	cmd.SetArgs([]string{"--db-enabled=false"})

	require.NoError(t, cmd.Execute())
}

func TestServeCmd_WalletBackendRoutesEnabledDefaultsTrue(t *testing.T) {
	t.Parallel()

	cmd := (&ServeCmd{Cfg: &config.Config{}}).Command()
	routesEnabled, err := cmd.Flags().GetBool("wallet-backend-routes-enabled")
	require.NoError(t, err)
	assert.True(t, routesEnabled, "wallet-backend-routes-enabled should default to true")
}

// TestServeCmd_WalletBackendRoutesEnabledFalseFromEnv covers the path production actually
// uses: prd disables the wallet-backend-fronted routes by setting
// WALLET_BACKEND_ROUTES_ENABLED in the deployment, not by passing a CLI flag. The
// api-package tests set AppConfig.WalletBackendRoutesEnabled directly, so they would
// keep passing even if the flag were renamed or the env binding broke — and that
// failure is fail-OPEN: both endpoints would stay registered in prd while the
// manifest says they are off. This
// asserts the whole chain (env var -> viper AutomaticEnv with the '-'->'_'
// replacer -> bindFlags -> the bound config field). The literal
// "WALLET_BACKEND_ROUTES_ENABLED" pins the env-var spelling kube depends on: renaming the flag
// to a different word breaks this test, while a cosmetic '-'/'_' swap does not,
// because the replacer maps both spellings onto the same variable.
func TestServeCmd_WalletBackendRoutesEnabledFalseFromEnv(t *testing.T) {
	// No t.Parallel(): t.Setenv is incompatible with parallel tests. DATABASE_URL is
	// cleared and the DB disabled so boot validation can't fail for unrelated reasons.
	t.Setenv("DATABASE_URL", "")
	t.Setenv("WALLET_BACKEND_ROUTES_ENABLED", "false")

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--db-enabled=false"})

	require.NoError(t, cmd.Execute())
	assert.False(t, serveCmd.Cfg.AppConfig.WalletBackendRoutesEnabled,
		"WALLET_BACKEND_ROUTES_ENABLED=false must reach AppConfig.WalletBackendRoutesEnabled; a true here means prd would still serve both routes")
}

// TestServeCmd_WalletBackendRoutesEnabledEnvTrueKeepsRoutesOn is the other half:
// re-enabling in prd is done by flipping that same variable to "true" (or removing
// it), so the binding has to work in both directions rather than only ever latching
// off.
func TestServeCmd_WalletBackendRoutesEnabledEnvTrueKeepsRoutesOn(t *testing.T) {
	// No t.Parallel(): see above.
	t.Setenv("DATABASE_URL", "")
	t.Setenv("WALLET_BACKEND_ROUTES_ENABLED", "true")

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--db-enabled=false"})

	require.NoError(t, cmd.Execute())
	assert.True(t, serveCmd.Cfg.AppConfig.WalletBackendRoutesEnabled)
}

func TestServeCmd_RejectsMaxLedgerKeyAddressesAboveUpstreamCeiling(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--max-ledger-key-addresses", fmt.Sprintf("%d", services.MaxLedgerEntryKeys+1)})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds upstream Stellar RPC ceiling")
}

func TestServeCmd_AcceptsMaxLedgerKeyAddressesAtUpstreamCeiling(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--max-ledger-key-addresses", fmt.Sprintf("%d", services.MaxLedgerEntryKeys), "--database-url", "postgres://localhost/test"})

	require.NoError(t, cmd.Execute())
}

func TestServeCmd_RejectsNonPositiveMaxTokensPerRequest(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--max-tokens-per-request", "0"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--max-tokens-per-request=0 must be positive")
}

func TestServeCmd_RejectsNegativePriceFetchTimeout(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--price-fetch-timeout-seconds", "-1"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--price-fetch-timeout-seconds=-1 must be >= 0")
}

func TestServeCmd_RejectsAccountHistoryMaxLimitAbove100(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--account-history-default-limit", "20",
		"--account-history-max-limit", "101",
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max <= 100")
}

func TestServeCmd_RejectsInvalidAuthMode(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--auth-mode", "bogus"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid auth mode")
}

func TestServeCmd_AcceptsStrictAuthMode(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	// --database-url is required (the DB is a hard dependency), so supply one here
	// to reach and exercise the auth-mode validation.
	cmd.SetArgs([]string{"--auth-mode", "strict", "--database-url", "postgres://localhost/test"})

	require.NoError(t, cmd.Execute())
}

func TestServeCmd_RejectsNegativeAuthClockSkewLeeway(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--auth-clock-skew-leeway", "-1s"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--auth-clock-skew-leeway=-1s must be >= 0 and <= 10m")
}

func TestServeCmd_RejectsAuthClockSkewLeewayAbove10m(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--auth-clock-skew-leeway", "11m"})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be >= 0 and <= 10m")
}

func TestServeCmd_AcceptsAuthClockSkewLeewayBoundaries(t *testing.T) {
	t.Parallel()

	// 0 and the 10m ceiling are both inclusive-valid.
	for _, leeway := range []string{"0s", "10m"} {
		serveCmd := &ServeCmd{Cfg: &config.Config{}}
		cmd := serveCmd.Command()
		cmd.RunE = func(*cobra.Command, []string) error { return nil }
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		// --database-url required to reach and pass the full validation chain.
		cmd.SetArgs([]string{"--auth-clock-skew-leeway", leeway, "--database-url", "postgres://localhost/test"})

		require.NoErrorf(t, cmd.Execute(), "leeway %s should be accepted", leeway)
	}
}

// The defaults: 1H=5m, 1D=15m, 1W=1h, 1M=6h, 1Y=24h, ALL=7d; fetch
// budget 9s (matching prices); $7k volume threshold with volume7d converted
// at 1e7 (USD scaled by 1e7); stats TTL 1h.
func TestServeCmd_PriceHistoryFlagDefaults(t *testing.T) {
	t.Parallel()

	cmd := (&ServeCmd{Cfg: &config.Config{}}).Command()

	intDefaults := map[string]int{
		"price-history-cache-ttl-1h-seconds":  300,
		"price-history-cache-ttl-1d-seconds":  900,
		"price-history-cache-ttl-1w-seconds":  3600,
		"price-history-cache-ttl-1m-seconds":  21600,
		"price-history-cache-ttl-1y-seconds":  86400,
		"price-history-cache-ttl-all-seconds": 604800,
		"token-stats-cache-ttl-seconds":       3600,
	}
	for flag, want := range intDefaults {
		got, err := cmd.Flags().GetInt(flag)
		require.NoError(t, err, flag)
		assert.Equal(t, want, got, flag)
	}

	// Pinned to the handler's request cap rather than to a literal 9: the
	// flag's default is derived from that constant, and this is the
	// assertion that keeps the two from drifting apart if it moves.
	fetchTimeout, err := cmd.Flags().GetInt("price-history-fetch-timeout-seconds")
	require.NoError(t, err)
	assert.Equal(t, int(handlers.TokenPriceHistoryContextTimeout/time.Second), fetchTimeout,
		"the fetch budget defaults to the handler's request cap; past that a caller has already been answered 503 and the fetch only warms the cache")

	minVolume, err := cmd.Flags().GetFloat64("price-history-min-volume-7d-usd")
	require.NoError(t, err)
	assert.Equal(t, float64(7000), minVolume)

	divisor, err := cmd.Flags().GetFloat64("price-history-volume-7d-conversion-divisor")
	require.NoError(t, err)
	assert.Equal(t, float64(10000000), divisor, "Stellar Expert's volume7d is USD scaled by 1e7, so the verdict works with no config")
}

func TestServeCmd_PriceHistoryValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"zero range TTL", []string{"--price-history-cache-ttl-1d-seconds", "0"}, "--price-history-cache-ttl-1d-seconds=0 must be positive"},
		{"negative range TTL", []string{"--price-history-cache-ttl-all-seconds", "-1"}, "--price-history-cache-ttl-all-seconds=-1 must be positive"},
		{"zero fetch timeout", []string{"--price-history-fetch-timeout-seconds", "0"}, "--price-history-fetch-timeout-seconds=0 must be positive"},
		{"negative volume threshold", []string{"--price-history-min-volume-7d-usd", "-5"}, "--price-history-min-volume-7d-usd=-5 must be >= 0"},
		{"negative conversion divisor", []string{"--price-history-volume-7d-conversion-divisor", "-1"}, "--price-history-volume-7d-conversion-divisor=-1 must be >= 0"},
		{"zero token stats TTL", []string{"--token-stats-cache-ttl-seconds", "0"}, "--token-stats-cache-ttl-seconds=0 must be positive"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			serveCmd := &ServeCmd{Cfg: &config.Config{}}
			cmd := serveCmd.Command()
			cmd.RunE = func(*cobra.Command, []string) error { return nil }
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestServeCmd_PriceHistoryAcceptsValidConfig(t *testing.T) {
	t.Parallel()

	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{
		"--price-history-cache-ttl-1h-seconds", "60",
		"--price-history-min-volume-7d-usd", "0", // 0 disables the guard — valid
		"--price-history-volume-7d-conversion-divisor", "10000000",
		"--database-url", "postgres://localhost/test",
	})

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 60, serveCmd.Cfg.PriceHistoryConfig.CacheTTL1HSeconds)
	assert.Equal(t, float64(0), serveCmd.Cfg.PriceHistoryConfig.MinVolume7dUSD)
	assert.Equal(t, float64(10000000), serveCmd.Cfg.PriceHistoryConfig.Volume7dConversionDivisor)
}

// NaN and ±Inf parse fine as float flags and satisfy no ordered comparison,
// so a `< 0` check lets both through. Neither is academic: a NaN divisor makes
// every volume comparison false and reports lowVolume:false for every token,
// and an infinite threshold flags every token — silently, fleet-wide, with the
// service claiming a check it never performed.
func TestServeCmd_RejectsNonFiniteVolumeFlags(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, flag, value string }{
		{"NaN divisor", "--price-history-volume-7d-conversion-divisor", "NaN"},
		{"Inf divisor", "--price-history-volume-7d-conversion-divisor", "+Inf"},
		{"NaN threshold", "--price-history-min-volume-7d-usd", "NaN"},
		{"Inf threshold", "--price-history-min-volume-7d-usd", "+Inf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := (&ServeCmd{Cfg: &config.Config{}}).Command()
			cmd.RunE = func(*cobra.Command, []string) error { return nil }
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{tc.flag, tc.value})

			err := cmd.Execute()
			require.Error(t, err, "a non-finite value must not boot")
			assert.Contains(t, err.Error(), "must be a finite number")
		})
	}
}

// execServe parses args and runs PersistentPreRunE with RunE stubbed out,
// returning the command so tests can assert on the populated config.
func execServe(t *testing.T, args ...string) (*ServeCmd, error) {
	t.Helper()
	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	return serveCmd, cmd.Execute()
}

// Every int flag named *-seconds is multiplied by time.Second in
// internal/api/serve.go, so each needs both bounds: past maxDurationSeconds
// the multiply wraps and the override is silently dropped, and a negative
// value is either silently replaced by a default or wraps to a positive
// duration of centuries. The list is derived from the registered flags, not
// written out, so a new -seconds flag missing from the serve.go table fails
// here the moment it exists.
func TestServeCmd_RejectsDurationSecondsThatOverflow(t *testing.T) {
	t.Parallel()

	var durationFlags []string
	(&ServeCmd{Cfg: &config.Config{}}).Command().Flags().VisitAll(func(f *pflag.Flag) {
		if strings.HasSuffix(f.Name, "-seconds") && f.Value.Type() == "int" {
			durationFlags = append(durationFlags, f.Name)
		}
	})
	require.NotEmpty(t, durationFlags)

	for _, flag := range durationFlags {
		t.Run("rejects overflow "+flag, func(t *testing.T) {
			t.Parallel()
			_, err := execServe(t, "--"+flag, strconv.FormatInt(math.MaxInt64, 10))
			require.Error(t, err, "a value that cannot become a duration must not boot")
			assert.Contains(t, err.Error(), "overflows when converted to a duration")
		})
		t.Run("rejects negative "+flag, func(t *testing.T) {
			t.Parallel()
			_, err := execServe(t, "--"+flag, "-1")
			require.Error(t, err, "a negative duration must not boot")
			assert.Contains(t, err.Error(), fmt.Sprintf("--%s=-1 must be", flag))
		})
	}

	t.Run("accepts the boundary", func(t *testing.T) {
		t.Parallel()
		serveCmd, err := execServe(t,
			"--price-history-cache-ttl-1d-seconds", strconv.FormatInt(maxDurationSeconds, 10),
			"--database-url", "postgres://localhost/test",
		)
		require.NoError(t, err, "the boundary is the largest value that survives the multiply")
		assert.EqualValues(t, maxDurationSeconds, serveCmd.Cfg.PriceHistoryConfig.CacheTTL1DSeconds)
	})
}

func executeServeWithArgs(t *testing.T) *config.Config {
	t.Helper()
	serveCmd := &ServeCmd{Cfg: &config.Config{}}
	cmd := serveCmd.Command()
	cmd.RunE = func(*cobra.Command, []string) error { return nil }
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--db-enabled=false"})
	require.NoError(t, cmd.Execute())
	return serveCmd.Cfg
}

func TestServeCmd_SwapDefaults(t *testing.T) {
	// No t.Parallel(): t.Setenv is incompatible with parallel tests.
	t.Setenv("DATABASE_URL", "")

	cfg := executeServeWithArgs(t)
	assert.False(t, cfg.SwapConfig.LifiEnabled)
	assert.Equal(t, 4, cfg.SwapConfig.SourceTimeoutSeconds)
	assert.Equal(t, "", cfg.SwapConfig.LifiAPIKey)
	assert.Equal(t, "/app/config/venue_icons.json", cfg.SwapConfig.VenueIconsPath)
	assert.Equal(t, "https://horizon-futurenet.stellar.org", cfg.HorizonConfig.HorizonFuturenetURL)
}

func TestServeCmd_SwapEnvOverrides(t *testing.T) {
	// No t.Parallel(): t.Setenv is incompatible with parallel tests.
	t.Setenv("DATABASE_URL", "")
	t.Setenv("SWAP_LIFI_ENABLED", "true")
	t.Setenv("SWAP_LIFI_API_KEY", "k")
	t.Setenv("SWAP_SOURCE_TIMEOUT_SECONDS", "2")
	t.Setenv("SWAP_SDEX_ORDERBOOK_PUBNET_URL", "http://ob-pubnet")
	t.Setenv("SWAP_SDEX_ORDERBOOK_TESTNET_URL", "http://ob-testnet")
	t.Setenv("SWAP_SDEX_ORDERBOOK_FUTURENET_URL", "http://ob-futurenet")
	t.Setenv("SWAP_VENUE_ICONS_PATH", "/etc/icons.json")

	cfg := executeServeWithArgs(t)
	assert.True(t, cfg.SwapConfig.LifiEnabled)
	assert.Equal(t, "k", cfg.SwapConfig.LifiAPIKey)
	assert.Equal(t, 2, cfg.SwapConfig.SourceTimeoutSeconds)
	assert.Equal(t, "http://ob-pubnet", cfg.SwapConfig.SdexOrderbookPubnetURL)
	assert.Equal(t, "http://ob-testnet", cfg.SwapConfig.SdexOrderbookTestnetURL)
	assert.Equal(t, "http://ob-futurenet", cfg.SwapConfig.SdexOrderbookFuturenetURL)
	assert.Equal(t, "/etc/icons.json", cfg.SwapConfig.VenueIconsPath)
}

func TestServeCmd_VenueIconsFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(bad, []byte(`{"Aquarius": "aquarius.png"}`), 0o600))
	lifi := []string{"--db-enabled=false", "--swap-lifi-enabled", "--swap-lifi-api-key", "k", "--swap-venue-icons-path"}
	_, err := execServe(t, append(lifi, bad)...)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--swap-venue-icons-path: venue icons "+bad)

	good := filepath.Join(dir, "good.json")
	require.NoError(t, os.WriteFile(good, []byte(`{"Aquarius": "https://icons.example/aquarius.png"}`), 0o600))
	_, err = execServe(t, append(lifi, good)...)
	require.NoError(t, err)

	// Absent is how an environment without the ConfigMap key runs.
	_, err = execServe(t, append(lifi, filepath.Join(dir, "missing.json"))...)
	require.NoError(t, err)
	_, err = execServe(t, append(lifi, "")...)
	require.NoError(t, err)

	// Only LI.FI reads the file, so it cannot keep an environment without
	// LI.FI from starting.
	_, err = execServe(t, "--db-enabled=false", "--swap-venue-icons-path", bad)
	require.NoError(t, err)
}

func TestServeCmd_LifiRequiresAPIKey(t *testing.T) {
	t.Parallel()
	_, err := execServe(t, "--db-enabled=false", "--swap-lifi-enabled")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--swap-lifi-api-key (env SWAP_LIFI_API_KEY) is required when --swap-lifi-enabled is true")

	s, err := execServe(t, "--db-enabled=false", "--swap-lifi-enabled", "--swap-lifi-api-key", "k")
	require.NoError(t, err)
	assert.True(t, s.Cfg.SwapConfig.LifiEnabled)
}

func TestServeCmd_SwapSourceTimeoutStaysBelowWriteTimeout(t *testing.T) {
	t.Parallel()
	limit := int(api.DefaultWriteTimeout / time.Second)
	_, err := execServe(t, "--db-enabled=false", "--swap-source-timeout-seconds", strconv.Itoa(limit))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--swap-source-timeout-seconds="+strconv.Itoa(limit)+" must be below the server write timeout")

	s, err := execServe(t, "--db-enabled=false", "--swap-source-timeout-seconds", strconv.Itoa(limit-1))
	require.NoError(t, err)
	assert.Equal(t, limit-1, s.Cfg.SwapConfig.SourceTimeoutSeconds)
}

// The agreed defaults for /assets/search. StellarExpert bills every call we
// make, so the TTL sets the price of a popular query (one call per window)
// and the cap bounds the price of a single call.
func TestServeCmd_AssetSearchFlagDefaults(t *testing.T) {
	t.Parallel()

	cmd := (&ServeCmd{Cfg: &config.Config{}}).Command()

	ttl, err := cmd.Flags().GetInt("asset-search-cache-ttl-seconds")
	require.NoError(t, err)
	assert.Equal(t, 21600, ttl, "6 hours")

	emptyTTL, err := cmd.Flags().GetInt("asset-search-empty-cache-ttl-seconds")
	require.NoError(t, err)
	assert.Equal(t, 300, emptyTTL, "5 minutes")

	maxLimit, err := cmd.Flags().GetInt("asset-search-max-limit")
	require.NoError(t, err)
	assert.Equal(t, 100, maxLimit)
}

func TestServeCmd_AssetSearchValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		// A zero TTL would silently turn off caching against a paid upstream.
		{"zero cache TTL", []string{"--asset-search-cache-ttl-seconds", "0"}, "--asset-search-cache-ttl-seconds=0 must be positive"},
		{"zero empty-answer cache TTL", []string{"--asset-search-empty-cache-ttl-seconds", "0"}, "--asset-search-empty-cache-ttl-seconds=0 must be positive"},
		{"zero max limit", []string{"--asset-search-max-limit", "0"}, "--asset-search-max-limit=0 must be positive"},
		{"negative max limit", []string{"--asset-search-max-limit", "-1"}, "--asset-search-max-limit=-1 must be positive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := execServe(t, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestServeCmd_AssetSearchAcceptsValidConfig(t *testing.T) {
	t.Parallel()

	serveCmd, err := execServe(t,
		"--asset-search-cache-ttl-seconds", "900",
		"--asset-search-empty-cache-ttl-seconds", "120",
		"--asset-search-max-limit", "50",
		"--database-url", "postgres://localhost/test",
	)
	require.NoError(t, err)
	assert.Equal(t, 900, serveCmd.Cfg.AssetSearchConfig.CacheTTLSeconds)
	assert.Equal(t, 120, serveCmd.Cfg.AssetSearchConfig.EmptyCacheTTLSeconds)
	assert.Equal(t, 50, serveCmd.Cfg.AssetSearchConfig.MaxLimit)
}
