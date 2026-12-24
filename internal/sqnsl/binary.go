package sqnsl

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	// Version is the release Porto installs when no usable sqnsl exists.
	Version = "0.1.1"
	// minimumVersion is the first release with authentication and loopback binds.
	minimumVersion       = "0.1.0"
	maximumArchiveBytes  = 64 << 20
	maximumBinaryBytes   = 128 << 20
	releaseURL           = "https://github.com/synctune-open/sql-not-so-lite/releases/download/v" + Version + "/"
	manualInstallMessage = "install it from https://github.com/synctune-open/sql-not-so-lite"
)

var releaseDigests = map[string]string{
	"darwin_amd64": "1f517c4a1a0a407b609f1ed946e3d4ebdc8841f6eca57efab5c0f8aeb5d158d9",
	"darwin_arm64": "6f5da6762dbe187cd6709887c0857130c9747126fa803df24b94cf9e5ce663de",
	"linux_amd64":  "fea94db777759174abc67ab8036042f3dc9294da40949f9a40874a1a1eef66db",
	"linux_arm64":  "b1811d840b879ab8f8378a311bb74ce5eaf99489ed0453f2176d7f783dd9acac",
}

func (m *Manager) installedPath() string {
	return filepath.Join(m.stateDir, "bin", Version, "sqnsl")
}

// resolveBinary prefers an sqnsl the user already has, and only installs a
// private pinned copy when none is usable. It never changes the user's copy.
func (m *Manager) resolveBinary(ctx context.Context, options Options) (string, error) {
	if options.Path != "" {
		version, err := m.binaryVersion(ctx, options.Path)
		if err != nil {
			return "", fmt.Errorf("configured sqnsl binary %s is not usable: %w", options.Path, err)
		}
		// Source builds report "dev"; an explicit path is trusted to be current.
		if semver.IsValid("v"+version) && !supportedVersion(version) {
			return "", fmt.Errorf("configured sqnsl binary %s is version %s; %s or later is required", options.Path, version, minimumVersion)
		}
		return options.Path, nil
	}
	candidates := []string{"/opt/homebrew/bin/sqnsl", "/usr/local/bin/sqnsl", "/usr/bin/sqnsl"}
	if path, err := m.runner.LookPath("sqnsl"); err == nil {
		candidates = append([]string{path}, candidates...)
	}
	for _, candidate := range candidates {
		if version, err := m.binaryVersion(ctx, candidate); err == nil && supportedVersion(version) {
			return candidate, nil
		}
	}
	installed := m.installedPath()
	if info, err := os.Stat(installed); err == nil && info.Mode().IsRegular() {
		return installed, nil
	}
	m.setStatus(Status{State: "running", Message: "Installing sql-not-so-lite " + Version + "."})
	if err := m.install(ctx, installed); err != nil {
		return "", fmt.Errorf("install sql-not-so-lite: %w", err)
	}
	return installed, nil
}

func supportedVersion(version string) bool {
	return semver.IsValid("v"+version) && semver.Compare("v"+version, "v"+minimumVersion) >= 0
}

func (m *Manager) binaryVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	output, err := m.runner.Run(ctx, path, "version")
	if err != nil {
		return "", commandError("sqnsl version", output, err)
	}
	fields := strings.Fields(string(output))
	if len(fields) < 2 || fields[0] != "sql-not-so-lite" {
		return "", errors.New("it did not identify itself as sql-not-so-lite")
	}
	return strings.TrimPrefix(fields[len(fields)-1], "v"), nil
}

func installRelease(ctx context.Context, destination string) error {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	digest, ok := releaseDigests[platform]
	if !ok {
		return fmt.Errorf("no release exists for %s; connect to an existing daemon by URL instead", platform)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, releaseURL+"sql-not-so-lite_"+Version+"_"+platform+".tar.gz", nil)
	if err != nil {
		return err
	}
	response, err := (&http.Client{Timeout: 5 * time.Minute}).Do(request)
	if err != nil {
		return fmt.Errorf("download release: %w; %s", err, manualInstallMessage)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download release: HTTP %s; %s", response.Status, manualInstallMessage)
	}
	return extractBinary(response.Body, digest, destination)
}

// extractBinary verifies the whole archive before anything becomes executable.
func extractBinary(source io.Reader, digest, destination string) (err error) {
	directory := filepath.Dir(destination)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	archive, err := os.CreateTemp(directory, ".archive-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = archive.Close()
		_ = os.Remove(archive.Name())
	}()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(source, maximumArchiveBytes+1))
	if err != nil {
		return fmt.Errorf("download release: %w", err)
	}
	if written > maximumArchiveBytes {
		return errors.New("release archive exceeds 64 MiB")
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("release archive does not match its pinned SHA-256 digest")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	compressed, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("open release archive: %w", err)
	}
	defer compressed.Close()
	entries := tar.NewReader(compressed)
	for {
		header, err := entries.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("release archive does not contain sqnsl")
		}
		if err != nil {
			return fmt.Errorf("read release archive: %w", err)
		}
		if header.Typeflag != tar.TypeReg || strings.TrimPrefix(header.Name, "./") != "sqnsl" {
			continue
		}
		if header.Size > maximumBinaryBytes {
			return errors.New("sqnsl binary exceeds 128 MiB")
		}
		return writeBinary(entries, directory, destination)
	}
}

func writeBinary(source io.Reader, directory, destination string) error {
	file, err := os.CreateTemp(directory, ".sqnsl-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, copyErr := io.Copy(file, source)
	if err := errors.Join(copyErr, file.Chmod(0o700), file.Close()); err != nil {
		return fmt.Errorf("write sqnsl binary: %w", err)
	}
	return os.Rename(file.Name(), destination)
}
