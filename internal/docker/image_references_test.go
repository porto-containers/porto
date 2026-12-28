package docker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/porto-containers/porto/internal/runtimes"
)

var (
	syntheticDigest = "sha256:" + strings.Repeat("a", 64)
	movedDigest     = "sha256:" + strings.Repeat("b", 64)
)

func imageRow(name, repository, tag, digest string) string {
	return `{"ID":"` + digest + `","Name":"` + name + `","Repository":"` + repository + `","Tag":"` + tag +
		`","Digest":"` + digest + `","Platform":"linux/arm64","Size":"1MB"}` + "\n"
}

// storedImageRunner mimics nerdctl, which finds images only by their stored names.
func storedImageRunner(rows string, stored ...string) *fakeRunner {
	return &fakeRunner{handler: func(command runtimes.Command) ([]byte, error) {
		if command.Args[0] == "images" {
			return []byte(rows), nil
		}
		for _, argument := range command.Args {
			for _, name := range stored {
				if argument != name {
					continue
				}
				if command.Args[0] == "history" {
					return []byte(`{"Snapshot":"synthetic","CreatedAt":"2026-01-01T00:00:00Z","Size":"1"}`), nil
				}
				return []byte(`[{"Id":"sha256:config","RepoTags":["` + name + `"],"RepoDigests":["synthetic@` + syntheticDigest + `"],"Os":"linux","Architecture":"arm64"}]`), nil
			}
		}
		return []byte("no such image"), errors.New("exit status 1")
	}}
}

func TestDigestReferencesResolveToStoredImageNames(t *testing.T) {
	const official = "docker.io/library/demo"
	tagged := imageRow(official+":v1", "demo", "v1", syntheticDigest)
	latest := imageRow(official+":latest", "demo", "latest", syntheticDigest)
	moved := imageRow(official+":v1", "demo", "v1", movedDigest)
	foreign := imageRow("registry.example.test:5000/demo:v1", "registry.example.test:5000/demo", "v1", syntheticDigest)
	pinned := imageRow(official+"@"+syntheticDigest, "demo", "<none>", syntheticDigest)

	for name, test := range map[string]struct{ rows, reference, want string }{
		"tag and digest":          {tagged, "demo:v1@" + syntheticDigest, official + ":v1"},
		"digest only":             {tagged, "demo@" + syntheticDigest, official + ":v1"},
		"fully qualified":         {tagged, official + ":v1@" + syntheticDigest, official + ":v1"},
		"requested tag preferred": {latest + tagged, "demo:v1@" + syntheticDigest, official + ":v1"},
		"stored digest preferred": {tagged + pinned, "demo:v1@" + syntheticDigest, official + "@" + syntheticDigest},
		"digest wins over tag":    {latest + moved, "demo:v1@" + syntheticDigest, official + ":latest"},
		"registry with port":      {tagged + foreign, "registry.example.test:5000/demo:v1@" + syntheticDigest, "registry.example.test:5000/demo:v1"},
		"other digest":            {moved, "demo:v1@" + syntheticDigest, "demo@" + syntheticDigest},
		"other repository":        {foreign, "demo:v1@" + syntheticDigest, "demo@" + syntheticDigest},
		"plain tag":               {tagged, "demo:v1", "demo:v1"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := New(storedImageRunner(test.rows)).storedImageReference(context.Background(), test.reference)
			if err != nil || got != test.want {
				t.Fatalf("stored reference = %q, %v; want %q", got, err, test.want)
			}
		})
	}
}

