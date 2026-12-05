package swap

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"

	"github.com/stellar/freighter-backend-v2/internal/logger"
	"github.com/stellar/freighter-backend-v2/internal/metrics"
	"github.com/stellar/freighter-backend-v2/internal/types"
)

// LoadVenueIcons reads the venue icons file: a JSON object from venue name,
// as it appears in SwapHop.Venue, to the absolute https URL of its icon.
// A missing file is fs.ErrNotExist. A file that does not parse returns nil
// and an error. Bad entries return one error naming each, with the other
// entries, so one typo in a ConfigMap edit does not strip every icon.
func LoadVenueIcons(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var icons map[string]string
	if err := json.Unmarshal(data, &icons); err != nil {
		return nil, fmt.Errorf("venue icons %s: %w", path, err)
	}
	if icons == nil {
		return nil, fmt.Errorf("venue icons %s: not a JSON object", path)
	}
	var bad []error
	for venue, raw := range icons {
		u, err := url.Parse(raw)
		switch {
		case venue == "" || strings.TrimSpace(venue) != venue:
			bad = append(bad, fmt.Errorf("venue icons %s: venue name %q is empty or padded", path, venue))
		// https only: iOS App Transport Security refuses cleartext images,
		// so an http icon would load on some clients and not others.
		case err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.ContainsAny(raw, " \t\r\n"):
			bad = append(bad, fmt.Errorf("venue icons %s: %q for %q must be an absolute https URL", path, raw, venue))
		default:
			continue
		}
		delete(icons, venue)
	}
	return icons, errors.Join(bad...)
}

// venueIcons reads the file on every quote, like protocols.json, so a
// ConfigMap change applies without a restart. No file means no icons; a
// bad one is logged, since serve checked it at startup, and whatever it
// still holds is served. Each read is counted so a bad file can alert.
func venueIcons(path string, m *metrics.Swap) map[string]string {
	if path == "" {
		return nil
	}
	icons, err := LoadVenueIcons(path)
	switch {
	case err == nil:
		metrics.RecordSwapVenueIconsLoad(m, "loaded")
	case errors.Is(err, fs.ErrNotExist):
		metrics.RecordSwapVenueIconsLoad(m, "missing")
	case icons != nil:
		metrics.RecordSwapVenueIconsLoad(m, "partial")
		logger.Warn("swap: bad entries in venue icons file, serving the rest", "error", err)
	default:
		metrics.RecordSwapVenueIconsLoad(m, "unreadable")
		logger.Warn("swap: venue icons file unreadable, serving no icons", "error", err)
	}
	return icons
}

func setVenueIcons(paths []types.SwapPath, icons map[string]string) {
	for i := range paths {
		for j := range paths[i].Hops {
			paths[i].Hops[j].Icon = icons[paths[i].Hops[j].Venue]
		}
	}
}
