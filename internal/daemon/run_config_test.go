package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/app"
)

func TestRunConfigAPIUpdatesShowsAndResets(t *testing.T) {
	st, project := testProject(t, app.Project{Name: "engine", Path: t.TempDir(), Strategy: "make", Command: "make"})
	server := New(st, nil)
	mux := http.NewServeMux()
	server.routes(mux)
	call := func(method, body string) (int, runConfigResponse) {
		t.Helper()
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(method, "/api/projects/engine/run-config", strings.NewReader(body)))
		var value runConfigResponse
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
				t.Fatal(err)
			}
		}
		return response.Code, value
	}

	want := runConfigResponse{Project: "engine", DetectedCommand: "make", RunCommand: "./server", ReadinessPath: "/health"}
	if code, got := call(http.MethodPost, `{"command":"./server","readinessPath":"/health"}`); code != http.StatusOK || got != want {
		t.Fatalf("update = %d %+v", code, got)
	}
	// A rescan refreshes detection without discarding the override.
	if _, err := st.UpsertProject(context.Background(), app.Project{Name: "engine", Path: project.Path, Strategy: "make", Command: "make"}); err != nil {
		t.Fatal(err)
	}
	if code, got := call(http.MethodGet, ""); code != http.StatusOK || got != want {
		t.Fatalf("show = %d %+v", code, got)
	}
	for _, body := range []string{`{"command":"a\nb"}`, `{"unknown":true}`, `{`} {
		if code, _ := call(http.MethodPost, body); code != http.StatusBadRequest {
			t.Fatalf("body %s = %d, want 400", body, code)
		}
	}
	if code, got := call(http.MethodPost, `{"command":"","readinessPath":""}`); code != http.StatusOK || got.RunCommand != "" || got.ReadinessPath != "/" {
		t.Fatalf("reset = %d %+v", code, got)
	}
}

func TestRunConfigLaunchesOverrideAndChecksReadinessPath(t *testing.T) {
	skipWindowsShellHelper(t)
	t.Setenv("PORTO_RUN_CONFIG_HELPER", "1")
	st, project := testProject(t, app.Project{Name: "engine", Path: t.TempDir(), Strategy: "custom", Command: "exit 9"})
	command := fmt.Sprintf("%q -test.run=TestRunConfigHelperProcess", os.Args[0])
	if err := st.SetRunConfig(context.Background(), project.ID, command, ""); err != nil {
		t.Fatal(err)
	}
	server := New(st, nil)
	server.readinessDelay = 10 * time.Millisecond
	start := func() {
		t.Helper()
		if _, err := server.startProject(context.Background(), project.Name, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = server.stopProject(context.Background(), project.Name, true) })
	}

	start()
	deadline := time.Now().Add(5 * time.Second)
	for hinted := false; !hinted; {
		lines, err := st.Logs(context.Background(), project.ID, 50)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			hinted = hinted || strings.Contains(line.Line, "returned HTTP 404")
		}
		if !hinted && time.Now().After(deadline) {
			t.Fatal("missing readiness hint for HTTP 404")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, err := st.GetProjectByID(context.Background(), project.ID); err != nil || got.Status != "starting" {
		t.Fatalf("status = %q, %v; want starting", got.Status, err)
	}
	if _, err := server.stopProject(context.Background(), project.Name, false); err != nil {
		t.Fatal(err)
	}

	if err := st.SetRunConfig(context.Background(), project.ID, command, "/v1/models"); err != nil {
		t.Fatal(err)
	}
	start()
	waitForProjectStatus(t, st, project.ID, "running")
}

func TestRunConfigHelperProcess(t *testing.T) {
	if os.Getenv("PORTO_RUN_CONFIG_HELPER") != "1" {
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("PORT"))
	if err != nil {
		os.Exit(14)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	_ = http.Serve(listener, mux)
	os.Exit(0)
}
