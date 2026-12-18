package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/app"
)

const inferenceScript = `#!/bin/sh
Targets() { cat <<'EOT'
Targets:

  demo-q2
       Demo model, about 1 GiB on disk.

  demo-vision
       Demo encoder, about 0.1 GiB.

  demo-broken
       Never downloads, about 1 GiB.

  demo-slow
       Waits, about 1 GiB.

Options:
EOT
}
MODEL=$1
case "$MODEL" in
    demo-q2) MODEL_FILE=demo.gguf ;;
    demo-vision) MODEL_FILE=eyes.gguf; LINK_MODEL=0 ;;
    demo-broken) MODEL_FILE=broken.gguf ;;
    demo-slow) MODEL_FILE=slow.gguf ;;
esac
if [ "$MODEL" = demo-broken ]; then echo "hf is missing" >&2; exit 7; fi
if [ "$MODEL" = demo-slow ]; then printf 'fetch:  42%%|####\r'; exec sleep 60; fi
mkdir -p "$DS4_GGUF_DIR"
printf 'demo:  10%%|#\rdemo: 100%%|##########\n'
echo weights > "$DS4_GGUF_DIR/$MODEL_FILE"
`

type inferenceFixture struct {
	t       *testing.T
	server  *Server
	mux     *http.ServeMux
	project app.Project
	models  string
}

func newInferenceFixture(t *testing.T) inferenceFixture {
	t.Helper()
	skipWindowsShellHelper(t)
	dir := t.TempDir()
	for name, content := range map[string]string{"download_model.sh": inferenceScript, "ds4_server.c": "x"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, project := testProject(t, app.Project{Name: "engine", Path: dir, Strategy: "make", Command: "make"})
	server := New(st, nil)
	mux := http.NewServeMux()
	server.routes(mux)
	t.Cleanup(func() { _ = server.inference.close(context.Background()) })
	return inferenceFixture{t: t, server: server, mux: mux, project: project, models: filepath.Join(dir, "my models")}
}

func (f inferenceFixture) call(method, path, body string) (int, inferenceEngine, string) {
	f.t.Helper()
	response := httptest.NewRecorder()
	f.mux.ServeHTTP(response, httptest.NewRequest(method, "/api/inference/engines"+path, strings.NewReader(body)))
	var engine inferenceEngine
	if path != "" && response.Code < 300 && response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &engine); err != nil {
			f.t.Fatal(err)
		}
	}
	return response.Code, engine, response.Body.String()
}

func (f inferenceFixture) config(model string, extra string) string {
	encoded, err := json.Marshal(f.models)
	if err != nil {
		f.t.Fatal(err)
	}
	return `{"modelsDir":` + string(encoded) + `,"model":"` + model + `","readiness":"server"` + extra + `}`
}

