package inference

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/runconfig"
)

func ggufText(value string) []byte {
	return append(binary.LittleEndian.AppendUint64(nil, uint64(len(value))), value...)
}

func ggufValue(key string, kind uint32, value []byte) []byte {
	return append(binary.LittleEndian.AppendUint32(ggufText(key), kind), value...)
}

func ggufFile(values ...[]byte) string {
	header := binary.LittleEndian.AppendUint32([]byte("GGUF"), 3)
	header = binary.LittleEndian.AppendUint64(header, 0)
	header = binary.LittleEndian.AppendUint64(header, uint64(len(values)))
	return string(append(header, bytes.Join(values, nil)...))
}

func ggufNumber(value uint32) []byte { return binary.LittleEndian.AppendUint32(nil, value) }

func ggufModel(architecture string, layers uint32) string {
	tokens := append(ggufNumber(ggufString), binary.LittleEndian.AppendUint64(nil, 2)...)
	tokens = append(append(tokens, ggufText("a")...), ggufText("bc")...)
	return ggufFile(
		ggufValue("general.architecture", ggufString, ggufText(architecture)),
		ggufValue("tokenizer.tokens", ggufArray, tokens),
		ggufValue("general.flag", 7, []byte{1}),
		ggufValue(architecture+".nextn_predict_layers", 4, ggufNumber(layers)),
	)
}

func TestReadLibraryDetectsEmbeddedMTP(t *testing.T) {
	yes, no := true, false
	dir := t.TempDir()
	for name, test := range map[string]struct {
		content string
		want    *bool
	}{
		"embedded.gguf":  {ggufModel("demo", 1), &yes},
		"trunk.gguf":     {ggufModel("demo", 0), &no},
		"deepseek.gguf":  {ggufModel("deepseek9", 1), &no},
		"absent.gguf":    {ggufFile(ggufValue("general.architecture", ggufString, ggufText("demo"))), &no},
		"truncated.gguf": {ggufModel("demo", 1)[:60], nil},
		"other.gguf":     {"not a model, but long enough to hold a header", nil},
		"hostile.gguf":   {ggufFile(ggufValue("x", ggufArray, bytes.Repeat([]byte{0xff}, 12))), nil},
	} {
		write(t, dir, name, test.content)
		models, err := ReadLibrary(nil, dir)
		if err != nil {
			t.Fatal(err)
		}
		model, ok := Find(models, name)
		if !ok || (model.MTP == nil) != (test.want == nil) || model.MTP != nil && *model.MTP != *test.want {
			t.Errorf("%s = %+v", name, model)
		}
	}
	// A replaced file is read again.
	write(t, dir, "trunk.gguf", ggufModel("longer-demo", 1))
	if got := embeddedMTP(filepath.Join(dir, "trunk.gguf")); got == nil || !*got {
		t.Error("a replaced model kept its old result")
	}
}

func TestRunRequestUsesTheEditedCommandOfTheModel(t *testing.T) {
	config := Config{ModelsDir: t.TempDir(), MTP: true, Readiness: ReadyServer, Commands: map[string]string{"a": "exec ./ds4-server --port $PORT"}}
	request, err := RunRequest(config, []Model{{ID: "a", File: "a.gguf"}})
	if err != nil || request.Preset != "" || request.Command == nil || *request.Command != config.Commands["a"] || *request.ReadinessPath != "/v1/models" || *request.ReadinessBody != "" {
		t.Fatalf("edited = %+v, %v", request, err)
	}
	config.Readiness = ReadyAnswer
	if request, err = RunRequest(config, []Model{{ID: "a", File: "a.gguf"}}); err != nil || *request.ReadinessPath != answerPath {
		t.Fatalf("answer = %+v, %v", request, err)
	}
	if request, err = RunRequest(config, []Model{{ID: "b", File: "b.gguf"}}); err != nil || request.Command != nil || request.Arguments != "--mtp" {
		t.Fatalf("other model = %+v, %v", request, err)
	}
	for _, commands := range []map[string]string{{"a": " "}, {"": "x"}, {"a": "x\ny"}, {"a": strings.Repeat("x", 8193)}} {
		config.Commands = commands
		if config.Validate() == nil {
			t.Errorf("accepted %.40v", commands)
		}
	}
}

