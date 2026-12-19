package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/sqnsl"
	"github.com/porto-containers/porto/internal/store"
)

func databaseServer(t *testing.T, change func(*app.Settings)) (*Server, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "porto.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	settings, err := st.Settings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	change(&settings)
	if err := st.SetSettings(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	server := New(st, nil)
	mux := http.NewServeMux()
	server.routes(mux)
	return server, func(method, path, body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		return response
	}
}

func TestDatabaseRoutesRequireTheirIntegration(t *testing.T) {
	_, call := databaseServer(t, func(settings *app.Settings) {
		settings.KubernetesEnabled, settings.SQLNotSoLiteEnabled = false, false
	})
	for _, path := range []string{"/api/databases/postgres?context=porto-dev", "/api/databases/sqlite"} {
		if response := call(http.MethodGet, path, ""); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "disabled") {
			t.Errorf("%s = %d: %s", path, response.Code, response.Body)
		}
	}
}

func TestDatabaseDeletionRequiresConfirmation(t *testing.T) {
	_, call := databaseServer(t, func(settings *app.Settings) {
		settings.KubernetesEnabled, settings.SQLNotSoLiteEnabled = true, true
	})
	for _, path := range []string{
		"/api/databases/sqlite/notes", "/api/databases/sqlite/notes?confirm=other",
		"/api/databases/postgres/clusters/shop/orders?context=porto-dev", "/api/databases/postgres/clusters/shop/orders?context=porto-dev&confirm=shop",
		"/api/databases/postgres/clusters/shop/orders?context=porto-dev&eraseData=true",
		"/api/databases/postgres/retained/shop/orders?context=porto-dev", "/api/databases/postgres/retained/shop/orders?context=porto-dev&confirm=shop",
	} {
		if response := call(http.MethodDelete, path, ""); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "confirm") {
			t.Errorf("%s = %d: %s", path, response.Code, response.Body)
		}
	}
}

func TestSQLiteRoutesUseConfiguredDaemon(t *testing.T) {
	deleted := ""
	external := http.NewServeMux()
	reply := func(value any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(value) }
	}
	external.HandleFunc("GET /api/auth", reply(map[string]bool{"required": false}))
	external.HandleFunc("GET /api/health", reply(map[string]string{"status": "ok", "version": "0.1.1"}))
	external.HandleFunc("GET /api/databases", reply([]map[string]any{{"Name": "notes", "Path": "/data/notes.sqlite"}}))
	external.HandleFunc("POST /api/databases", reply(map[string]string{"Name": "notes", "Path": "/data/notes.sqlite"}))
	external.HandleFunc("GET /api/discovered", reply([]any{}))
	external.HandleFunc("DELETE /api/databases/{name}", func(w http.ResponseWriter, r *http.Request) {
		deleted = r.PathValue("name")
		reply(map[string]bool{"success": true})(w, r)
	})
	daemon := httptest.NewServer(external)
	defer daemon.Close()
	_, call := databaseServer(t, func(settings *app.Settings) {
		settings.SQLNotSoLiteEnabled, settings.SQLNotSoLiteURL = true, daemon.URL
	})

	if response := call(http.MethodPost, "/api/databases/sqlite", `{"name":"notes"}`); response.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", response.Code, response.Body)
	}
	response := call(http.MethodGet, "/api/databases/sqlite", "")
	var inventory sqnsl.Inventory
	if err := json.NewDecoder(response.Body).Decode(&inventory); err != nil || response.Code != http.StatusOK {
		t.Fatalf("list = %d, err = %v", response.Code, err)
	}
	if len(inventory.Databases) != 1 || inventory.Status.ManagedBy != sqnsl.ManagedByExternal || inventory.Status.Endpoint != daemon.URL {
		t.Fatalf("inventory = %+v", inventory)
	}
	if response := call(http.MethodPost, "/api/databases/sqlite", `{"name":"../notes"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("unsafe name = %d: %s", response.Code, response.Body)
	}
	if response := call(http.MethodDelete, "/api/databases/sqlite/notes?confirm=notes", ""); response.Code != http.StatusOK || deleted != "notes" {
		t.Fatalf("delete = %d: %s, deleted = %q", response.Code, response.Body, deleted)
	}
}

func TestSettingsValidateIntegrationLocations(t *testing.T) {
	server, _ := databaseServer(t, func(*app.Settings) {})
	for name, change := range map[string]func(*app.Settings){
		"relative binary":      func(s *app.Settings) { s.SQLNotSoLitePath = "bin/sqnsl" },
		"relative token":       func(s *app.Settings) { s.SQLNotSoLiteTokenFile = "token" },
		"relative kill switch": func(s *app.Settings) { s.KillSwitchPath = "KillSwitch.app" },
		"plain remote URL":     func(s *app.Settings) { s.SQLNotSoLiteURL = "http://db.example" },
		"URL with credentials": func(s *app.Settings) { s.SQLNotSoLiteURL = "http://user:pass@127.0.0.1:9147" },
	} {
		t.Run(name, func(t *testing.T) {
			settings, err := server.store.Settings(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			change(&settings)
			body, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			server.setSettings(response, httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(body)))
			if response.Code != http.StatusBadRequest {
				t.Fatalf("response = %d: %s", response.Code, response.Body)
			}
		})
	}
}
