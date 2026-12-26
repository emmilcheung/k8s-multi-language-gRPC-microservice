package test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gqlhandler "github.com/99designs/gqlgen/graphql/handler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	gqlgraph "github.com/acme/attendance-service/internal/graphql"
)

// The router version the Helm chart and docker-compose deploy.
const routerImage = "ghcr.io/apollographql/router:v2.1.1"

// startHelmRouter serves the resolver behind an Apollo Router running the
// configuration and supergraph the Helm chart ships, which redact subgraph
// error messages. The compose configuration does not, so it cannot show what a
// deployed scanner receives. It returns the router's GraphQL URL.
func startHelmRouter(ctx context.Context, t *testing.T, resolver *gqlgraph.Resolver) string {
	t.Helper()

	server := gqlhandler.NewDefaultServer(gqlgraph.NewExecutableSchema(gqlgraph.Config{Resolvers: resolver}))
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "0.0.0.0:0")
	require.NoError(t, err)
	subgraph := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			server.ServeHTTP(w, r.WithContext(gqlgraph.WithHTTPRequest(r.Context(), r)))
		}),
	}
	go func() { _ = subgraph.Serve(listener) }()
	t.Cleanup(func() { _ = subgraph.Close() })
	port := listener.Addr().(*net.TCPAddr).Port

	chart := filepath.Join("..", "..", "..", "infra", "helm", "charts", "apollo-router", "files")
	config, err := os.ReadFile(filepath.Join(chart, "router.yaml"))
	require.NoError(t, err)
	// The chart appends the same key to point a subgraph somewhere else.
	config = append(config, []byte("\noverride_subgraph_url:\n  attendance: http://"+
		testcontainers.HostInternal+":"+strconv.Itoa(port)+"/graphql\n")...)
	overridden := filepath.Join(t.TempDir(), "router.yaml")
	require.NoError(t, os.WriteFile(overridden, config, 0o644))

	router, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: routerImage,
			Cmd:   []string{"--config", "/tmp/router.yaml", "--supergraph", "/tmp/supergraph.graphql"},
			Files: []testcontainers.ContainerFile{
				{HostFilePath: overridden, ContainerFilePath: "/tmp/router.yaml", FileMode: 0o644},
				{HostFilePath: filepath.Join(chart, "supergraph.graphql"), ContainerFilePath: "/tmp/supergraph.graphql", FileMode: 0o644},
			},
			ExposedPorts:    []string{"4001/tcp", "8088/tcp"},
			HostAccessPorts: []int{port},
			WaitingFor:      wait.ForHTTP("/health").WithPort("8088/tcp").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, router)
	require.NoError(t, err)

	endpoint, err := router.PortEndpoint(ctx, "4001/tcp", "http")
	require.NoError(t, err)
	address, err := url.JoinPath(endpoint, "graphql")
	require.NoError(t, err)
	return address
}

// askRouter sends one mutation through the router as the given caller and
// returns the response body.
func askRouter(ctx context.Context, t *testing.T, address, userID, account, query string, input map[string]string) (answer routerAnswer) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"input": input}})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(string(body)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-Id", userID)
	req.Header.Set("X-Organizer-Account", account)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &answer), string(raw))
	return answer
}

type routerAnswer struct {
	Data map[string]*struct {
		Outcome string `json:"outcome"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// outcome returns the outcome the named mutation answered, requiring that it
// answered with data and no error.
func (a routerAnswer) outcome(t *testing.T, field string) string {
	t.Helper()
	assert.Empty(t, a.Errors)
	require.NotNil(t, a.Data[field])
	return a.Data[field].Outcome
}
