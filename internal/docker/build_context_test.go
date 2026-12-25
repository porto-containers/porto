package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestBuildContextExtractionRejectsEscapePathsAndLinks(t *testing.T) {
	for _, header := range []*tar.Header{
		{Name: "../outside", Mode: 0o644, Typeflag: tar.TypeReg},
		{Name: "/outside", Mode: 0o644, Typeflag: tar.TypeReg},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/outside"},
		{Name: "link", Typeflag: tar.TypeLink, Linkname: "../outside"},
		{Name: "device", Typeflag: tar.TypeChar},
	} {
		t.Run(header.Name+header.Linkname, func(t *testing.T) {
			var data bytes.Buffer
			writer := tar.NewWriter(&data)
			if err := writer.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if err := extractDockerBuildContext(context.Background(), t.TempDir(), &data); err == nil {
				t.Fatal("unsafe build archive was accepted")
			}
		})
	}
}

func TestBuildContextExtractionPreservesRegularFilesWithoutGlobalPaths(t *testing.T) {
	var data bytes.Buffer
	writer := tar.NewWriter(&data)
	contents := "synthetic build fixture\n"
	if err := writer.WriteHeader(&tar.Header{Name: "nested/fixture", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(contents))}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(contents)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := extractDockerBuildContext(context.Background(), directory, &data); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(filepath.Join(directory, "nested", "fixture"))
	if err != nil || string(stored) != contents {
		t.Fatalf("extracted fixture = %q, error=%v", stored, err)
	}
}

func TestBuildContextExtractionKeepsPermissionsForNonRootImages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not store Unix permissions")
	}
	var data bytes.Buffer
	writer := tar.NewWriter(&data)
	for _, header := range []*tar.Header{
		{Name: "app/", Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: "shared/", Mode: 0o775, Typeflag: tar.TypeDir},
		{Name: "readonly/", Mode: 0o555, Typeflag: tar.TypeDir},
		{Name: "private/", Mode: 0o700, Typeflag: tar.TypeDir},
		{Name: "readonly/file", Mode: 0o444, Typeflag: tar.TypeReg},
		{Name: "shared/file", Mode: 0o666, Typeflag: tar.TypeReg},
		{Name: "implicit/nested/file", Mode: 0o644, Typeflag: tar.TypeReg},
	} {
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := extractDockerBuildContext(context.Background(), directory, &data); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{
		"app":                  0o755,
		"shared":               0o775,
		"readonly":             0o755, // the owner keeps write access for cleanup
		"private":              0o700,
		"readonly/file":        0o444,
		"shared/file":          0o666,
		"implicit":             0o755,
		"implicit/nested":      0o755,
		"implicit/nested/file": 0o644,
	} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s mode = %o, want %o", name, got, want)
		}
	}
}
