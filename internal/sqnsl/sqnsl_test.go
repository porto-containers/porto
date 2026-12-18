package sqnsl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/app"
)

const fakeDaemonVariable = "PORTO_TEST_FAKE_SQNSL"

// TestMain lets the test binary stand in for a real sqnsl executable.
func TestMain(m *testing.M) {
	if os.Getenv(fakeDaemonVariable) != "" && len(os.Args) == 2 {
		if err := runFakeBinary(os.Args[1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func runFakeBinary(command string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	directory := filepath.Join(home, ".sql-not-so-lite")
	pidPath := filepath.Join(directory, "sqnsl.pid")
	if command == "stop" {
		data, err := os.ReadFile(pidPath)
		if err != nil {
			return err
		}
		pid, err := strconv.Atoi(string(data))
		if err != nil {
			return err
		}
		process, err := os.FindProcess(pid)
		if err != nil {
			return err
		}
		return process.Signal(syscall.SIGTERM)
	}
	configuration, err := os.ReadFile(filepath.Join(directory, "config.toml"))
	if err != nil {
		return err
	}
	value := func(key string) string {
		match := regexp.MustCompile(`(?m)^` + key + ` = "?([^"\n]*)"?$`).FindSubmatch(configuration)
		if match == nil {
			return ""
		}
		return string(match[1])
	}
	token, err := os.ReadFile(value("auth_token_file"))
	if err != nil {
		return err
	}
	if os.Getenv("SQNSL_BIND_ADDRESS") != "" {
		return errors.New("inherited the user's SQNSL overrides")
	}
	if err := os.WriteFile(filepath.Join(directory, "databases", "catalog.sqlite"), nil, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	server := &http.Server{Addr: value("bind_address") + ":" + value("http_port"), Handler: newFakeDaemon(string(token))}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	go func() {
		<-signals
		_ = server.Close()
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type fakeDaemon struct {
	*http.ServeMux
	mu         sync.Mutex
	scans      [][]string
	names      []string
	discovered []map[string]any
	busy       int
}

func newFakeDaemon(token string) *fakeDaemon {
	daemon := &fakeDaemon{ServeMux: http.NewServeMux(), discovered: []map[string]any{}}
	reply := func(w http.ResponseWriter, status int, value any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	}
	handle := func(pattern string, handler func(http.ResponseWriter, *http.Request)) {
		daemon.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
				reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
			daemon.mu.Lock()
			defer daemon.mu.Unlock()
			handler(w, r)
		})
	}
	daemon.HandleFunc("GET /api/auth", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]bool{"required": token != ""})
	})
	handle("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"status": "ok", "version": "0.1.1"})
	})
	handle("POST /api/scan", func(w http.ResponseWriter, r *http.Request) {
		if daemon.busy > 0 {
			daemon.busy--
			reply(w, http.StatusConflict, map[string]string{"error": "scan already in progress"})
			return
		}
		var request struct{ Paths []string }
		_ = json.NewDecoder(r.Body).Decode(&request)
		daemon.scans = append(daemon.scans, request.Paths)
		reply(w, http.StatusOK, map[string]int{"scanned": len(request.Paths)})
	})
	handle("GET /api/databases", func(w http.ResponseWriter, _ *http.Request) {
		list := []map[string]any{}
		for _, name := range daemon.names {
			list = append(list, map[string]any{"Name": name, "Path": "/data/" + name + ".sqlite", "SizeBytes": 10, "TableCount": 2})
		}
		reply(w, http.StatusOK, list)
	})
	handle("POST /api/databases", func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&request)
		if slices.Contains(daemon.names, request.Name) {
			reply(w, http.StatusBadRequest, map[string]string{"error": "database already exists"})
			return
		}
		daemon.names = append(daemon.names, request.Name)
		reply(w, http.StatusCreated, map[string]any{"Name": request.Name, "Path": "/data/" + request.Name + ".sqlite"})
	})
	handle("DELETE /api/databases/{name}", func(w http.ResponseWriter, r *http.Request) {
		index := slices.Index(daemon.names, r.PathValue("name"))
		if index < 0 {
			reply(w, http.StatusNotFound, map[string]string{"error": "database not found"})
			return
		}
		daemon.names = slices.Delete(daemon.names, index, index+1)
		reply(w, http.StatusOK, map[string]bool{"success": true})
	})
	handle("GET /api/discovered", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, daemon.discovered) })
	handle("GET /api/discovered/{id}/schema", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, []map[string]any{{"Name": "items", "RowCount": 3, "Columns": []map[string]any{{"Name": "id", "Type": "INTEGER", "PrimaryKey": true}}}})
	})
	return daemon
}

