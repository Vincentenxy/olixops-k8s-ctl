package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"olixops-k8s-ctl/internal/application"
	"olixops-k8s-ctl/internal/application/shell"
	"olixops-k8s-ctl/internal/domain"
	"olixops-k8s-ctl/internal/infrastructure/config"
	"olixops-k8s-ctl/internal/interfaces/router"
)

func TestPodDownloadAbortsIncompleteHTTPResponse(t *testing.T) {
	for _, tc := range []struct {
		name                string
		stdout              string
		missingConfirmation bool
		err                 error
	}{
		{name: "short", stdout: "size 5\nabc"},
		{name: "long", stdout: "size 3\nabcde"},
		{name: "EOF without confirmation", stdout: "size 3\nabc", missingConfirmation: true},
		{name: "exec failed with all bytes", stdout: "size 3\nabc", err: errors.New("exit status 1")},
		{name: "exec failed with empty file", stdout: "size 0\n", err: errors.New("exit status 1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, token, _ := podDownloadServer(t, downloadStreamFunc(func(_ context.Context, _ []string, out, stderr io.Writer) error {
				if _, err := io.WriteString(out, tc.stdout); err != nil {
					return err
				}
				if !tc.missingConfirmation {
					if err := confirmPodDownload(stderr); err != nil {
						return err
					}
				}
				return tc.err
			}))
			ticket := prepareDownload(t, server.URL, token, "/logs/fixture")
			res, body, err := postDownload(t, server.URL, ticket, token)
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.Equal(t, "application/octet-stream", res.Header.Get("Content-Type"))
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.LessOrEqual(t, len(body), 3)
		})
	}
}

func podDownloadCommandPath(argv []string) (string, bool) {
	if len(argv) == 5 && argv[0] == "/bin/sh" && argv[1] == "-c" && argv[3] == "k8s-ctl-download" {
		return argv[4], true
	}
	return "", false
}

func writePodDownloadSize(out io.Writer, size int) error {
	_, err := fmt.Fprintf(out, "size %d\n", size)
	return err
}

func confirmPodDownload(stderr io.Writer) error {
	_, err := io.WriteString(stderr, "k8s-ctl-download-complete\n")
	return err
}

type downloadStreamFunc func(context.Context, []string, io.Writer, io.Writer) error

func (f downloadStreamFunc) Stream(ctx context.Context, _, _, _ string, argv []string, _ bool, _ io.Reader, stdout, stderr io.Writer) error {
	return f(ctx, argv, stdout, stderr)
}

func podDownloadServer(t *testing.T, stream domain.PodStreamBackend) (*httptest.Server, string, string) {
	t.Helper()
	f := newAuthFixture(t)
	kubeAPI := operatorPodAPI(t)
	t.Cleanup(kubeAPI.Close)
	f.cfg.Kubernetes = config.KubernetesConfig{WriteEnabled: true, InCluster: true}
	f.cfg.PodExec.Enabled = true
	f.cfg.Shell.Enabled = true
	f.cfg.MCP.WriteEnabled = true
	manager := shell.NewManager(time.Minute, time.Minute, 4, 2)
	t.Cleanup(manager.Close)
	service := application.NewClusterService(operatorClient(t, f.cfg.Kubernetes, kubeAPI.URL), nil, f.cfg.Kubernetes,
		application.WithShell(true, false, nil), application.WithTerminals(stream, manager))
	engine, err := router.NewWithAuth(f.cfg, service, nil, f.service)
	require.NoError(t, err)
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	return server, f.jwt(t, nil, nil), f.jwt(t, func(c jwt.MapClaims) { c["staffuserid"] = "bob" }, nil)
}

func prepareDownload(t *testing.T, baseURL, token, path string) domain.DownloadOutput {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := sdk.NewClient(&sdk.Implementation{Name: "download-test"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint: baseURL + "/api/v1/mcp", HTTPClient: &http.Client{Transport: bearerTransport{token}},
	}, nil)
	require.NoError(t, err)
	defer session.Close()
	res, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "download_pod_file",
		Arguments: domain.DownloadInput{
			TerminalTarget: domain.TerminalTarget{Namespace: "demo", Pod: "app", Container: "app"},
			Path:           path,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError, "%v", res.Content)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var ticket domain.DownloadOutput
	require.NoError(t, json.Unmarshal(raw, &ticket))
	require.Equal(t, application.DownloadRoute, ticket.DownloadURL)
	require.Equal(t, http.MethodPost, ticket.Method)
	require.Equal(t, "uid-1", ticket.PodUID)
	require.NotEmpty(t, ticket.DownloadID)
	return ticket
}

func postDownload(t *testing.T, baseURL string, ticket domain.DownloadOutput, token string) (*http.Response, []byte, error) {
	t.Helper()
	body := fmt.Sprintf(`{"downloadId":%q}`, ticket.DownloadID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, ticket.Method, baseURL+ticket.DownloadURL, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", "test-download-trace")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, "test-download-trace", res.Header.Get("X-Request-Id"))
	data, err := io.ReadAll(res.Body)
	return res, data, err
}
