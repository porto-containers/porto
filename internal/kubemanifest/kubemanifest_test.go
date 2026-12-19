package kubemanifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDownloadVerifiesPinnedDigest(t *testing.T) {
	const body = "kind: Synthetic\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/release.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	sum := sha256.Sum256([]byte(body))
	for _, digest := range []string{"", hex.EncodeToString(sum[:])} {
		if data, err := Download(context.Background(), server.URL+"/release.yaml", digest); err != nil || string(data) != body {
			t.Fatalf("digest %q: %q, %v", digest, data, err)
		}
	}
	if _, err := Download(context.Background(), server.URL+"/release.yaml", strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("tampered manifest error = %v", err)
	}
	if _, err := Download(context.Background(), server.URL+"/missing.yaml", ""); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing manifest error = %v", err)
	}
}

func TestInstallRefusesForeignObjectsBeforeChangingAnything(t *testing.T) {
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "default"}}
	writes := 0
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(foreign).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			writes++
			return nil
		},
	}).Build()
	installer := Installer{OwnerLabel: "fixture.porto.dev/owner", FieldOwner: "fixture"}
	const first = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: first, namespace: default}\n"
	err := installer.Install(context.Background(), c, []byte(first+"---\n"+strings.ReplaceAll(first, "first", "second")))
	if err == nil || !strings.Contains(err.Error(), "foreign ConfigMap default/second") || writes != 0 {
		t.Fatalf("error = %v, writes = %d", err, writes)
	}
	if err := installer.Install(context.Background(), c, []byte(first)); err != nil || writes != 1 {
		t.Fatalf("error = %v, writes = %d", err, writes)
	}
	if err := installer.Install(context.Background(), c, []byte("---\n")); err == nil {
		t.Fatal("empty manifest was accepted")
	}
}