type fakeRunner struct {
	paths    map[string]string
	versions map[string]string
}

func (f fakeRunner) LookPath(name string) (string, error) {
	if path := f.paths[name]; path != "" {
		return path, nil
	}
	return "", errors.New("not found")
}

func (f fakeRunner) Run(_ context.Context, name string, _ ...string) ([]byte, error) {
	version, ok := f.versions[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return []byte("sql-not-so-lite " + version + "\n"), nil
}

// testManager has no daemon at the default address and fails if it installs.
func testManager(t *testing.T, runner Runner) *Manager {
	t.Helper()
	manager := NewManager(filepath.Join(t.TempDir(), "state"), runner)
	manager.defaultEndpoint = "http://127.0.0.1:1"
	manager.install = func(context.Context, string) error {
		t.Error("unexpected installation")
		return errors.New("unexpected installation")
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	return manager
}

func managedManager(t *testing.T) *Manager {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("sqnsl has no Windows build")
	}
	t.Setenv(fakeDaemonVariable, "1")
	t.Setenv("SQNSL_BIND_ADDRESS", "0.0.0.0")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return testManager(t, fakeRunner{paths: map[string]string{"sqnsl": executable}, versions: map[string]string{executable: "0.1.1"}})
}

func TestIdleWithoutSQLiteOrDaemon(t *testing.T) {
	manager := testManager(t, fakeRunner{})
	result, err := manager.Sync(context.Background(), []app.Project{{Name: "app", Path: t.TempDir()}, {Name: "removed", Path: filepath.Join(t.TempDir(), "missing")}})
	if err != nil || len(result.ProjectPaths) != 0 || manager.Status().State != "idle" {
		t.Fatalf("result=%+v status=%+v err=%v", result, manager.Status(), err)
	}
	inventory, err := manager.List(context.Background(), nil)
	if err != nil || inventory.Status.State != "idle" || len(inventory.Databases) != 0 {
		t.Fatalf("inventory=%+v err=%v", inventory, err)
	}
}

func TestExistingDaemonIsUsedAndNeverStopped(t *testing.T) {
	project := sqliteProject(t)
	daemon := newFakeDaemon("")
	daemon.busy = 1
	daemon.names = []string{"catalog", "notes"}
	daemon.discovered = []map[string]any{
		{"id": 4, "name": "app", "source_path": filepath.Join(project, "app.db"), "available": true},
		{"id": 5, "name": "browser", "source_path": "/elsewhere/history.db", "available": true},
		{"id": 6, "name": "copy", "source_path": filepath.Join(project, "copy.db"), "is_replica": true},
		{"id": 7, "name": "notes", "source_path": "/data/notes.sqlite", "available": true},
	}
	server := httptest.NewServer(daemon)
	defer server.Close()
	manager := testManager(t, fakeRunner{})
	manager.defaultEndpoint = server.URL
	projects := []app.Project{{Name: "shop", Path: project}}

	result, err := manager.Sync(context.Background(), projects)
	if err != nil {
		t.Fatal(err)
	}
	if len(daemon.scans) != 1 || !slices.Equal(daemon.scans[0], []string{project}) || !strings.Contains(result.Output, "Found 1") {
		t.Fatalf("scans=%v result=%+v", daemon.scans, result)
	}
	if status := manager.Status(); status.ManagedBy != ManagedByExternal || status.Endpoint != server.URL || status.State != "ready" {
		t.Fatalf("status=%+v", status)
	}
	inventory, err := manager.List(context.Background(), projects)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, database := range inventory.Databases {
		ids = append(ids, database.ID)
	}
	if !slices.Equal(ids, []string{"discovered:4", "managed:notes"}) || inventory.Databases[0].Project != "shop" {
		t.Fatalf("databases=%+v", inventory.Databases)
	}
	tables, err := manager.Schema(context.Background(), "discovered:4")
	if err != nil || len(tables) != 1 || tables[0].RowCount != 3 || !tables[0].Columns[0].PrimaryKey {
		t.Fatalf("tables=%+v err=%v", tables, err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := newClient(server.URL, "").version(context.Background()); err != nil {
		t.Fatalf("existing daemon was stopped: %v", err)
	}
}

func TestExistingDaemonRequiresItsToken(t *testing.T) {
	token := strings.Repeat("t", 32)
	server := httptest.NewServer(newFakeDaemon(token))
	defer server.Close()
	manager := testManager(t, fakeRunner{})
	manager.defaultEndpoint = server.URL
	if _, err := manager.Create(context.Background(), "notes"); !errors.Is(err, ErrTokenRequired) {
		t.Fatalf("missing token error = %v", err)
	}
	path := filepath.Join(t.TempDir(), "token")
	for _, value := range []string{strings.Repeat("x", 32), token + "\n"} {
		accepted := strings.TrimSpace(value) == token
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		manager.Configure(Options{URL: server.URL, TokenFile: path})
		_, err := manager.Create(context.Background(), "notes")
		if accepted != (err == nil) || (!accepted && !errors.Is(err, ErrTokenRequired)) {
			t.Fatalf("accepted=%t err=%v", accepted, err)
		}
	}
}

func TestConfiguredDaemonIsNeverReplaced(t *testing.T) {
	manager := testManager(t, fakeRunner{paths: map[string]string{"sqnsl": "/usr/bin/sqnsl"}, versions: map[string]string{"/usr/bin/sqnsl": "0.1.1"}})
	manager.Configure(Options{URL: "http://127.0.0.1:1"})
	if _, err := manager.Create(context.Background(), "notes"); err == nil || !strings.Contains(err.Error(), "configured sql-not-so-lite daemon is unavailable") {
		t.Fatalf("error = %v", err)
	}
	if manager.hasManagedState() {
		t.Fatal("a managed daemon was started")
	}
}

func TestUnrelatedServiceOnDefaultAddressIsIgnored(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"hello":"world"}`)) }))
	defer server.Close()
	manager := testManager(t, fakeRunner{})
	manager.defaultEndpoint = server.URL
	inventory, err := manager.List(context.Background(), nil)
	if err != nil || inventory.Status.State != "idle" {
		t.Fatalf("inventory=%+v err=%v", inventory, err)
	}
}

func TestManagedDaemonLifecycle(t *testing.T) {
	manager := managedManager(t)
	ctx := context.Background()
	created, err := manager.Create(ctx, "notes")
	if err != nil || created.ID != "managed:notes" {
		t.Fatalf("created=%+v err=%v", created, err)
	}
	status := manager.Status()
	if status.ManagedBy != ManagedByPorto || !strings.HasPrefix(status.Endpoint, "http://127.0.0.1:") {
		t.Fatalf("status=%+v", status)
	}
	for _, path := range []string{manager.tokenPath(), filepath.Join(manager.managedDirectory(), "config.toml")} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s is not private: %v %v", path, info, err)
		}
	}
	if err := manager.Delete(ctx, "missing"); HTTPStatus(err) != http.StatusNotFound {
		t.Fatalf("missing database error = %v", err)
	}
	if err := manager.Delete(ctx, "notes"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if _, err := newClient(status.Endpoint, "").authRequired(ctx); err == nil {
		t.Fatal("managed daemon still runs after disconnecting")
	}
	inventory, err := manager.List(ctx, nil)
	if err != nil || inventory.Status.ManagedBy != ManagedByPorto {
		t.Fatalf("managed daemon was not resumed: %+v %v", inventory, err)
	}
}

func TestManagedDaemonReplacesItsOwnOrphan(t *testing.T) {
	manager := managedManager(t)
	ctx := context.Background()
	if _, err := manager.Create(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	orphan := manager.current.daemon
	manager.current = nil // Simulates a Porto crash.
	if _, err := manager.Create(ctx, "second"); err != nil {
		_ = orphan.stop()
		t.Fatal(err)
	}
	select {
	case <-orphan.done:
	case <-time.After(5 * time.Second):
		_ = orphan.stop()
		t.Fatal("orphaned daemon kept running beside its replacement")
	}
}

func TestListReportsFailureWithoutRetryingEveryPoll(t *testing.T) {
	manager := testManager(t, fakeRunner{})
	manager.Configure(Options{URL: "http://127.0.0.1:1"})
	_, first := manager.List(context.Background(), nil)
	_, second := manager.List(context.Background(), nil)
	if first == nil || first != second {
		t.Fatalf("first=%v second=%v", first, second)
	}
	manager.Configure(Options{})
	if _, err := manager.List(context.Background(), nil); err != nil {
		t.Fatalf("failure survived reconfiguration: %v", err)
	}
}

func TestResolveBinaryPrefersUsableExistingInstallation(t *testing.T) {
	versions := map[string]string{"/custom/sqnsl": "dev", "/old/sqnsl": "0.0.3", "/new/sqnsl": "v0.2.0"}
	resolve := func(found, configured string) (string, bool, error) {
		manager := NewManager(t.TempDir(), fakeRunner{paths: map[string]string{"sqnsl": found}, versions: versions})
		installed := false
		manager.install = func(context.Context, string) error { installed = true; return nil }
		path, err := manager.resolveBinary(context.Background(), Options{Path: configured})
		return path, installed, err
	}
	if path, installed, err := resolve("/new/sqnsl", ""); err != nil || path != "/new/sqnsl" || installed {
		t.Fatalf("existing: %s %t %v", path, installed, err)
	}
	if path, installed, err := resolve("/old/sqnsl", ""); err != nil || !installed || !strings.HasSuffix(path, filepath.Join("bin", Version, "sqnsl")) {
		t.Fatalf("outdated: %s %t %v", path, installed, err)
	}
	if path, _, err := resolve("", "/custom/sqnsl"); err != nil || path != "/custom/sqnsl" {
		t.Fatalf("configured source build: %s %v", path, err)
	}
	if _, installed, err := resolve("/new/sqnsl", "/old/sqnsl"); err == nil || installed {
		t.Fatalf("configured outdated binary was replaced: installed=%t err=%v", installed, err)
	}
	if _, installed, err := resolve("/new/sqnsl", "/missing/sqnsl"); err == nil || installed {
		t.Fatalf("configured missing binary was replaced: installed=%t err=%v", installed, err)
	}
}

func TestExtractBinaryVerifiesDigest(t *testing.T) {
	var archive bytes.Buffer
	compressed := gzip.NewWriter(&archive)
	entries := tar.NewWriter(compressed)
	for _, name := range []string{"README.md", "sqnsl"} {
		if err := entries.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: 4, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := entries.Write([]byte("body")); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(entries.Close(), compressed.Close()); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "bin", "sqnsl")
	if err := extractBinary(bytes.NewReader(archive.Bytes()), strings.Repeat("0", 64), destination); err == nil {
		t.Fatal("unverified archive was accepted")
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unverified binary was written: %v", err)
	}
	sum := sha256.Sum256(archive.Bytes())
	if err := extractBinary(bytes.NewReader(archive.Bytes()), hex.EncodeToString(sum[:]), destination); err != nil {
		t.Fatal(err)
	}
	entriesLeft, err := os.ReadDir(filepath.Dir(destination))
	if err != nil || len(entriesLeft) != 1 {
		t.Fatalf("temporary files remain: %v %v", entriesLeft, err)
	}
}

func TestNormalizeURL(t *testing.T) {
	for value, want := range map[string]string{
		"": "", " http://127.0.0.1:9147/ ": "http://127.0.0.1:9147", "http://localhost:1": "http://localhost:1", "https://db.example": "https://db.example",
	} {
		if got, err := NormalizeURL(value); err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v", value, got, err)
		}
	}
	for _, value := range []string{"localhost:9147", "ftp://localhost", "http://db.example", "http://user:pass@localhost", "http://localhost/api", "http://localhost?x=1"} {
		if got, err := NormalizeURL(value); err == nil {
			t.Errorf("NormalizeURL(%q) accepted %q", value, got)
		}
	}
}

func TestRejectsUnsafeNamesAndIDs(t *testing.T) {
	manager := testManager(t, fakeRunner{})
	for _, name := range []string{"", "../x", "a/b", "-a", "catalog", "Catalog", strings.Repeat("a", 65)} {
		if _, err := manager.Create(context.Background(), name); !errors.Is(err, ErrInvalid) {
			t.Errorf("Create(%q) = %v", name, err)
		}
		if err := manager.Delete(context.Background(), name); !errors.Is(err, ErrInvalid) {
			t.Errorf("Delete(%q) = %v", name, err)
		}
	}
	for _, id := range []string{"", "managed:../x", "managed:catalog", "discovered:x", "discovered:0", "other:1"} {
		if _, err := manager.Schema(context.Background(), id); !errors.Is(err, ErrInvalid) {
			t.Errorf("Schema(%q) = %v", id, err)
		}
	}
}
