// ABOUTME: Container types, image management, and creation functions for integration tests.
// ABOUTME: Provides TestContainer wrapper, pre-built image management, and per-service container factories.
package infrastructure

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/docker/go-connections/nat"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/redis"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	RedisContainerName      = "redis"
	RedisContainerPort      = "6379"
	RedisContainerImage     = "redis:7-alpine"
	FreighterContainerName  = "freighter"
	FreighterContainerHost  = "0.0.0.0"
	FreighterContainerPort  = "3002"
	FreighterMetricsHost    = "0.0.0.0"
	FreighterMetricsPort    = "9090"
	FreighterContainerTag   = "integration-test"
	FreighterDockerfilePath = "deployments/Dockerfile"

	// App database: a dedicated Postgres for freighter-backend-v2 (separate from
	// the Stellar Core DB above). serve requires DATABASE_URL and pings it on
	// boot, so the integration harness must provide a reachable database.
	AppPostgresContainerName = "freighter-postgres"
	AppPostgresImage         = "postgres:16-alpine"
	AppDatabaseURL           = "postgres://freighter:freighter@freighter-postgres:5432/freighter?sslmode=disable"

	RPCHealthTimeout       = 120 * time.Second
	DefaultProtocolVersion = 30
)

// TestContainer wraps a testcontainer with convenience methods for host/port/connection info.
type TestContainer struct {
	testcontainers.Container
	MappedPortStr string
}

// GetConnectionString returns the HTTP connection string for the container.
func (c *TestContainer) GetConnectionString(ctx context.Context) (string, error) {
	host, err := c.GetHost(ctx)
	if err != nil {
		return "", fmt.Errorf("getting host: %w", err)
	}

	port, err := c.GetPort(ctx)
	if err != nil {
		return "", fmt.Errorf("getting port: %w", err)
	}

	return fmt.Sprintf("http://%s:%s", host, port), nil
}

// GetHost returns the mapped host for the container.
func (c *TestContainer) GetHost(ctx context.Context) (string, error) {
	return c.Host(ctx)
}

// GetPort returns the mapped port string for the container.
func (c *TestContainer) GetPort(ctx context.Context) (string, error) {
	p, err := c.MappedPort(ctx, nat.Port(c.MappedPortStr))
	if err != nil {
		return "", err
	}
	return p.Port(), nil
}

// FreighterBackendContainer wraps a TestContainer for the freighter backend service.
// The API listens on FreighterContainerPort and Prometheus metrics on FreighterMetricsPort.
type FreighterBackendContainer struct {
	*TestContainer
}

// GetMetricsConnectionString returns the HTTP connection string for the internal metrics server.
func (c *FreighterBackendContainer) GetMetricsConnectionString(ctx context.Context) (string, error) {
	host, err := c.GetHost(ctx)
	if err != nil {
		return "", fmt.Errorf("getting host: %w", err)
	}

	port, err := c.MappedPort(ctx, nat.Port(FreighterMetricsPort))
	if err != nil {
		return "", fmt.Errorf("getting metrics port: %w", err)
	}

	return fmt.Sprintf("http://%s:%s", host, port.Port()), nil
}

// getGitCommitHash returns the current git commit hash (short form).
// Falls back to "latest" if not in a git repository or if git command fails.
func getGitCommitHash() string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "latest"
	}
	return strings.TrimSpace(string(out))
}