func TestImageOperationsAcceptTagAndDigest(t *testing.T) {
	const stored = "docker.io/library/demo:v1"
	requested := "demo:v1@" + syntheticDigest
	manager := New(storedImageRunner(imageRow(stored, "demo", "v1", syntheticDigest), stored, syntheticDigest))
	ctx := context.Background()

	for _, suffix := range []string{"json", "history"} {
		response := httptest.NewRecorder()
		NewAPI(manager, "/tmp/porto.sock").ServeHTTP(response,
			httptest.NewRequest(http.MethodGet, "/v1.47/images/"+requested+"/"+suffix, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), syntheticDigest) {
			t.Errorf("%s = %d: %s", suffix, response.Code, response.Body.String())
		}
	}
	image, err := manager.ResolveAnalysisImage(ctx, requested, "")
	if err != nil || image.Digest != syntheticDigest {
		t.Errorf("analysis image = %+v, %v", image, err)
	}
	if err := manager.TagImage(ctx, requested, "demo:copy"); err != nil {
		t.Errorf("tag: %v", err)
	}
	if err := manager.RemoveImage(ctx, requested, false); err != nil {
		t.Errorf("remove: %v", err)
	}
}

func TestImageSaveAcceptsTagAndDigest(t *testing.T) {
	const stored = "docker.io/library/demo:v1"
	runner := storedImageRunner(imageRow(stored, "demo", "v1", syntheticDigest), stored)
	var started []string
	runner.starter = func(command runtimes.Command) (runtimes.Process, error) {
		started = command.Args
		return nil, io.EOF
	}
	_, _ = New(runner).StartImageSave(context.Background(), []string{"demo:v1@" + syntheticDigest})
	if strings.Join(started, " ") != "save "+stored {
		t.Fatalf("save arguments = %q", started)
	}
}

func TestRemoveImageRefusesAmbiguousDigest(t *testing.T) {
	rows := imageRow("docker.io/library/demo:v1", "demo", "v1", syntheticDigest) +
		imageRow("docker.io/library/demo:v2", "demo", "v2", syntheticDigest)
	runner := storedImageRunner(rows, "docker.io/library/demo:v1", "docker.io/library/demo:v2")
	err := New(runner).RemoveImage(context.Background(), "demo@"+syntheticDigest, false)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("remove error = %v", err)
	}
	for _, command := range runner.commands {
		if strings.HasPrefix(strings.Join(command.Args, " "), "image rm") {
			t.Fatalf("ambiguous image was removed: %q", command.Args)
		}
	}
}

func TestContainerImageUsesLocalTagForDigestReference(t *testing.T) {
	service := &snapshotterTestServer{snapshotter: "overlayfs"}
	backend := newSnapshotterTestRuntime(t, "synthetic-engine", "", service)
	fixture := seedSnapshotterTestImage(t, backend, service)
	ctx := withContainerdNamespace(context.Background(), backend.namespace)
	pinned := "@" + fixture.manifest.Digest.String()

	for name, test := range map[string]struct {
		reference string
		found     bool
	}{
		"tag and digest":   {"synthetic:latest" + pinned, true},
		"digest only":      {"synthetic" + pinned, true},
		"other repository": {"other:latest" + pinned, false},
		"other digest":     {"synthetic@" + syntheticDigest, false},
		"plain tag":        {"synthetic:other", false},
	} {
		t.Run(name, func(t *testing.T) {
			named, err := reference.ParseDockerRef(test.reference)
			if err != nil {
				t.Fatal(err)
			}
			image, err := backend.localImageByDigest(ctx, named, "linux/arm64")
			if test.found && (err != nil || image.Name() != "docker.io/library/synthetic:latest") {
				t.Fatalf("local image = %v, %v", image, err)
			}
			if !test.found && !errdefs.IsNotFound(err) {
				t.Fatalf("local image = %v, %v; want not found", image, err)
			}
		})
	}
	image, err := backend.resolveContainerImage(context.Background(), "synthetic:latest"+pinned, "linux/arm64")
	if err != nil || image.Target().Digest != fixture.manifest.Digest {
		t.Fatalf("container image = %v, %v", image, err)
	}

	if err := fixture.store.Delete(ctx, fixture.layer.Digest); err != nil {
		t.Fatal(err)
	}
	named, err := reference.ParseDockerRef("synthetic" + pinned)
	if err != nil {
		t.Fatal(err)
	}
	if image, err := backend.localImageByDigest(ctx, named, "linux/arm64"); !errdefs.IsNotFound(err) {
		t.Fatalf("incomplete image = %v, %v; want not found so it is pulled", image, err)
	}
}
