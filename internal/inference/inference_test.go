package inference

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const script = `#!/bin/sh
REPO="example/demo"
DEMO_BASE="Demo-Large"
DEMO_SMALL="Demo-Small.gguf"
DEMO_EYES="Demo-Vision.gguf"
TINY_EYES="mmproj-Tiny.gguf"
usage() {
Targets:

  demo-small
       Small demo model, about 10 GiB on disk.

  demo-large (alias: demo-big)
       Sharded demo, one 40.5 GiB GGUF. Main weights
       occupy 12 GiB; the rest stays on disk.

  demo-eyes-vision
       Vision encoder for demo-large, about 0.9 GiB.

  tiny-q2
       Tiny model, about 2 GB.

  tiny-vision
       Tiny encoder.

  demo-dspark
       Speculative support, about 6 GB.

  demo-unknown
       Documented but not implemented.

Options:
  --token TOKEN
}
case "$MODEL" in
    demo-small) MODEL_FILE=$DEMO_SMALL; FORCE=1 ;;
    demo-large|demo-big)
        REPO=other
        MODEL_FILE="$DEMO_BASE-00001-of-00002.gguf"
        MODEL_FILES=
        for part in 00001 00002; do
            MODEL_FILES="$MODEL_FILES $DEMO_BASE-${part}-of-00002.gguf"
        done
        ;;
    demo-eyes-vision|demo-eyes-old)
        case "$MODEL" in
            demo-eyes-vision) MODEL_FILE=$DEMO_EYES ;;
            demo-eyes-old)    MODEL_FILE=old.gguf ;;
        esac
        LINK_MODEL=0
        ;;
    tiny-q2) MODEL_FILE=tiny.gguf ;;
    tiny-vision) MODEL_FILE=$TINY_EYES; LINK_MODEL=0 ;;
    demo-dspark) MODEL_FILE=Demo-DSpark.gguf; LINK_MODEL=0 ;;
    *) exit 1 ;;
esac
while true; do
    case "$1" in
        demo-small) MODEL_FILE=later.gguf ;;
    esac
done
`

func engineDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, DownloadScript, script)
	write(t, dir, "ds4_server.c", "x")
	return dir
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadCatalogUsesTheDownloaderScript(t *testing.T) {
	models, err := ReadCatalog(engineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ id, kind, file, vision string }{
		{"demo-small", KindModel, "Demo-Small.gguf", ""},
		{"demo-large", KindModel, "Demo-Large-00001-of-00002.gguf", "demo-eyes-vision"},
		{"demo-eyes-vision", KindVision, "Demo-Vision.gguf", ""},
		{"tiny-q2", KindModel, "tiny.gguf", "tiny-vision"},
		{"tiny-vision", KindVision, "mmproj-Tiny.gguf", ""},
	}
	if len(models) != len(want) {
		t.Fatalf("models = %+v", models)
	}
	for index, model := range models {
		if got := want[index]; model.ID != got.id || model.Kind != got.kind || model.File != got.file || model.VisionID != got.vision {
			t.Errorf("model %d = %+v, want %+v", index, model, got)
		}
	}
	if large := models[1]; large.SizeBytes != 81<<29 || large.ResidentBytes != 12<<30 || !strings.HasPrefix(large.Description, "Sharded demo") {
		t.Errorf("large = %+v", large)
	}
	if models[3].SizeBytes != 2e9 || models[3].ResidentBytes != 2e9 {
		t.Errorf("tiny = %+v", models[3])
	}
}

func TestReadCatalogRejectsUnknownFormats(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, DownloadScript, "#!/bin/sh\necho changed\n")
	if _, err := ReadCatalog(dir); err == nil || !strings.Contains(err.Error(), "no models recognized") {
		t.Fatalf("error = %v", err)
	}
	if IsEngine(dir) || !IsEngine(engineDir(t)) {
		t.Fatal("engine detection is wrong")
	}
}

