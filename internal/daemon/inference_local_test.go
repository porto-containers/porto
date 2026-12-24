package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/app"
)

type localFixture struct {
	inferenceFixture
	requests atomic.Int64
}

// newLocalFixture has a built engine whose fake server sleeps, and two models on disk.
func newLocalFixture(t *testing.T) *localFixture {
	t.Helper()
	f := &localFixture{inferenceFixture: newInferenceFixture(t)}
	if err := os.MkdirAll(f.models, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"demo.gguf", "slow.gguf", "eyes.gguf"} {
		if err := os.WriteFile(filepath.Join(f.models, name), []byte("weights"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.project.Path, "ds4-server"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.server.inferenceSwap.pollDelay = 5 * time.Millisecond
	f.server.inferenceSwap.active = func(context.Context, int) (int, error) { return int(f.requests.Load()), nil }
	t.Cleanup(func() {
		_ = f.server.inferenceSwap.close(context.Background())
		_, _ = f.server.stopProject(context.Background(), "engine", true)
	})
	return f
}

func (f *localFixture) local(method, path, body string, want int) localInference {
	f.t.Helper()
	response := httptest.NewRecorder()
	f.mux.ServeHTTP(response, httptest.NewRequest(method, "/api/inference/local"+path, strings.NewReader(body)))
	if response.Code != want {
		f.t.Fatalf("%s %s = %d %s, want %d", method, path, response.Code, response.Body, want)
	}
	var local localInference
	if want < 300 {
		if err := json.Unmarshal(response.Body.Bytes(), &local); err != nil {
			f.t.Fatal(err)
		}
	}
	return local
}

func (f *localFixture) swap(model string) localInference {
	f.t.Helper()
	return f.local(http.MethodPut, "/model", `{"projectId":1,"model":"`+model+`"}`, http.StatusAccepted)
}

func (f *localFixture) waitFor(what string, done func(localInference) bool) localInference {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		local := f.local(http.MethodGet, "", "", http.StatusOK)
		if done(local) {
			return local
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("waiting for %s: %+v swap %+v", what, local, local.Swap)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// markRunning stands in for the readiness check, which the fake server never passes.
func (f *localFixture) markRunning() {
	f.t.Helper()
	if err := f.server.store.SetRuntime(context.Background(), f.project.ID, "running", 1, 41000); err != nil {
		f.t.Fatal(err)
	}
}

func (f *localFixture) waitWhenIdle() {
	f.t.Helper()
	settings, err := f.server.store.Settings(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	settings.InferenceSwapWhenIdle = true
	if err := f.server.store.SetSettings(context.Background(), settings); err != nil {
		f.t.Fatal(err)
	}
}

func TestLocalInferenceStartsTheModelThatRanLast(t *testing.T) {
	f := newLocalFixture(t)
	if code, _, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", `,"contextTokens":4096`)); code != http.StatusOK {
		t.Fatalf("save = %d %s", code, body)
	}
	if local := f.local(http.MethodPost, "/start", "", http.StatusOK); local.Model != "demo-q2" || local.Status != "starting" || len(local.Models) != 2 {
		t.Fatalf("start = %+v", local)
	}
	// Starting an active engine changes nothing.
	f.local(http.MethodPost, "/start", "", http.StatusOK)
	if local := f.local(http.MethodPost, "/stop", "", http.StatusOK); local.Status != "stopped" {
		t.Fatalf("stop = %+v", local)
	}

	// Saving another model without running it does not change the default.
	if code, _, body := f.call(http.MethodPut, "/engine", f.config("demo-slow", `,"contextTokens":4096`)); code != http.StatusOK {
		t.Fatalf("save = %d %s", code, body)
	}
	if local := f.local(http.MethodPost, "/start", "", http.StatusOK); local.Model != "demo-q2" {
		t.Fatalf("restart = %+v", local)
	}
	project, err := f.server.store.GetProjectByID(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(project.RunCommand, "demo.gguf") || !strings.Contains(project.RunCommand, "--vision") || !strings.Contains(project.RunCommand, "--ctx 4096") {
		t.Fatalf("command = %s", project.RunCommand)
	}
}

func TestLocalInferenceSwapsModels(t *testing.T) {
	f := newLocalFixture(t)
	f.call(http.MethodPut, "/engine", f.config("demo-q2", ""))
	f.local(http.MethodPost, "/start", "", http.StatusOK)
	f.markRunning()
	f.requests.Store(2)

	// Without the setting, a busy engine is restarted at once.
	f.swap("demo-slow")
	local := f.waitFor("the new model", func(l localInference) bool { return l.Swap == nil && l.Model == "demo-slow" })
	if local.Status != "starting" {
		t.Fatalf("after the change = %+v", local)
	}
	f.local(http.MethodPut, "/model", `{"projectId":1,"model":"demo-broken"}`, http.StatusBadRequest)
	f.local(http.MethodPut, "/model", `{"projectId":9,"model":"demo-q2"}`, http.StatusConflict)
	f.local(http.MethodPut, "/model", `{"projectId":1,"model":"demo-slow"}`, http.StatusOK)
}

func TestInferenceExpandsThePromptCacheFolder(t *testing.T) {
	f := newLocalFixture(t)
	home := t.TempDir()
	f.server.userHomeDir = func() (string, error) { return home, nil }
	code, engine, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", `,"kvCacheDir":" ~/kv "`))
	if want := filepath.Join(home, "kv"); code != http.StatusOK || engine.Config.KVCacheDir != want || !strings.Contains(engine.RunCommand, "--kv-disk-dir '"+want+"'") {
		t.Fatalf("save = %d %s", code, body)
	}
}

func TestEditedCommandsFollowTheirModelUntilReset(t *testing.T) {
	f := newLocalFixture(t)
	custom := `exec ./ds4-server -m custom --port $PORT`
	command := func() string {
		t.Helper()
		project, err := f.server.store.GetProjectByID(context.Background(), f.project.ID)
		if err != nil {
			t.Fatal(err)
		}
		return project.RunCommand
	}
	if code, engine, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", `,"commands":{"demo-q2":"`+custom+`"}`)); code != http.StatusOK || engine.RunCommand != custom {
		t.Fatalf("save = %d %s", code, body)
	}
	f.local(http.MethodPost, "/start", "", http.StatusOK)
	f.swap("demo-slow")
	f.waitFor("the other model", func(l localInference) bool { return l.Swap == nil && l.Model == "demo-slow" })
	if got := command(); !strings.Contains(got, "slow.gguf") {
		t.Fatalf("command for the other model = %s", got)
	}
	f.swap("demo-q2")
	f.waitFor("the edited model", func(l localInference) bool { return l.Swap == nil && l.Model == "demo-q2" })
	if got := command(); got != custom {
		t.Fatalf("edited command was lost: %s", got)
	}
	if code, engine, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", "")); code != http.StatusOK || !strings.Contains(engine.RunCommand, "demo.gguf") {
		t.Fatalf("reset = %d %s", code, body)
	}
}

func TestLocalInferenceSwapWaitsForRequests(t *testing.T) {
	f := newLocalFixture(t)
	f.waitWhenIdle()
	f.call(http.MethodPut, "/engine", f.config("demo-q2", ""))
	f.local(http.MethodPost, "/start", "", http.StatusOK)
	f.markRunning()
	f.requests.Store(1)

	if local := f.swap("demo-slow"); local.Swap == nil || local.Swap.Phase != swapWaiting || local.Model != "demo-q2" {
		t.Fatalf("waiting = %+v", local)
	}
	f.local(http.MethodPut, "/model", `{"projectId":1,"model":"demo-slow"}`, http.StatusConflict)
	time.Sleep(50 * time.Millisecond)
	if local := f.local(http.MethodGet, "", "", http.StatusOK); local.Status != "running" || local.Swap == nil {
		t.Fatalf("a busy engine was changed: %+v", local)
	}
	if local := f.local(http.MethodDelete, "/model", "", http.StatusOK); local.Swap != nil || local.Status != "running" {
		t.Fatalf("cancel = %+v", local)
	}

	f.swap("demo-slow")
	f.requests.Store(0)
	f.waitFor("the new model", func(l localInference) bool { return l.Swap == nil && l.Model == "demo-slow" })

	// Stopping wins over a waiting change.
	f.markRunning()
	f.requests.Store(1)
	f.swap("demo-q2")
	if local := f.local(http.MethodPost, "/stop", "", http.StatusOK); local.Swap != nil || local.Status != "stopped" || local.Model != "demo-slow" {
		t.Fatalf("stop while waiting = %+v", local)
	}
}

func TestLocalInferenceReportsAFailedSwap(t *testing.T) {
	f := newLocalFixture(t)
	f.waitWhenIdle()
	f.call(http.MethodPut, "/engine", f.config("demo-q2", ""))
	f.local(http.MethodPost, "/start", "", http.StatusOK)
	f.markRunning()
	f.requests.Store(1)
	f.swap("demo-slow")
	if err := f.server.store.SetRuntime(context.Background(), f.project.ID, "crashed", 0, 41000); err != nil {
		t.Fatal(err)
	}
	local := f.waitFor("the failure", func(l localInference) bool { return l.Swap != nil && l.Swap.Phase == swapFailed })
	if !strings.Contains(local.Swap.Message, "engine stopped") || local.Model != "demo-q2" {
		t.Fatalf("failure = %+v %+v", local, local.Swap)
	}
	if local := f.local(http.MethodDelete, "/model", "", http.StatusOK); local.Swap != nil {
		t.Fatalf("dismissed = %+v", local.Swap)
	}
}

func TestLocalInferenceNeedsAnEngine(t *testing.T) {
	st, _ := testProject(t, app.Project{Name: "web", Path: t.TempDir(), Strategy: "node", Command: "npm start"})
	mux := http.NewServeMux()
	New(st, nil).routes(mux)
	for path, want := range map[string]int{"GET ": http.StatusOK, "POST /start": http.StatusNotFound, "POST /stop": http.StatusNotFound} {
		method, suffix, _ := strings.Cut(path, " ")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(method, "/api/inference/local"+suffix, nil))
		if response.Code != want {
			t.Errorf("%s = %d %s, want %d", path, response.Code, response.Body, want)
		}
	}
}
