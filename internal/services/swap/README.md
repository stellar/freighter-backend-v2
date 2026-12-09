# Swap routing

`POST /api/v1/swap/quotes` asks every source for a route, in parallel, and
returns them ranked best first. `POST /api/v1/swap/tx` builds the transaction
for the route the user picked, through the source that quoted it.

| Source | File | Pairs | Upstream |
|---|---|---|---|
| `classic` | `classic.go` | classic assets only | sdex-orderbook where configured, else Horizon path finding |
| `lifi` | `lifi.go` | any, pubnet, send mode only | LI.FI API |

The router (`router.go`) does not refer to a source by name. It handles
timeouts, panics, route validation, ranking and metrics for all of them.

## Adding a source

1. **Implement `Source`** (`source.go`) in a new file in this package. The
   doc comment on each method is the contract.
2. **Run the contract test.** Add a test that calls `checkSourceContract`
   (`source_contract_test.go`) with your source wired to fake upstreams. Add
   tests for your own error mapping too: which upstream response becomes
   `ErrNoRoute`, `ErrRateLimited`, and so on.
3. **Check what a third party builds.** If an upstream returns the
   transaction, decode it and refuse anything other than what was quoted:
   the contract called, the amounts, the authorization tree and the fees.
   `lifi_checks.go` does this for LI.FI. Without it, a compromised or buggy
   upstream can make the user sign anything.
4. **Wire it up.**
   - Add the config to `SwapConfig` (`internal/config/config.go`).
   - Add the flags to `cmd/serve/serve.go`. A required value (such as an API
     key) gets a startup check there.
   - Add the constructor call next to the others in `internal/api/serve.go`.
   - Add the env vars to `configs/.toml-EXAMPLE`.
5. **Operate it.** Metrics need nothing new:
   `freighter_swap_source_requests_total` is labelled by `Name()`. Add the
   env vars to the kube manifests and a runbook entry for the upstream.

The extension and mobile clients decide how a source and its hop venues are
shown, so tell those teams the new name before it ships.

## Adding a LI.FI aggregator

LI.FI's swap contract delegates each swap to an aggregator, named by
`params.interface` in the transaction. The backend only quotes and builds
through aggregators it can verify, listed in `lifiInterfaces`
(`lifi_interface.go`); any other is refused, and LI.FI shows as unavailable
for that quote.

| Interface | Entry | Aggregator |
|---|---|---|
| `soroswap_aggregator_v3` | `lifi_soroswap.go` | Soroswap's, `swap_exact_in` |
| `xoxno` | `lifi_xoxno.go` | XOXNO's, `execute_strategy` |

1. **Add `lifi_<name>.go`** with one `lifiInterface` entry: the pinned
   mainnet aggregator address, the function the auth tree calls, the length
   of `params.args`, and the three functions for what depends on its layout:
   `checkArgs` (its arguments in `params.args`), `aggregatorIn` (the
   aggregator call in the auth tree, returning the input it must receive) and
   `paths` (the display route). `lifi_soroswap.go` is the example.
2. **Register it** in `lifiInterfaces` under the interface symbol.
3. **Test it against a live quote.** Save a real `/v1/quote` response as
   `testdata/lifi_quote_<name>_*.json`; synthetic envelopes miss LI.FI's real
   shape. It must decode, quote with paths, build untouched, and fail the
   tamper cases for its own arguments.

The envelope, fee cap, auth-tree sum, trustline and time-bound checks are
shared and need nothing.

The checks rely on one property of LI.FI's swap contract: it refuses a swap
that delivers the receiver less than `params.min_amount_out` of `token_out`,
whatever the aggregator does, so an aggregator's own payload only has to
name the right tokens and the reviewed minimum, plus anything that selects a
fee, such as XOXNO's referral id. Re-confirm it before adding
an aggregator: simulate a live quote with only `min_amount_out` raised above
`estimate.toAmount`; the contract must fail it.

## Venue icons

Each hop of a LI.FI route carries `icon`, its venue's icon URL, looked up by
venue name in the venue icons file: `--swap-venue-icons-path` (env
`SWAP_VENUE_ICONS_PATH`, default `/app/config/venue_icons.json`), a JSON
object from venue name to absolute https URL (iOS refuses cleartext images).

```json
{
  "Aquarius": "https://freighter-protocol-icons.stellar.org/protocol-icons/aquarius.png",
  "Soroswap": "https://freighter-protocol-icons.stellar.org/protocol-icons/soroswap.png",
  "SushiSwap": "https://freighter-protocol-icons.stellar.org/protocol-icons/sushiswap.png"
}
```

The key is the name exactly as it appears in `hop.venue`, case included: a
decoded venue's display name (`lifiVenues` in `lifi_route.go`: `Aquarius`,
`SushiSwap`, `Soroswap`, not the `Aqua`/`Sushi` symbols) or, for a venue the
parser does not decode, the symbol LI.FI used. A venue not in the file has no `icon` and
clients show a placeholder; classic (`stellar-dex`) hops never have one, as
clients draw their own Stellar logo.

The file is read on every quote, like `protocols.json`, so adding a venue is
a change to the `freighter-protocols-config` ConfigMap in `stellar/kube`
(one key next to `protocols.json`, in each environment) with no restart.
With LI.FI enabled, `serve` refuses to start on a file it cannot parse or
that holds a bad entry; an absent file means no icons. A bad entry edited in
after startup is logged on each quote and the other entries still serve.
Every read counts in `freighter_swap_venue_icons_load_total{result}`
(`loaded`, `partial`, `missing`, `unreadable`), so `partial` or `unreadable`
after a ConfigMap change is the alert that the change broke the file. The PNG itself lives in `stellar/freighter-protocol-icons`.

A venue the parser does not decode is still shown, as one hop named as LI.FI
names it, without a pool or hop amounts.
`freighter_swap_lifi_passthrough_hop_total` counts those: a venue that keeps
appearing there needs a decoder, and an entry here.
`freighter_swap_lifi_unknown_hop_total` means a route collapsed to one
synthetic hop named after its aggregator (Soroswap, XOXNO) because it could
not be read.