func TestRunRequestAddsServerOptions(t *testing.T) {
	no := false
	dir := t.TempDir()
	model := []Model{{ID: "a", Kind: KindModel, File: "a.gguf", MTP: &no}}
	config := Config{
		ModelsDir: dir, Readiness: ReadyServer, SSDStreaming: true, SSDCacheGB: 40, MTP: true, ExactSampling: true, Sessions: 4,
		OutputTokens: 2048, PowerPercent: 70, KVCacheDir: filepath.Join(dir, "demo cache"), KVCacheGB: 8, Arguments: "--cors", Drafts: map[string]string{"a": "a-DSpark.gguf"},
	}
	if err := config.Validate(); err != nil {
		t.Fatal(err)
	}
	draft, err := runconfig.ShellQuote(filepath.Join(dir, "a-DSpark.gguf"))
	if err != nil {
		t.Fatal(err)
	}
	cache, err := runconfig.ShellQuote(config.KVCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	want := "--ssd-streaming --ssd-streaming-cache-experts 40GB --dspark --mtp-model " + draft + " --mtp-exact-sampling --tokens 2048 --batched-session 4 --power 70 --kv-disk-dir " + cache + " --kv-disk-space-mb 8192 --cors"
	if request, err := RunRequest(config, model); err != nil || request.Arguments != want {
		t.Fatalf("arguments = %q, %v, want %q", request.Arguments, err, want)
	}
	// Dependent options do nothing without the option they belong to, and drafts stay with their model.
	config = Config{ModelsDir: dir, SSDCacheGB: 40, ExactSampling: true, KVCacheGB: 8, Drafts: map[string]string{"b": "b-DSpark.gguf"}}
	if request, err := RunRequest(config, model); err != nil || request.Arguments != "" {
		t.Fatalf("unused options = %q, %v", request.Arguments, err)
	}
	for _, invalid := range []Config{{Sessions: 1}, {Sessions: 65}, {OutputTokens: -1}, {PowerPercent: 101}, {SSDCacheGB: -1}, {KVCacheGB: 100_001}, {KVCacheDir: "relative"}, {Drafts: map[string]string{"a": "../x.gguf"}}, {Drafts: map[string]string{"a": "x"}}} {
		invalid.ModelsDir, invalid.Readiness = dir, ReadyServer
		if invalid.Validate() == nil {
			t.Errorf("accepted %+v", invalid)
		}
	}
}

func TestReadLibraryListsDraftFilesSeparately(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "Demo-DSpark.gguf", "x")
	models, err := ReadLibrary(nil, dir)
	if err != nil || len(models) != 1 || models[0].Kind != KindDraft {
		t.Fatalf("models = %+v, %v", models, err)
	}
	if _, err := Selection(models, Config{Model: "Demo-DSpark.gguf"}); err == nil {
		t.Fatal("a draft was accepted as the model")
	}
}

func TestRunRequestPassesMTPOnlyToModelsThatAcceptIt(t *testing.T) {
	yes, no := true, false
	config := Config{ModelsDir: t.TempDir(), MTP: true, Readiness: ReadyServer}
	for _, test := range []struct {
		enabled   bool
		supported *bool
		want      string
	}{{true, &yes, "--mtp"}, {true, nil, "--mtp"}, {true, &no, ""}, {false, &yes, ""}} {
		config.MTP = test.enabled
		request, err := RunRequest(config, []Model{{ID: "a", Kind: KindModel, File: "a.gguf", MTP: test.supported}})
		if err != nil || request.Arguments != test.want {
			t.Errorf("%+v = %q, %v", test, request.Arguments, err)
		}
	}
}
