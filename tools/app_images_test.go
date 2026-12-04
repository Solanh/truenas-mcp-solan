package tools

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/truenas/truenas-mcp/tasks"
	"github.com/truenas/truenas-mcp/truenas"
)

type mockRPCHandler func(method string, params []json.RawMessage) (interface{}, *truenas.APIError)

func newMockTrueNASClient(t *testing.T, apiKey string, handler mockRPCHandler) *truenas.Client {
	t.Helper()

	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		var connectReq truenas.ConnectRequest
		if err := conn.ReadJSON(&connectReq); err != nil {
			return
		}
		if err := conn.WriteJSON(truenas.ConnectResponse{Msg: "connected", Session: "test-session"}); err != nil {
			return
		}

		for {
			var req struct {
				ID     string            `json:"id"`
				Msg    string            `json:"msg"`
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			if req.Method == "auth.login_with_api_key" {
				_ = conn.WriteJSON(map[string]interface{}{
					"id":     req.ID,
					"msg":    "result",
					"result": true,
				})
				continue
			}

			res, apiErr := handler(req.Method, req.Params)
			resp := map[string]interface{}{
				"id":  req.ID,
				"msg": "result",
			}
			if apiErr != nil {
				resp["msg"] = "failed"
				resp["error"] = apiErr
			} else {
				resp["result"] = res
			}
			if err := conn.WriteJSON(resp); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	wsURL := "wss" + strings.TrimPrefix(server.URL, "https")
	client, err := truenas.NewClient(wsURL, apiKey, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestGetAppImageDetailsRegistered(t *testing.T) {
	client, err := truenas.NewClient("truenas.local", "api-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry(client, tasks.NewManager(client, tasks.PollerConfig{}))
	var found bool
	for _, tool := range registry.ListTools() {
		if tool.Name == "get_app_image_details" {
			found = true
			required, _ := tool.InputSchema["required"].([]string)
			if len(required) != 1 || required[0] != "app_name" {
				t.Fatalf("unexpected required fields: %#v", tool.InputSchema["required"])
			}
		}
	}
	if !found {
		t.Fatal("get_app_image_details was not registered")
	}
}

func TestGetAppImageDetailsRequiresAppName(t *testing.T) {
	client, err := truenas.NewClient("truenas.local", "api-key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleGetAppImageDetails(client, map[string]interface{}{}); err == nil {
		t.Fatal("expected error when app_name is missing")
	}
	if _, err := handleGetAppImageDetails(client, map[string]interface{}{"app_name": "   "}); err == nil {
		t.Fatal("expected error when app_name is blank")
	}
}

func TestGetAppImageDetailsRunnerhubScenario(t *testing.T) {
	const testAPIKey = "test-truenas-api-key"
	client := newMockTrueNASClient(t, testAPIKey, func(method string, params []json.RawMessage) (interface{}, *truenas.APIError) {
		switch method {
		case "app.query":
			return []map[string]interface{}{
				{
					"name":                    "runnerhub",
					"state":                   "RUNNING",
					"custom_app":              true,
					"version":                 "1.0.0",
					"human_version":           "1.0.0_custom",
					"image_updates_available": false,
					"config": map[string]interface{}{
						"secrets": map[string]interface{}{"gh_secret": "super-secret-value"},
						"services": map[string]interface{}{
							"control": map[string]interface{}{
								"image": "ghcr.io/eutelic/runnerhub-control:latest",
								"environment": map[string]interface{}{
									"GITHUB_TOKEN": "ghp_should_never_appear",
								},
							},
							"agent": map[string]interface{}{
								"image": "ghcr.io/eutelic/runnerhub-agent:v2@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
							},
						},
					},
					"active_workloads": map[string]interface{}{
						"container_details": []map[string]interface{}{
							{
								"id":           "cid-control",
								"service_name": "control",
								"image":        "ghcr.io/eutelic/runnerhub-control:latest",
								"state":        "running",
							},
							{
								"id":           "cid-agent",
								"service_name": "agent",
								"image":        "ghcr.io/eutelic/runnerhub-agent:v2@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
								"state":        "running",
							},
						},
					},
				},
			}, nil
		case "app.image.query":
			return []map[string]interface{}{
				{
					"id":               "sha256:control-latest",
					"repo_tags":        []string{"ghcr.io/eutelic/runnerhub-control:latest"},
					"repo_digests":     []string{"ghcr.io/eutelic/runnerhub-control@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
					"created":          "2026-12-02T16:24:24Z",
					"size":             123456,
					"dangling":         false,
					"update_available": false,
				},
				{
					"id":               "sha256:control-older",
					"repo_tags":        []string{},
					"repo_digests":     []string{"ghcr.io/eutelic/runnerhub-control@sha256:0000000000000000000000000000000000000000000000000000000000000000"},
					"created":          "2026-12-01T10:00:00Z",
					"size":             120000,
					"dangling":         false,
					"update_available": false,
				},
				{
					"id":               "sha256:agent-pinned",
					"repo_tags":        []string{"ghcr.io/eutelic/runnerhub-agent:v2"},
					"repo_digests":     []string{"ghcr.io/eutelic/runnerhub-agent@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
					"created":          "2026-12-03T01:00:00Z",
					"size":             654321,
					"dangling":         false,
					"update_available": false,
				},
			}, nil
		default:
			return nil, &truenas.APIError{Code: 404, Message: "unexpected method: " + method}
		}
	})

	out, err := handleGetAppImageDetails(client, map[string]interface{}{"app_name": "runnerhub"})
	if err != nil {
		t.Fatalf("handleGetAppImageDetails() error = %v", err)
	}
	if strings.Contains(out, "super-secret-value") || strings.Contains(out, "ghp_should_never_appear") || strings.Contains(out, testAPIKey) {
		t.Fatalf("output leaked sensitive values: %s", out)
	}

	var parsed struct {
		AppName               string                    `json:"app_name"`
		AppState              string                    `json:"app_state"`
		ContainerCount        int                       `json:"container_count"`
		Containers            []appContainerImageDetail `json:"containers"`
		MiddlewareMethodsUsed []string                  `json:"middleware_methods_used"`
		Limitations           []string                  `json:"limitations"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("failed to parse output JSON: %v\n%s", err, out)
	}
	if parsed.AppName != "runnerhub" || parsed.ContainerCount != 2 {
		t.Fatalf("unexpected top-level result: %+v", parsed)
	}

	// Sorted alphabetically: agent, control
	agent := parsed.Containers[0]
	if agent.ServiceName != "agent" || agent.ImageID != "sha256:agent-pinned" || agent.ImageMatchMethod != "digest" {
		t.Fatalf("unexpected agent detail: %+v", agent)
	}
	if len(agent.RepoDigests) != 1 || agent.ImageCreated != "2026-12-03T01:00:00Z" {
		t.Fatalf("missing agent repo digests or created time: %+v", agent)
	}

	control := parsed.Containers[1]
	if control.ServiceName != "control" || control.ImageID != "sha256:control-latest" || control.ImageMatchMethod != "tag" {
		t.Fatalf("unexpected control detail: %+v", control)
	}
	if !control.MultipleLocalImagesForRepo {
		t.Fatalf("expected MultipleLocalImagesForRepo=true for control: %+v", control)
	}
	if control.UnavailableFields["oci_labels"] == "" || control.UnavailableFields["container_started_at"] == "" {
		t.Fatalf("expected unavailable_fields explanations for oci_labels and container_started_at: %+v", control.UnavailableFields)
	}
	if len(parsed.Limitations) == 0 {
		t.Fatal("expected top-level limitations to be populated")
	}
}

func TestGetAppImageDetailsWithExposedOCILabelsAndRedaction(t *testing.T) {
	const testAPIKey = "truenas-secret-api-key"
	client := newMockTrueNASClient(t, testAPIKey, func(method string, params []json.RawMessage) (interface{}, *truenas.APIError) {
		switch method {
		case "app.query":
			return []map[string]interface{}{
				{
					"name":       "web",
					"state":      "RUNNING",
					"custom_app": false,
					"active_workloads": map[string]interface{}{
						"container_details": []map[string]interface{}{
							{
								"id":           "cid-web",
								"service_name": "web",
								"image":        "nginx:1.27",
								"state":        "running",
								"started_at":   "2026-12-03T10:15:00Z",
							},
						},
					},
				},
			}, nil
		case "app.image.query":
			return []map[string]interface{}{
				{
					"id":           "sha256:nginx127",
					"repo_tags":    []string{"docker.io/library/nginx:1.27"},
					"repo_digests": []string{"docker.io/library/nginx@sha256:cccc"},
					"created":      "2026-11-30T00:00:00Z",
					"labels": map[string]interface{}{
						"org.opencontainers.image.revision": "deadbeef1234",
						"org.opencontainers.image.source":   "https://github.com/example/web",
						"org.opencontainers.image.version":  "1.27.0 token=ghp_secretlabelvalue",
						"api_token":                         "do-not-expose",
					},
				},
			}, nil
		default:
			return nil, &truenas.APIError{Code: 404, Message: "unexpected method: " + method}
		}
	})

	out, err := handleGetAppImageDetails(client, map[string]interface{}{"app_name": "web"})
	if err != nil {
		t.Fatalf("handleGetAppImageDetails() error = %v", err)
	}
	if strings.Contains(out, "ghp_secretlabelvalue") || strings.Contains(out, "do-not-expose") {
		t.Fatalf("secret leaked in OCI labels output: %s", out)
	}

	var parsed struct {
		Containers []appContainerImageDetail `json:"containers"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatal(err)
	}
	web := parsed.Containers[0]
	if web.ImageID != "sha256:nginx127" || web.ContainerStartedAt != "2026-12-03T10:15:00Z" {
		t.Fatalf("unexpected web detail: %+v", web)
	}
	if web.OCILabels["org.opencontainers.image.revision"] != "deadbeef1234" ||
		web.OCILabels["org.opencontainers.image.source"] != "https://github.com/example/web" {
		t.Fatalf("unexpected OCI labels: %+v", web.OCILabels)
	}
	if !strings.Contains(web.OCILabels["org.opencontainers.image.version"], "[REDACTED]") {
		t.Fatalf("expected sanitized token in version label: %q", web.OCILabels["org.opencontainers.image.version"])
	}
}

func TestGetAppImageDetailsStoppedCustomAppAndImageQueryError(t *testing.T) {
	client := newMockTrueNASClient(t, "key", func(method string, params []json.RawMessage) (interface{}, *truenas.APIError) {
		switch method {
		case "app.query":
			return []map[string]interface{}{
				{
					"name":       "stopped-app",
					"state":      "STOPPED",
					"custom_app": true,
					"config": map[string]interface{}{
						"services": map[string]interface{}{
							"worker": map[string]interface{}{
								"image": "localhost:5000/worker",
							},
						},
					},
					"active_workloads": map[string]interface{}{
						"container_details": []interface{}{},
					},
				},
			}, nil
		case "app.image.query":
			return nil, &truenas.APIError{Code: 500, Message: "docker daemon unavailable"}
		default:
			return nil, &truenas.APIError{Code: 404, Message: "unexpected method: " + method}
		}
	})

	out, err := handleGetAppImageDetails(client, map[string]interface{}{"app_name": "stopped-app"})
	if err != nil {
		t.Fatalf("expected graceful output on image query failure, got error: %v", err)
	}
	var parsed struct {
		ContainerCount int                       `json:"container_count"`
		Containers     []appContainerImageDetail `json:"containers"`
		Limitations    []string                  `json:"limitations"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.ContainerCount != 1 {
		t.Fatalf("expected 1 configured service entry, got %d", parsed.ContainerCount)
	}
	worker := parsed.Containers[0]
	if worker.ServiceName != "worker" || worker.ContainerState != "stopped" || worker.ConfiguredImage != "localhost:5000/worker" {
		t.Fatalf("unexpected stopped worker detail: %+v", worker)
	}
	if !strings.Contains(worker.UnavailableFields["image_id"], "docker daemon unavailable") {
		t.Fatalf("expected image query error in unavailable_fields: %+v", worker.UnavailableFields)
	}
}

func TestGetAppImageDetailsFallbackToContainerIDsAndNotFound(t *testing.T) {
	client := newMockTrueNASClient(t, "key", func(method string, params []json.RawMessage) (interface{}, *truenas.APIError) {
		switch method {
		case "app.query":
			var filters [][]string
			_ = json.Unmarshal(params[0], &filters)
			if len(filters) > 0 && len(filters[0]) == 3 && filters[0][2] == "missing" {
				return []interface{}{}, nil
			}
			return []map[string]interface{}{
				{
					"name":       "fallback-app",
					"state":      "RUNNING",
					"custom_app": false,
					"active_workloads": map[string]interface{}{
						"container_details": []interface{}{},
					},
				},
			}, nil
		case "app.container_ids":
			return map[string]interface{}{
				"cid-1": map[string]interface{}{
					"id":           "cid-1",
					"service_name": "app",
					"image":        "redis:7",
					"state":        "running",
				},
			}, nil
		case "app.image.query":
			return []map[string]interface{}{
				{
					"id":           "sha256:redis7",
					"repo_tags":    []string{"redis:7"},
					"repo_digests": []string{"redis@sha256:dddd"},
					"created":      "2026-12-01T00:00:00Z",
				},
			}, nil
		default:
			return nil, &truenas.APIError{Code: 404, Message: "unexpected method: " + method}
		}
	})

	if _, err := handleGetAppImageDetails(client, map[string]interface{}{"app_name": "missing"}); err == nil {
		t.Fatal("expected error for missing app")
	}

	out, err := handleGetAppImageDetails(client, map[string]interface{}{"app_name": "fallback-app"})
	if err != nil {
		t.Fatalf("handleGetAppImageDetails() fallback error = %v", err)
	}
	var parsed struct {
		Containers            []appContainerImageDetail `json:"containers"`
		MiddlewareMethodsUsed []string                  `json:"middleware_methods_used"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Containers) != 1 || parsed.Containers[0].ImageID != "sha256:redis7" {
		t.Fatalf("unexpected fallback containers: %+v", parsed.Containers)
	}
	if len(parsed.MiddlewareMethodsUsed) != 3 || parsed.MiddlewareMethodsUsed[1] != "app.container_ids" {
		t.Fatalf("expected app.container_ids in middleware_methods_used: %+v", parsed.MiddlewareMethodsUsed)
	}
}

func TestParseImageRefNormalization(t *testing.T) {
	cases := []struct {
		input string
		repo  string
		tag   string
		dig   string
		canon string
	}{
		{"nginx", "docker.io/library/nginx", "latest", "", "docker.io/library/nginx:latest"},
		{"nginx:1.27", "docker.io/library/nginx", "1.27", "", "docker.io/library/nginx:1.27"},
		{"docker.io/nginx:1.27", "docker.io/library/nginx", "1.27", "", "docker.io/library/nginx:1.27"},
		{"registry-1.docker.io/library/redis:7", "docker.io/library/redis", "7", "", "docker.io/library/redis:7"},
		{"localhost:5000/my-app", "localhost:5000/my-app", "latest", "", "localhost:5000/my-app:latest"},
		{"ghcr.io/actions/actions-runner:2.337.0@sha256:abc123", "ghcr.io/actions/actions-runner", "2.337.0", "sha256:abc123", "ghcr.io/actions/actions-runner:2.337.0"},
	}
	for _, tc := range cases {
		got := parseImageRef(tc.input)
		if got.repo != tc.repo || got.tag != tc.tag || got.digest != tc.dig || got.canonicalTag != tc.canon {
			t.Errorf("parseImageRef(%q) = %+v; want repo=%q tag=%q digest=%q canon=%q",
				tc.input, got, tc.repo, tc.tag, tc.dig, tc.canon)
		}
	}
}
