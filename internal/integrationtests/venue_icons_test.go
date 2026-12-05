package integrationtests

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/stellar/freighter-backend-v2/internal/integrationtests/infrastructure"
)

// The venue icons file is read from the same mount as protocols.json. These
// tests boot the real image with a file at the default path and no
// SWAP_VENUE_ICONS_PATH. The invalid-file boot refusing is what pins the
// flag default to the mount path (a file serve never finds cannot be
// refused); the valid file booting pins the validation against the real
// fixture; the LI.FI-off boot pins the check to LI.FI. A quote that reads
// the file needs a LI.FI upstream, which the integration network does not
// have; the unit tests in internal/services/swap cover the read itself.
type VenueIconsTestSuite struct {
	suite.Suite
	containers *infrastructure.SharedContainers
}

const venueIconsContainerPath = "/app/config/venue_icons.json"

var lifiEnabledEnv = map[string]string{
	"SWAP_LIFI_ENABLED": "true",
	"SWAP_LIFI_API_KEY": "integration-test-placeholder",
}

func (s *VenueIconsTestSuite) start(name, fixture string, env map[string]string, waitFor wait.Strategy) *infrastructure.FreighterBackendContainer {
	s.T().Helper()
	c, err := s.containers.StartFreighterContainer(context.Background(), name, env, []testcontainers.ContainerFile{{
		HostFilePath:      "../../internal/integrationtests/infrastructure/testdata/" + fixture,
		ContainerFilePath: venueIconsContainerPath,
		FileMode:          0o644,
	}}, waitFor)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = c.Terminate(context.Background()) })
	return c
}

func (s *VenueIconsTestSuite) TestServeStartsWithValidFileAtDefaultPath() {
	c := s.start("freighter-venue-icons-valid", "venue_icons.json", lifiEnabledEnv, wait.ForHTTP("/api/v1/ping"))
	url, err := c.GetConnectionString(context.Background())
	require.NoError(s.T(), err)
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/ping", url))
	require.NoError(s.T(), err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(s.T(), http.StatusOK, resp.StatusCode)
}

func (s *VenueIconsTestSuite) TestServeRefusesInvalidFileWhenLifiEnabled() {
	t := s.T()
	ctx := context.Background()
	c := s.start("freighter-venue-icons-invalid", "invalid_venue_icons.json", lifiEnabledEnv, wait.ForExit().WithExitTimeout(60*time.Second))

	state, err := c.State(ctx)
	require.NoError(t, err)
	require.NotEqual(t, 0, state.ExitCode, "serve must refuse to start")

	logs, err := c.Logs(ctx)
	require.NoError(t, err)
	defer func() { _ = logs.Close() }()
	out, err := io.ReadAll(logs)
	require.NoError(t, err)
	require.Contains(t, string(out), "--swap-venue-icons-path: venue icons "+venueIconsContainerPath)
}

func (s *VenueIconsTestSuite) TestServeIgnoresInvalidFileWhenLifiDisabled() {
	c := s.start("freighter-venue-icons-invalid-lifi-off", "invalid_venue_icons.json", nil, wait.ForHTTP("/api/v1/ping"))
	url, err := c.GetConnectionString(context.Background())
	require.NoError(s.T(), err)
	resp, err := http.Get(fmt.Sprintf("%s/api/v1/ping", url))
	require.NoError(s.T(), err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(s.T(), http.StatusOK, resp.StatusCode)
}