func TestReadLibraryDetectsFilesOnDisk(t *testing.T) {
	catalog, err := ReadCatalog(engineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if models, err := ReadLibrary(catalog, filepath.Join(dir, "missing")); err != nil || len(models) != len(catalog) || models[0].Available {
		t.Fatalf("missing directory = %+v, %v", models, err)
	}
	write(t, dir, "Demo-Small.gguf", "12345")
	write(t, dir, "Demo-Large-00001-of-00002.gguf", "1")
	write(t, dir, "Demo-Vision.gguf", "1")
	write(t, dir, "tiny.gguf", "")
	write(t, dir, "custom.gguf", "123")
	write(t, dir, "Other-00001-of-00002.gguf", "12")
	write(t, dir, "Other-00002-of-00002.gguf", "12")
	write(t, dir, "Partial-00002-of-00002.gguf", "1")
	write(t, dir, "Demo-Small.gguf.part", "1")
	write(t, dir, "mmproj-other.gguf", "1")
	if err := os.Symlink(filepath.Join(dir, "absent"), filepath.Join(dir, "broken.gguf")); err != nil {
		t.Skip(err)
	}
	models, err := ReadLibrary(catalog, dir)
	if err != nil {
		t.Fatal(err)
	}
	sizes := map[string]int64{}
	for _, model := range models {
		if model.Available {
			sizes[model.ID] = model.SizeBytes
		}
	}
	want := map[string]int64{"demo-small": 5, "demo-eyes-vision": 1, "custom.gguf": 3, "Other-00001-of-00002.gguf": 4}
	if len(sizes) != len(want) {
		t.Fatalf("available = %v, want %v", sizes, want)
	}
	for id, size := range want {
		if sizes[id] != size {
			t.Errorf("%s = %d, want %d", id, sizes[id], size)
		}
	}
	write(t, dir, "Demo-Large-00002-of-00002.gguf", "1")
	if models, err = ReadLibrary(catalog, dir); err != nil || !models[1].Available || models[1].ResidentBytes != 12<<30 {
		t.Fatalf("complete shards = %+v, %v", models[1], err)
	}
}

func TestDefaultConfigFollowsTheCurrentModelLink(t *testing.T) {
	dir := engineDir(t)
	if got := DefaultConfig(dir); got.ModelsDir != filepath.Join(dir, "gguf") || got.Model != "" || got.Readiness != ReadyServer {
		t.Fatalf("default = %+v", got)
	}
	if err := os.Symlink("../library/demo.gguf", filepath.Join(dir, "ds4flash.gguf")); err != nil {
		t.Skip(err)
	}
	if got := DefaultConfig(dir); got.ModelsDir != filepath.Join(filepath.Dir(dir), "library") || got.Model != "demo.gguf" {
		t.Fatalf("linked = %+v", got)
	}
}

func TestRunRequestBuildsArgumentsAndReadiness(t *testing.T) {
	dir := t.TempDir()
	config := Config{ModelsDir: dir, Model: "a", Vision: true, SSDStreaming: true, ContextTokens: 8192, Readiness: ReadyAnswer, Arguments: " --cors "}
	models := []Model{{ID: "a", Kind: KindModel, File: "a.gguf", VisionID: "b"}, {ID: "b", Kind: KindVision, File: "b c.gguf"}}
	selected, err := Selection(models, config)
	if err != nil || len(selected) != 2 {
		t.Fatalf("selection = %+v, %v", selected, err)
	}
	request, err := RunRequest(config, selected)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(request.Arguments, "--vision ") || !strings.HasSuffix(request.Arguments, " --ssd-streaming --ctx 8192 --cors") ||
		request.Model != filepath.Join(dir, "a.gguf") || *request.ReadinessPath != answerPath || *request.ReadinessBody != answerBody {
		t.Fatalf("request = %+v", request)
	}
	config.Model = "b"
	if _, err := Selection(models, config); err == nil {
		t.Fatal("a vision encoder was accepted as the model")
	}
	for _, invalid := range []Config{{ModelsDir: "relative", Readiness: ReadyServer}, {ModelsDir: dir}, {ModelsDir: dir, Readiness: ReadyServer, ContextTokens: -1}, {ModelsDir: dir, Readiness: ReadyServer, Arguments: "a\nb"}} {
		if invalid.Validate() == nil {
			t.Errorf("accepted %+v", invalid)
		}
	}
}