// imageExists checks whether a Docker image with the given name exists locally.
func imageExists(imageName string) bool {
	cmd := exec.Command("docker", "images", "-q", imageName)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

// shouldRebuildImage returns true if the image should be rebuilt, either because
// it doesn't exist or FORCE_REBUILD is set.
func shouldRebuildImage(imageTag string) bool {
	if os.Getenv("FORCE_REBUILD") == "true" {
		return true
	}
	return !imageExists(imageTag)
}

// ensureFreighterBackendImage builds the freighter-backend Docker image if needed.
// Building the image before starting containers gives Stellar Core time to advance ledgers.
func ensureFreighterBackendImage(ctx context.Context, baseTag string) (string, error) {
	commitHash := getGitCommitHash()
	imageTag := fmt.Sprintf("freighter-backend:%s-%s", baseTag, commitHash)
	if !shouldRebuildImage(imageTag) {
		return imageTag, nil
	}

	// Build from repo root
	_, filename, _, _ := runtime.Caller(0)
	repoRoot := filepath.Join(filepath.Dir(filename), "..", "..", "..")

	cmd := exec.CommandContext(ctx, "docker", "build",
		"-t", imageTag,
		"-f", filepath.Join(repoRoot, FreighterDockerfilePath),
		repoRoot,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("building freighter-backend image: %w", err)
	}

	return imageTag, nil
}

// createRedisContainer starts a Redis container for testing.
func createRedisContainer(ctx context.Context, testNetwork *testcontainers.DockerNetwork) (*redis.RedisContainer, error) {
	container, err := redis.Run(ctx,
		RedisContainerImage,
		network.WithNetwork([]string{RedisContainerName}, testNetwork),
	)
	if err != nil {
		return nil, fmt.Errorf("creating redis container: %w", err)
	}
	return container, nil
}

// createPostgresContainer starts a PostgreSQL container for Stellar Core.
func createPostgresContainer(ctx context.Context, testNetwork *testcontainers.DockerNetwork) (*TestContainer, error) {
	containerRequest := testcontainers.ContainerRequest{
		Name:  "core-postgres",
		Image: "postgres:9.6.17-alpine",
		Labels: map[string]string{
			"org.testcontainers.session-id": "freighter-integration-tests",
		},
		Env: map[string]string{
			"POSTGRES_PASSWORD": "mysecretpassword",
			"POSTGRES_DB":       "stellar",
		},
		Networks:     []string{testNetwork.Name},
		ExposedPorts: []string{"5432/tcp"},
		WaitingFor:   wait.ForListeningPort("5432/tcp"),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: containerRequest,
		Reuse:            true,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating core postgres container: %w", err)
	}

	return &TestContainer{Container: container, MappedPortStr: "5432"}, nil
}

// createAppPostgresContainer starts the Postgres that freighter-backend-v2 itself
// connects to (DATABASE_URL). serve opens a pool and pings it on boot, so without
// this the freighter container fails fast and never serves /api/v1/ping.
func createAppPostgresContainer(ctx context.Context, testNetwork *testcontainers.DockerNetwork) (*TestContainer, error) {
	containerRequest := testcontainers.ContainerRequest{
		Name:  AppPostgresContainerName,
		Image: AppPostgresImage,
		Labels: map[string]string{
			"org.testcontainers.session-id": "freighter-integration-tests",
		},
		Env: map[string]string{
			"POSTGRES_USER":     "freighter",
			"POSTGRES_PASSWORD": "freighter",
			"POSTGRES_DB":       "freighter",
		},
		Networks:     []string{testNetwork.Name},
		ExposedPorts: []string{"5432/tcp"},
		// Wait for Postgres readiness, not just the open port: the official image
		// starts, runs init, then restarts, so a port-only wait lets serve's boot
		// Ping race that restart and flake. Mirror postgres.BasicWaitStrategies.
		WaitingFor: wait.ForAll(
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			wait.ForListeningPort("5432/tcp"),
		),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: containerRequest,
		Reuse:            true,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating app postgres container: %w", err)
	}

	return &TestContainer{Container: container, MappedPortStr: "5432"}, nil
}

// AppDatabaseHostURL returns a DATABASE_URL for the app Postgres that is
// reachable from the test process (host-mapped port), as opposed to
// AppDatabaseURL, which is only resolvable from inside the Docker network.
func AppDatabaseHostURL(ctx context.Context, appPostgres *TestContainer) (string, error) {
	host, err := appPostgres.GetHost(ctx)
	if err != nil {
		return "", fmt.Errorf("getting app postgres host: %w", err)
	}
	port, err := appPostgres.GetPort(ctx)
	if err != nil {
		return "", fmt.Errorf("getting app postgres port: %w", err)
	}
	return fmt.Sprintf("postgres://freighter:freighter@%s:%s/freighter?sslmode=disable", host, port), nil
}

// createStellarCoreContainer starts a Stellar Core container in standalone mode.
func createStellarCoreContainer(ctx context.Context, testNetwork *testcontainers.DockerNetwork) (*TestContainer, error) {
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Dir(filename)

	containerRequest := testcontainers.ContainerRequest{
		Name:  "stellar-core",
		Image: "stellar/stellar-core:30",
		Labels: map[string]string{
			"org.testcontainers.session-id": "freighter-integration-tests",
		},
		Files: []testcontainers.ContainerFile{
			{
				HostFilePath:      filepath.Join(dir, "config", "standalone-core.cfg"),
				ContainerFilePath: "/stellar-core.cfg",
				FileMode:          0o644,
			},
			{
				HostFilePath:      filepath.Join(dir, "config", "core-start.sh"),
				ContainerFilePath: "/start",
				FileMode:          0o755,
			},
		},
		Entrypoint: []string{"/bin/bash"},
		Cmd:        []string{"/start", "standalone"},
		Networks:   []string{testNetwork.Name},
		ExposedPorts: []string{
			"11625/tcp", // Peer port
			"11626/tcp", // HTTP port
			"1570/tcp",  // History archive port
		},
		WaitingFor: wait.ForAll(
			wait.ForListeningPort("11626/tcp"),
			wait.ForHTTP("/info").
				WithPort("11626/tcp").
				WithPollInterval(2*time.Second),
			wait.ForLog("Ledger close complete: 8"),
		),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: containerRequest,
		Reuse:            true,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating stellar-core container: %w", err)
	}

	tc := &TestContainer{Container: container, MappedPortStr: "11626"}

	if err := triggerProtocolUpgrade(ctx, tc, DefaultProtocolVersion); err != nil {
		return nil, fmt.Errorf("triggering protocol upgrade: %w", err)
	}

	return tc, nil
}

// triggerProtocolUpgrade triggers a protocol upgrade on Stellar Core
// by making an HTTP request to the container's mapped port from the test host.
func triggerProtocolUpgrade(ctx context.Context, container *TestContainer, version int) error {
	coreURL, err := container.GetConnectionString(ctx)
	if err != nil {
		return fmt.Errorf("getting core connection string: %w", err)
	}

	upgradeURL := fmt.Sprintf("%s/upgrades?mode=set&upgradetime=1970-01-01T00:00:00Z&protocolversion=%d", coreURL, version)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(upgradeURL) //nolint:noctx
	if err != nil {
		return fmt.Errorf("triggering protocol upgrade: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("protocol upgrade failed with status code: %d", resp.StatusCode)
	}

	return nil
}

// createRPCContainer starts a Stellar RPC container for testing.
func createRPCContainer(ctx context.Context, testNetwork *testcontainers.DockerNetwork) (*TestContainer, error) {
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Dir(filename)

	containerRequest := testcontainers.ContainerRequest{
		Name:  "stellar-rpc",
		Image: "stellar/stellar-rpc:30.0.0",
		Labels: map[string]string{
			"org.testcontainers.session-id": "freighter-integration-tests",
		},
		Files: []testcontainers.ContainerFile{
			{
				HostFilePath:      filepath.Join(dir, "config", "captive-core.cfg"),
				ContainerFilePath: "/config/captive-core.cfg",
				FileMode:          0o644,
			},
			{
				HostFilePath:      filepath.Join(dir, "config", "stellar_rpc_config.toml"),
				ContainerFilePath: "/config/stellar_rpc_config.toml",
				FileMode:          0o644,
			},
		},
		Cmd:          []string{"--config-path", "/config/stellar_rpc_config.toml"},
		Networks:     []string{testNetwork.Name},
		ExposedPorts: []string{"8000/tcp"},
		WaitingFor: wait.ForAll(
			wait.ForListeningPort("8000/tcp"),
			wait.ForExec([]string{"sh", "-c", `curl -s -X POST http://localhost:8000 -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","method":"getHealth","id":1}' | grep -q '"result"'`}).
				WithStartupTimeout(RPCHealthTimeout).
				WithPollInterval(2*time.Second).
				WithExitCodeMatcher(func(exitCode int) bool { return exitCode == 0 }),
		),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: containerRequest,
		Reuse:            true,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating RPC container: %w", err)
	}

	return &TestContainer{Container: container, MappedPortStr: "8000"}, nil
}

// freighterContainerRequest is the backend as every integration test runs
// it: the shared instance and any test-owned one start from here.
func freighterContainerRequest(name string, imageName string, testNetwork *testcontainers.DockerNetwork) testcontainers.ContainerRequest {
	return testcontainers.ContainerRequest{
		Name:  name,
		Image: imageName,
		Labels: map[string]string{
			"org.testcontainers.session-id": "freighter-integration-tests",
		},
		Cmd: []string{"./freighter-backend", "serve"},
		ExposedPorts: []string{
			fmt.Sprintf("%s/tcp", FreighterContainerPort),
			fmt.Sprintf("%s/tcp", FreighterMetricsPort),
		},
		Env: map[string]string{
			"FREIGHTER_BACKEND_HOST": FreighterContainerHost,
			"FREIGHTER_BACKEND_PORT": FreighterContainerPort,
			"METRICS_HOST":           FreighterMetricsHost,
			"METRICS_PORT":           FreighterMetricsPort,
			"REDIS_HOST":             RedisContainerName,
			"REDIS_PORT":             RedisContainerPort,
			"DATABASE_URL":           AppDatabaseURL,
			"PUBNET_RPC_URL":         "http://stellar-rpc:8000",
			"TESTNET_RPC_URL":        "http://horizon-testnet.stellar.org",
			"FUTURENET_RPC_URL":      "http://horizon-futurenet.stellar.org",
			// Token-prices endpoint isn't exercised by integration tests;
			// the server still requires a non-empty key at startup.
			"STELLAR_EXPERT_API_KEY": "integration-test-placeholder",
		},
		Networks:   []string{testNetwork.Name},
		WaitingFor: wait.ForHTTP("/api/v1/ping"),
	}
}

// StartFreighterContainer starts another backend from the built image for a
// test that needs its own environment, files in place before boot, or a
// boot that is expected to fail. The caller terminates it.
func (s *SharedContainers) StartFreighterContainer(ctx context.Context, name string, env map[string]string, files []testcontainers.ContainerFile, waitFor wait.Strategy) (*FreighterBackendContainer, error) {
	containerRequest := freighterContainerRequest(name, s.freighterBackendImage, s.TestNetwork)
	maps.Copy(containerRequest.Env, env)
	containerRequest.Files = files
	containerRequest.WaitingFor = waitFor
	// A container expected to exit never maps its ports, and the start hook
	// fails on that before the wait strategy runs.
	if _, exits := waitFor.(*wait.ExitStrategy); exits {
		containerRequest.ExposedPorts = nil
	}
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: containerRequest,
		Started:          true,
	})
	if err != nil {
		if container != nil {
			_ = container.Terminate(ctx)
		}
		return nil, fmt.Errorf("creating freighter container %s: %w", name, err)
	}
	return &FreighterBackendContainer{TestContainer: &TestContainer{Container: container, MappedPortStr: FreighterContainerPort}}, nil
}

// createFreighterContainer starts the shared Freighter container, reused across suites.
func createFreighterContainer(ctx context.Context, name string, imageName string, testNetwork *testcontainers.DockerNetwork) (*FreighterBackendContainer, error) {
	containerRequest := freighterContainerRequest(name, imageName, testNetwork)

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: containerRequest,
		Reuse:            true,
		Started:          true,
	})
	if err != nil {
		return nil, fmt.Errorf("creating freighter container: %w", err)
	}

	return &FreighterBackendContainer{
		TestContainer: &TestContainer{
			Container:     container,
			MappedPortStr: FreighterContainerPort,
		},
	}, nil
}
