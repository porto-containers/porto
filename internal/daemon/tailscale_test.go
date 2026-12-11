package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/store"
	"github.com/porto-containers/porto/internal/tailscale"
)

func newTailscaleTestServer(t *testing.T) (*Server, *[]string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "porto.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	id, err := st.UpsertProject(ctx, app.Project{Name: "web", Path: t.TempDir(), Strategy: "node", Command: "npm start"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRuntime(ctx, id, "running", 0, 3000); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertProject(ctx, app.Project{Name: "idle", Path: t.TempDir(), Strategy: "node", Command: "npm start"}); err != nil {
		t.Fatal(err)
	}
	var calls []string
	runner := func(_ context.Context, args ...string) ([]byte, error) {
		call := strings.Join(args, " ")
		calls = append(calls, call)
		switch call {
		case "status --json":
			return []byte(`{"BackendState":"Running","Self":{"DNSName":"devbox.example-tailnet.ts.net."}}`), nil
		case "serve status --json":
			return []byte(`{"Web":{"devbox.example-tailnet.ts.net:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}}}`), nil
		}
		return nil, nil
	}
	return &Server{store: st, tailscale: tailscale.NewWithRunner(runner)}, &calls
}

func serveTailscale(server *Server, method, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	server.tailscaleRoutes(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
	return response
}

func TestTailscaleStatusLabelsProjects(t *testing.T) {
	server, _ := newTailscaleTestServer(t)
	response := serveTailscale(server, http.MethodGet, "/api/integrations/tailscale", "")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var status tailscale.Status
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Exposures) != 1 || status.Exposures[0].Project != "web" {
		t.Fatalf("unexpected exposures %+v", status.Exposures)
	}
}

func TestTailscaleExposeAndUnexposeProject(t *testing.T) {
	server, calls := newTailscaleTestServer(t)
	response := serveTailscale(server, http.MethodPost, "/api/integrations/tailscale/expose", `{"project":"web","httpsPort":8443}`)
	if response.Code != http.StatusOK {
		t.Fatalf("expose = %d: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(strings.Join(*calls, "|"), "serve --bg --yes --https=8443 http://127.0.0.1:3000") {
		t.Fatalf("expose did not call tailscale serve: %q", *calls)
	}

	response = serveTailscale(server, http.MethodPost, "/api/integrations/tailscale/unexpose", `{"project":"web"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpose = %d: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(strings.Join(*calls, "|"), "serve --yes --https=443 off") {
		t.Fatalf("unexpose did not call tailscale serve off: %q", *calls)
	}
}

func TestTailscaleExposeRejectsInvalidRequests(t *testing.T) {
	server, _ := newTailscaleTestServer(t)
	for _, test := range []struct {
		path, body string
		code       int
	}{
		{"/api/integrations/tailscale/expose", `{}`, http.StatusBadRequest},
		{"/api/integrations/tailscale/expose", `{"project":"web","port":3000}`, http.StatusBadRequest},
		{"/api/integrations/tailscale/expose", `{"project":"web","unknown":true}`, http.StatusBadRequest},
		{"/api/integrations/tailscale/expose", `{"project":"missing"}`, http.StatusNotFound},
		{"/api/integrations/tailscale/expose", `{"project":"idle"}`, http.StatusConflict},
		{"/api/integrations/tailscale/unexpose", `{"project":"web","httpsPort":443}`, http.StatusBadRequest},
		{"/api/integrations/tailscale/unexpose", `{"httpsPort":9999}`, http.StatusBadGateway},
	} {
		response := serveTailscale(server, http.MethodPost, test.path, test.body)
		if response.Code != test.code {
			t.Fatalf("%s %s = %d, want %d: %s", test.path, test.body, response.Code, test.code, response.Body.String())
		}
	}
}
