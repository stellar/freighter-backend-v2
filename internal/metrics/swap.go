// ABOUTME: Defines the swap routing Prometheus collectors and their nil-safe record helpers.
// ABOUTME: Covers per-source call outcomes, unreadable LI.FI hops, and quote winner margins.
package metrics

import "github.com/prometheus/client_golang/prometheus"

// knownHopVenues is the closed set of venue label values. Phoenix and Comet are
// listed although the parser does not read them yet, so an unparsed hop is
// counted under its real name rather than "other".
var knownHopVenues = map[string]bool{"Aqua": true, "Sushi": true, "Soroswap": true, "Phoenix": true, "Comet": true}

// Swap holds swap routing metrics. Must be created via NewSwap.
type Swap struct {
	SourceRequests  *prometheus.CounterVec
	UnknownHops     *prometheus.CounterVec
	PassthroughHops *prometheus.CounterVec
	HopLabels       *prometheus.CounterVec
	HopAmounts      *prometheus.CounterVec
	VenueIconsLoad  *prometheus.CounterVec
	Winners         *prometheus.CounterVec
	MarginBps       *prometheus.HistogramVec

	OrderbookFallbacks *prometheus.CounterVec
}

// NewSwap creates and registers swap metrics with the given registerer.
func NewSwap(reg prometheus.Registerer) *Swap {
	s := &Swap{
		SourceRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_source_requests_total",
			Help: "Swap source calls by source, op (quote|build) and result (ok|no_route|insufficient_balance|rate_limited|timeout|check_failed|quote_moved|bad_request|account_not_found|error).",
		}, []string{"source", "op", "result"}),
		UnknownHops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_lifi_unknown_hop_total",
			Help: "LI.FI routes shown as one synthetic hop named after the aggregator (Soroswap, XOXNO) because the backend could not read them, by the venue it failed on (other: no venue).",
		}, []string{"venue"}),
		PassthroughHops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_lifi_passthrough_hop_total",
			Help: "LI.FI route hops served under a venue the backend does not decode, by venue; the route is served intact, that hop has no pool and the route has no hop amounts.",
		}, []string{"venue"}),
		HopLabels: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_lifi_hop_label_total",
			Help: "Middle tokens of LI.FI routes by label result (labeled|not_sac|unresolved); unresolved hops are served as contract IDs.",
		}, []string{"result"}),
		HopAmounts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_lifi_hop_amounts_total",
			Help: "LI.FI routes by per-hop amount result (attached|missing|mismatch|no_decimals); only attached routes carry hop amounts.",
		}, []string{"result"}),
		VenueIconsLoad: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_venue_icons_load_total",
			Help: "Venue icons file reads, one per LI.FI route that reaches icon lookup (loaded|partial|missing|unreadable); partial drops the entries that failed, unreadable and missing serve no icons.",
		}, []string{"result"}),
		Winners: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_quote_winner_total",
			Help: "Winning source when two or more sources quoted, by pair kind (classic|soroban).",
		}, []string{"winner", "pair"}),
		MarginBps: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "freighter_swap_quote_margin_bps",
			Help:    "How far the winning quote beat the runner-up, in basis points.",
			Buckets: []float64{1, 5, 10, 25, 50, 100, 250, 500, 1000},
		}, []string{"winner"}),
		OrderbookFallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "freighter_swap_orderbook_fallback_total",
			Help: "Classic quotes answered by Horizon because sdex-orderbook could not, by network and reason (not_ready|timeout|error).",
		}, []string{"network", "reason"}),
	}
	reg.MustRegister(s.SourceRequests, s.UnknownHops, s.PassthroughHops, s.HopLabels, s.HopAmounts, s.VenueIconsLoad, s.Winners, s.MarginBps, s.OrderbookFallbacks)
	return s
}

// RecordSwapSource records one swap source call outcome. Nil-safe.
func RecordSwapSource(m *Swap, source, op, result string) {
	if m == nil {
		return
	}
	m.SourceRequests.WithLabelValues(source, op, result).Inc()
}

// RecordSwapPassthroughHop records an LI.FI hop served under a venue the
// backend does not decode. Venues outside the closed set are bucketed as
// "other". Nil-safe.
func RecordSwapPassthroughHop(m *Swap, venue string) {
	if m == nil {
		return
	}
	if !knownHopVenues[venue] {
		venue = "other"
	}
	m.PassthroughHops.WithLabelValues(venue).Inc()
}

// RecordSwapUnknownHop records an LI.FI route collapsed to one synthetic hop
// named after its aggregator because it could not be read, by the venue it failed on. Venues
// outside the closed set are bucketed as "other". Nil-safe.
func RecordSwapUnknownHop(m *Swap, venue string) {
	if m == nil {
		return
	}
	if !knownHopVenues[venue] {
		venue = "other"
	}
	m.UnknownHops.WithLabelValues(venue).Inc()
}

// RecordSwapWinner records the winning source of a multi-source quote and the
// margin over the runner-up in basis points. Nil-safe.
func RecordSwapWinner(m *Swap, winner, pair string, marginBps float64) {
	if m == nil {
		return
	}
	m.Winners.WithLabelValues(winner, pair).Inc()
	m.MarginBps.WithLabelValues(winner).Observe(marginBps)
}

// RecordSwapOrderbookFallback records a classic quote that fell back to
// Horizon. Nil-safe.
func RecordSwapOrderbookFallback(m *Swap, network, reason string) {
	if m == nil {
		return
	}
	m.OrderbookFallbacks.WithLabelValues(network, reason).Inc()
}

// RecordSwapHopLabel records how one middle token of a LI.FI route was labelled. Nil-safe.
func RecordSwapHopLabel(m *Swap, result string) {
	if m == nil {
		return
	}
	m.HopLabels.WithLabelValues(result).Inc()
}

// RecordSwapVenueIconsLoad records a venue icons file read. Nil-safe.
func RecordSwapVenueIconsLoad(m *Swap, result string) {
	if m == nil {
		return
	}
	m.VenueIconsLoad.WithLabelValues(result).Inc()
}

// RecordSwapHopAmounts records whether a LI.FI route got per-hop amounts. Nil-safe.
func RecordSwapHopAmounts(m *Swap, result string) {
	if m == nil {
		return
	}
	m.HopAmounts.WithLabelValues(result).Inc()
}
