package tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"olixops-k8s-ctl/internal/application"
	"olixops-k8s-ctl/internal/domain"
	"olixops-k8s-ctl/internal/interfaces/middleware"
	"olixops-k8s-ctl/internal/interfaces/operator"
	"olixops-k8s-ctl/internal/interfaces/router"
)

type workloadLogPolicy struct{}

func (workloadLogPolicy) Authorize(_ context.Context, request domain.AuthorizationRequest) error {
	if request.Action == "pod.logs" && request.Targets[0].Name == "web-denied" {
		return fmt.Errorf("internal policy details")
	}
	return nil
}

func TestWorkloadLogsHTTPAndMCP(t *testing.T) {
	const (
		pods        = "/api/v1/namespaces/demo/pods"
		deployments = "/apis/apps/v1/namespaces/demo/deployments"
		replicaSets = "/apis/apps/v1/namespaces/demo/replicasets"
		logsRoute   = "/api/v1/cluster/workloads/logs"
	)
	var holdLogs atomic.Bool
	canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case deployments + "/web":
			fmt.Fprint(w, `{"metadata":{"name":"web","uid":"web-uid"},"spec":{"selector":{"matchLabels":{"app":"web"}}}}`)
		case replicaSets:
			assert.Equal(t, "app=web", r.URL.Query().Get("labelSelector"))
			fmt.Fprint(w, `{"items":[
				{"metadata":{"uid":"old","ownerReferences":[{"kind":"Deployment","uid":"web-uid","controller":true}]}},
				{"metadata":{"uid":"new","ownerReferences":[{"kind":"Deployment","uid":"web-uid","controller":true}]}},
				{"metadata":{"uid":"unrelated","ownerReferences":[{"kind":"Deployment","uid":"other","controller":true}]}}
			]}`)
		case pods:
			assert.Equal(t, "app=web", r.URL.Query().Get("labelSelector"))
			page := r.URL.Query().Get("continue")
			if page == "" {
				fmt.Fprint(w, `{"metadata":{"continue":"next"},"items":[`+
					workloadLogPod("web-late", "new")+","+workloadLogPod("other", "unrelated")+"]}")
				return
			}
			assert.Equal(t, "next", page)
			fmt.Fprint(w, `{"items":[`+workloadLogPod("web-early", "old")+","+
				workloadLogPod("web-missing", "new")+","+workloadLogPod("web-denied", "new")+"]}")
		case pods + "/web-late", pods + "/web-early", pods + "/web-missing":
			fmt.Fprintf(w, `{"metadata":{"name":%q,"uid":%q}}`, path.Base(r.URL.Path), path.Base(r.URL.Path))
		case pods + "/web-early/log", pods + "/web-late/log", pods + "/web-missing/log":
			if holdLogs.Load() {
				<-r.Context().Done()
				close(canceled)
				return
			}
			query := r.URL.Query()
			assert.Equal(t, "app", query.Get("container"))
			full := !query.Has("tailLines")
			if full {
				assert.False(t, query.Has("limitBytes"))
				assert.False(t, query.Has("sinceSeconds"))
				assert.False(t, query.Has("follow"))
				assert.False(t, query.Has("previous"))
			} else if query.Get("tailLines") == "1000" {
				assert.Equal(t, "131073", query.Get("limitBytes"))
			} else {
				assert.Equal(t, "100", query.Get("tailLines"))
				assert.Equal(t, "32769", query.Get("limitBytes"))
			}
			if !full {
				assert.Equal(t, "600", query.Get("sinceSeconds"))
			}
			assert.Equal(t, "true", query.Get("timestamps"))
			switch r.URL.Path {
			case pods + "/web-early/log":
				fmt.Fprint(w, "2026-12-07T02:15:01.01Z early\n")
			case pods + "/web-late/log":
				fmt.Fprint(w, "2026-12-07T02:15:01Z first\n2026-12-07T02:15:02Z last\n")
				if query.Get("tailLines") == "1000" {
					fmt.Fprint(w, "2026-12-07T02:15:03Z "+strings.Repeat("x", 40<<10)+"\n")
				}
				if full {
					fmt.Fprint(w, strings.Repeat("2026-12-07T02:15:03Z available record\n", 250000))
				}
			default:
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","reason":"NotFound","message":"internal Kubernetes details","code":404}`)
			}
		default:
			t.Errorf("unexpected Kubernetes request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	f := newAuthFixture(t)
	kube := operatorClient(t, f.cfg.Kubernetes, upstream.URL)
	service := application.NewClusterService(kube, nil, f.cfg.Kubernetes, application.WithAuthorizer(workloadLogPolicy{}))
	engine, err := router.NewWithAuth(f.cfg, service, nil, f.service)
	require.NoError(t, err)
	mcpServer := httptest.NewServer(engine)
	defer mcpServer.Close()

	clusterConfig := *f.cfg
	clusterConfig.MCP.Enabled = false
	clusterRouter, err := router.NewWithAuth(&clusterConfig, service, nil, f.service)
	require.NoError(t, err)
	registry := operator.New(1, func(context.Context, operator.Input) (http.Handler, func(), error) {
		return clusterRouter, nil, nil
	})
	defer registry.Close()
	httpServer := httptest.NewServer(middleware.AuthenticateHTTP(f.service, registry))
	defer httpServer.Close()

	token := f.jwt(t, nil, nil)
	input := map[string]any{"namespace": "demo", "kind": "Deployment", "name": "web"}
	operatorPath := "/clusters/demo-cluster" + logsRoute
	status, _ := operatorRequest(t, httpServer.URL, "", "POST", operatorPath, input)
	require.Equal(t, http.StatusUnauthorized, status)
	status, _ = operatorRequest(t, httpServer.URL, token, "POST", "/api/v1/operator/clusters/configure", `{"clusterId":"demo-cluster","kubeconfig":"fixture"}`)
	require.Equal(t, http.StatusOK, status)
	for _, route := range []string{operatorPath, operatorPath + "/download"} {
		mismatched := map[string]any{
			"namespace": "demo", "kind": "Deployment", "name": "web", "expectedWorkloadUid": "old-web-uid",
		}
		for _, full := range []bool{false, true} {
			if full {
				if route == operatorPath {
					continue
				}
				mismatched["allAvailable"] = true
			}
			status, failure := operatorRequest(t, httpServer.URL, token, "POST", route, mismatched)
			require.Equal(t, http.StatusConflict, status)
			require.Contains(t, string(failure.Data), "conflict")
		}
	}

	input["expectedWorkloadUid"] = "web-uid"
	status, httpResult := operatorRequest(t, httpServer.URL, token, "POST", operatorPath, input)
	require.Equal(t, http.StatusOK, status)
	require.Zero(t, httpResult.Code)

	var result application.WorkloadLogs
	require.NoError(t, json.Unmarshal(httpResult.Data, &result))
	require.Equal(t, 4, result.MatchedPods)
	require.False(t, result.Truncated)
	require.Equal(t, []application.WorkloadLogSource{
		{Pod: "web-denied", Container: "app", Reason: "forbidden"},
		{Pod: "web-early", Container: "app"},
		{Pod: "web-late", Container: "app"},
		{Pod: "web-missing", Container: "app", Reason: "not_found"},
	}, result.Sources)
	require.Equal(t, "2026-12-07T02:15:01Z [web-late/app] first\n"+
		"2026-12-07T02:15:01.01Z [web-early/app] early\n"+
		"2026-12-07T02:15:02Z [web-late/app] last\n", result.Text)
	require.NotContains(t, string(httpResult.Data), "internal ")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "workload-log-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: mcpServer.URL + "/api/v1/mcp", HTTPClient: &http.Client{Transport: bearerTransport{token}},
	}, nil)
	require.NoError(t, err)
	defer session.Close()
	mcpResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_workload_logs", Arguments: input})
	require.NoError(t, err)
	require.False(t, mcpResult.IsError)
	data, err := json.Marshal(mcpResult.StructuredContent)
	require.NoError(t, err)
	require.JSONEq(t, string(httpResult.Data), string(data))

	input["tailLines"] = 1000
	downloadResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "download_workload_logs", Arguments: input})
	require.NoError(t, err)
	require.False(t, downloadResult.IsError)
	data, err = json.Marshal(downloadResult.StructuredContent)
	require.NoError(t, err)
	var download application.WorkloadLogDownload
	require.NoError(t, json.Unmarshal(data, &download))
	require.Equal(t, application.WorkloadLogDownloadRoute, download.DownloadURL)
	require.Equal(t, "POST", download.Method)
	require.Equal(t, "web.log", download.Name)
	require.EqualValues(t, 1000, download.Body.TailLines)
	require.EqualValues(t, 600, download.Body.SinceSeconds)

	exportPath := "/clusters/demo-cluster" + download.DownloadURL
	status, _ = operatorRequest(t, httpServer.URL, "", download.Method, exportPath, download.Body)
	require.Equal(t, http.StatusUnauthorized, status)
	status, failure := operatorRequest(t, httpServer.URL, token, download.Method, exportPath, `{"kind":"Pod"}`)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(failure.Data), "invalid_argument")
	payload, err := json.Marshal(download.Body)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(ctx, download.Method, httpServer.URL+exportPath, bytes.NewReader(payload))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "attachment; filename=web.log", response.Header.Get("Content-Disposition"))
	require.Equal(t, "text/plain; charset=utf-8", response.Header.Get("Content-Type"))
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	logfile, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, "# [web-denied/app] read failed: forbidden\n"+
		"# [web-missing/app] read failed: not_found\n\n"+result.Text+
		"2026-12-07T02:15:03Z [web-late/app] "+strings.Repeat("x", 40<<10)+"\n", string(logfile))

	delete(input, "tailLines")
	input["allAvailable"] = true
	downloadResult, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "download_workload_logs", Arguments: input})
	require.NoError(t, err)
	require.False(t, downloadResult.IsError)
	data, err = json.Marshal(downloadResult.StructuredContent)
	require.NoError(t, err)
	download = application.WorkloadLogDownload{}
	require.NoError(t, json.Unmarshal(data, &download))
	require.True(t, download.Body.AllAvailable)
	require.Zero(t, download.Body.SinceSeconds)
	require.Zero(t, download.Body.TailLines)

	badFull := `{"namespace":"demo","kind":"Deployment","name":"web","allAvailable":true,"tailLines":1000}`
	status, _ = operatorRequest(t, httpServer.URL, token, "POST", exportPath, badFull)
	require.Equal(t, http.StatusBadRequest, status)

	payload, err = json.Marshal(download.Body)
	require.NoError(t, err)
	request, err = http.NewRequestWithContext(ctx, download.Method, httpServer.URL+exportPath, bytes.NewReader(payload))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "attachment; filename=web.log", response.Header.Get("Content-Disposition"))
	fullLog, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Greater(t, len(fullLog), 8<<20)
	require.True(t, bytes.HasPrefix(fullLog, []byte("# [web-denied/app] read failed: forbidden\n\n# [web-early/app]\n2026-12-07T02:15:01.01Z early\n")))
	require.Equal(t, 250000, bytes.Count(fullLog, []byte("available record\n")))
	require.True(t, bytes.HasSuffix(fullLog, []byte("# [web-missing/app] read failed: not_found\n\n")))

	holdLogs.Store(true)
	tokenCtx, cancelDownload := context.WithCancel(ctx)
	defer cancelDownload()
	progressBody := `{"namespace":"demo","kind":"Deployment","name":"web","allAvailable":true,"includeProgress":true}`
	request, err = http.NewRequestWithContext(tokenCtx, http.MethodPost, httpServer.URL+exportPath, strings.NewReader(progressBody))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	progress, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer progress.Body.Close()
	require.Equal(t, http.StatusOK, progress.StatusCode)
	reader := bufio.NewReader(progress.Body)
	var line string
	for line != "# Reading workload logs\n" {
		line, err = reader.ReadString('\n')
		require.NoError(t, err)
	}
	cancelDownload()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("Kubernetes log request did not stop when the downloader disconnected")
	}

	for _, badRequest := range []string{
		`{"namespace":"demo","kind":"Pod","name":"web"}`,
		`{"namespace":"demo","kind":"Deployment","name":"web","tailLines":-1}`,
	} {
		status, _ = operatorRequest(t, httpServer.URL, token, "POST", operatorPath, badRequest)
		require.Equal(t, http.StatusBadRequest, status)
	}
}

func workloadLogPod(name, ownerUID string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"uid":%q,"ownerReferences":[{"kind":"ReplicaSet","uid":%q,"controller":true}]},"spec":{"containers":[{"name":"app"}]}}`, name, name, ownerUID)
}