func (f inferenceFixture) waitDownload(status string) inferenceDownloadView {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		view := f.server.inference.view(f.project.ID)
		if view != nil && view.Status == status {
			return *view
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("download = %+v, want %s", view, status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestInferenceDownloadAppliesTheSelectedModel(t *testing.T) {
	f := newInferenceFixture(t)
	if code, _, body := f.call(http.MethodGet, "", ""); code != http.StatusOK || !strings.Contains(body, `"demo-q2"`) {
		t.Fatalf("list = %d %s", code, body)
	}
	code, engine, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", ""))
	if code != http.StatusOK || engine.RunCommand != "" || !engine.Saved {
		t.Fatalf("save before download = %d %s", code, body)
	}
	code, _, body = f.call(http.MethodPost, "/engine/download", f.config("demo-q2", `,"vision":true,"ssdStreaming":true,"port":8080`))
	if code != http.StatusAccepted {
		t.Fatalf("download = %d %s", code, body)
	}
	if view := f.waitDownload(downloadSucceeded); len(view.Targets) != 2 {
		t.Fatalf("targets = %v", view.Targets)
	}
	project, err := f.server.store.GetProjectByID(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := "exec ./ds4-server -m '" + filepath.Join(f.models, "demo.gguf") + "' --host 127.0.0.1 --port $PORT --vision '" + filepath.Join(f.models, "eyes.gguf") + "' --ssd-streaming"
	if project.RunCommand != want || project.ReadinessPath != "/v1/models" || project.PinnedPort != 8080 {
		t.Fatalf("project = %+v, want command %s", project, want)
	}
	// Existing files are detected, so nothing is downloaded twice.
	if code, engine, _ = f.call(http.MethodPost, "/engine/download", f.config("demo-q2", `,"port":8080`)); code != http.StatusOK || engine.PinnedPort != 8080 {
		t.Fatalf("repeated download = %d %+v", code, engine)
	}
}

func TestInferenceDownloadReportsFailureAndCancels(t *testing.T) {
	f := newInferenceFixture(t)
	if code, _, body := f.call(http.MethodPost, "/engine/download", f.config("demo-broken", "")); code != http.StatusAccepted {
		t.Fatalf("download = %d %s", code, body)
	}
	if view := f.waitDownload(downloadFailed); !strings.Contains(view.Message, "hf is missing") {
		t.Fatalf("failure = %+v", view)
	}
	if code, _, _ := f.call(http.MethodPost, "/engine/download", f.config("demo-slow", "")); code != http.StatusAccepted {
		t.Fatalf("slow download = %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for view := f.waitDownload(downloadRunning); view.Percent == nil || *view.Percent != 42; view = f.waitDownload(downloadRunning) {
		if time.Now().After(deadline) {
			t.Fatalf("progress = %+v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, _, _ := f.call(http.MethodPost, "/engine/download", f.config("demo-slow", "")); code != http.StatusConflict {
		t.Fatalf("second download = %d, want conflict", code)
	}
	if code, _, _ := f.call(http.MethodDelete, "/engine/download", ""); code != http.StatusNoContent {
		t.Fatalf("cancel = %d", code)
	}
	f.waitDownload(downloadCanceled)
}

func TestInferenceRefusesABusyFixedPort(t *testing.T) {
	f := newInferenceFixture(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if code, _, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", fmt.Sprintf(`,"port":%d`, port))); code != http.StatusOK {
		t.Fatalf("save = %d %s", code, body)
	}
	project, err := f.server.startProject(context.Background(), "engine", true)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("port %d is already in use", port)) {
		_, _ = f.server.stopProject(context.Background(), "engine", true)
		t.Fatalf("start = %+v, %v", project, err)
	}
}

// The engine outlives the five seconds a project gets without a stop command.
func TestInferenceStopWaitsForTheEngineToDrain(t *testing.T) {
	f := newInferenceFixture(t)
	if err := os.MkdirAll(f.models, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.models, "demo.gguf"), []byte("weights"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := "#!/bin/sh\ntrap 'sleep 6; echo saved > drained; exit 0' TERM\necho up > up\nwhile :; do sleep 0.1; done\n"
	if err := os.WriteFile(filepath.Join(f.project.Path, "ds4-server"), []byte(engine), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, saved, body := f.call(http.MethodPut, "/engine", f.config("demo-q2", "")); code != http.StatusOK || saved.RunCommand == "" {
		t.Fatalf("save = %d %s", code, body)
	}
	if _, err := f.server.startProject(context.Background(), "engine", true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.server.stopProject(context.Background(), "engine", true) })
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(f.project.Path, "up")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("engine never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := f.server.stopProject(context.Background(), "engine", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.project.Path, "drained")); err != nil {
		lines, logErr := f.server.store.Logs(context.Background(), f.project.ID, 20)
		t.Fatalf("engine was killed before it finished: %v; logs = %+v, %v", err, lines, logErr)
	}
}

func TestInferenceRejectsInvalidRequests(t *testing.T) {
	f := newInferenceFixture(t)
	for _, body := range []string{`{`, f.config("demo-vision", ""), f.config("demo-q2", `,"port":70000`), f.config("demo-q2", `,"other":1`), `{"modelsDir":"relative","readiness":"server"}`} {
		if code, _, _ := f.call(http.MethodPut, "/engine", body); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", body, code)
		}
	}
	if code, _, _ := f.call(http.MethodPut, "/absent", f.config("demo-q2", "")); code != http.StatusNotFound {
		t.Errorf("absent project = %d, want 404", code)
	}
	if code, _, _ := f.call(http.MethodPost, "/engine/download", f.config("unlisted", "")); code != http.StatusBadRequest {
		t.Errorf("unlisted model = %d, want 400", code)
	}
}
