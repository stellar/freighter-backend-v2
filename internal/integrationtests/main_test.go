package integrationtests

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/stellar/freighter-backend-v2/internal/integrationtests/infrastructure"
)

func TestIntegrationTests(t *testing.T) {
	if os.Getenv("ENABLE_INTEGRATION_TESTS") != "true" {
		t.Skip("Skipping integration tests: ENABLE_INTEGRATION_TESTS is not 'true'")
	}

	containers := infrastructure.NewSharedContainers(t)
	defer containers.Cleanup(context.Background())

	t.Run("SchemaTestSuite", func(t *testing.T) {
		suite.Run(t, &SchemaTestSuite{
			appPostgresContainer: containers.AppPostgresContainer,
		})
	})
	t.Run("ProtocolsTestSuite", func(t *testing.T) {
		suite.Run(t, &ProtocolsTestSuite{
			freighterContainer: containers.FreighterContainer,
		})
	})
	t.Run("HealthTestSuite", func(t *testing.T) {
		suite.Run(t, &HealthTestSuite{
			freighterContainer: containers.FreighterContainer,
		})
	})
	t.Run("MetricsTestSuite", func(t *testing.T) {
		suite.Run(t, &MetricsTestSuite{
			freighterContainer: containers.FreighterContainer,
		})
	})
	t.Run("LedgerKeyAccountsTestSuite", func(t *testing.T) {
		suite.Run(t, &LedgerKeyAccountsTestSuite{
			freighterContainer: containers.FreighterContainer,
		})
	})
	t.Run("UserLinkTestSuite", func(t *testing.T) {
		suite.Run(t, &UserLinkTestSuite{
			freighterContainer:   containers.FreighterContainer,
			appPostgresContainer: containers.AppPostgresContainer,
		})
	})
	t.Run("UserTestSuite", func(t *testing.T) {
		suite.Run(t, &UserTestSuite{
			freighterContainer: containers.FreighterContainer,
		})
	})
	t.Run("CrossChainDepositTestSuite", func(t *testing.T) {
		suite.Run(t, &CrossChainDepositTestSuite{
			freighterContainer: containers.FreighterContainer,
			rpcContainer:       containers.RpcContainer,
		})
	})
}
