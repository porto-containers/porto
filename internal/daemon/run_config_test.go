package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/store"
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

	want := runConfigResponse{Project: "engine", DetectedCommand: "make", RunCommand: "./server", ReadinessPath: "/health", ReadinessBody: `{"a":1}`, StopCommand: "./stop"}
	if code, got := call(http.MethodPost, `{"command":"./server","readinessPath":"/health","readinessBody":"{\"a\":1}","stopCommand":"./stop"}`); code != http.StatusOK || got != want {
		t.Fatalf("update = %d %+v", code, got)
	}
	// A rescan refreshes detection without discarding the override.
	if _, err := st.UpsertProject(context.Background(), app.Project{Name: "engine", Path: project.Path, Strategy: "make", Command: "make"}); err != nil {
		t.Fatal(err)
	}
	if code, got := call(http.MethodGet, ""); code != http.StatusOK || got != want {
		t.Fatalf("show = %d %+v", code, got)
	}
	for _, body := range []string{`{"command":"a\nb"}`, `{"readinessBody":"{"}`, `{"unknown":true}`, `{`} {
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
	if err := st.SetRunConfig(context.Background(), project.ID, app.Project{RunCommand: command}); err != nil {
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

	if err := st.SetRunConfig(context.Background(), project.ID, app.Project{RunCommand: command, ReadinessPath: "/v1/models"}); err != nil {
		t.Fatal(err)
	}
	start()
	waitForProjectStatus(t, st, project.ID, "running")
}

func TestRunConfigPostsReadinessBodyAndRunsStopCommand(t *testing.T) {
	skipWindowsShellHelper(t)
	t.Setenv("PORTO_RUN_CONFIG_HELPER", "1")
	command := fmt.Sprintf("%q -test.run=TestRunConfigHelperProcess", os.Args[0])
	start := func(t *testing.T, config app.Project) (*Server, *store.Store, app.Project) {
		t.Helper()
		st, project := testProject(t, app.Project{Name: "engine", Path: t.TempDir(), Strategy: "custom", Command: "exit 9"})
		config.RunCommand = command
		if err := st.SetRunConfig(context.Background(), project.ID, config); err != nil {
			t.Fatal(err)
		}
		server := New(st, nil)
		server.readinessDelay = 10 * time.Millisecond
		if _, err := server.startProject(context.Background(), project.Name, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = server.stopProject(context.Background(), project.Name, true) })
		return server, st, project
	}
	stop := func(t *testing.T, server *Server, st *store.Store, project app.Project) string {
		t.Helper()
		stopped, err := server.stopProject(context.Background(), project.Name, false)
		if err != nil || stopped.Status != "stopped" {
			t.Fatalf("stop = %q, %v", stopped.Status, err)
		}
		lines, err := st.Logs(context.Background(), project.ID, 50)
		if err != nil {
			t.Fatal(err)
		}
		var logs strings.Builder
		for _, line := range lines {
			logs.WriteString(line.Line + "\n")
		}
		return logs.String()
	}

	t.Run("stop command", func(t *testing.T) {
		server, st, project := start(t, app.Project{
			ReadinessPath: "/chat", ReadinessBody: `{"prompt":"hi"}`,
			StopCommand: `echo "stopping $PORT $PORTO_PID"; kill -KILL "$PORTO_PID"`,
		})
		waitForProjectStatus(t, st, project.ID, "running")
		running, err := st.GetProjectByID(context.Background(), project.ID)
		if err != nil {
			t.Fatal(err)
		}
		logs := stop(t, server, st, project)
		if want := fmt.Sprintf("stopping %d %d", running.Port, running.PID); !strings.Contains(logs, want) || strings.Contains(logs, "termination signals") {
			t.Fatalf("logs = %s, want %q without fallback", logs, want)
		}
	})
	t.Run("failed stop command falls back to signals", func(t *testing.T) {
		server, st, project := start(t, app.Project{ReadinessPath: "/v1/models", StopCommand: "exit 3"})
		waitForProjectStatus(t, st, project.ID, "running")
		if logs := stop(t, server, st, project); !strings.Contains(logs, "Stop command failed: exit status 3") {
			t.Fatalf("logs = %s", logs)
		}
	})
	t.Run("stopping cancels a pending readiness request", func(t *testing.T) {
		server, st, project := start(t, app.Project{
			ReadinessPath: "/hang", ReadinessBody: "{}",
			StopCommand: `for i in 1 2 3 4 5 6 7 8 9 10; do [ -f canceled ] && kill -KILL "$PORTO_PID" && exit 0; sleep 0.2; done; exit 4`,
		})
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(project.Path, "hanging")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("readiness request never arrived")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if logs := stop(t, server, st, project); strings.Contains(logs, "Stop command failed") {
			t.Fatalf("logs = %s", logs)
		}
	})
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
	mux.HandleFunc("POST /chat", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/json" || string(body) != `{"prompt":"hi"}` {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	mux.HandleFunc("POST /hang", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = os.WriteFile("hanging", nil, 0o600)
		<-r.Context().Done()
		_ = os.WriteFile("canceled", nil, 0o600)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	_ = http.Serve(listener, mux)
	os.Exit(0)
}
