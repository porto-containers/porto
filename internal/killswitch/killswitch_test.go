package killswitch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/porto-containers/porto/internal/app"
)

type fakeRunner struct {
	mu    sync.Mutex
	paths map[string]string
	runs  []fakeRun
	run   func(name string, args []string) (CommandOutput, error)
}

type fakeRun struct {
	name string
	args []string
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	path, ok := f.paths[name]
	if !ok {
		return "", errors.New("not found")
	}
	return path, nil
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (CommandOutput, error) {
	f.mu.Lock()
	f.runs = append(f.runs, fakeRun{name: name, args: append([]string(nil), args...)})
	run := f.run
	f.mu.Unlock()
	if run != nil {
		return run(name, args)
	}
	return CommandOutput{}, nil
}

func (f *fakeRunner) recordedRuns() []fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRun(nil), f.runs...)
}

type fakeInstaller struct {
	calls int
	err   error
}

func (f *fakeInstaller) Install(context.Context) error {
	f.calls++
	return f.err
}

func TestSnapshotReturnsEmptyPortSlices(t *testing.T) {
	manager := newManager("darwin", &fakeRunner{}, &fakeInstaller{}, func() (string, error) {
		return t.TempDir(), nil
	})

	status := manager.Snapshot()
	if status.UserPorts == nil || status.SyncedPorts == nil || status.EffectivePorts == nil {
		t.Fatalf("port slices = %#v, %#v, %#v; want non-nil empty slices", status.UserPorts, status.SyncedPorts, status.EffectivePorts)
	}
}

func TestManagedPortsIncludesOnlyActiveProcesses(t *testing.T) {
	projects := []app.Project{
		{Name: "running", Status: "running", PID: 101, Port: 41002},
		{Name: "duplicate", Status: "running", PID: 102, Port: 41002},
		{Name: "starting", Status: "starting", PID: 106, Port: 41005},
		{Name: "stopped", Status: "stopped", PID: 0, Port: 41003},
		{Name: "crashed", Status: "crashed", PID: 107, Port: 41006},
		{Name: "stale", Status: "running", PID: 0, Port: 41004},
		{Name: "daemon", Status: "running", PID: 103, Port: 37623},
		{Name: "router", Status: "running", PID: 104, Port: 37680},
		{Name: "second", Status: "running", PID: 105, Port: 41001},
	}

	got := ManagedPorts(projects)
	want := []int{41001, 41002, 41005}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ports = %v, want %v", got, want)
	}
}

func TestSyncUsesStdoutJSONAndKeepsStderrSeparate(t *testing.T) {
	runner := &fakeRunner{
		paths: map[string]string{"killswitchctl": "/Users/test/bin/killswitchctl"},
		run: func(_ string, _ []string) (CommandOutput, error) {
			return CommandOutput{
				Stdout: []byte(`{"version":"1.4.0","autoKillEnabled":true,"userPorts":[3000],"integrationPorts":{"porto":[41001,41002]},"effectivePorts":[3000,41001,41002]}`),
				Stderr: []byte("AppKit warning that must not corrupt JSON"),
			}, nil
		},
	}
	manager := newManager("darwin", runner, &fakeInstaller{}, func() (string, error) {
		return "/Users/test", nil
	})

	status, err := manager.Sync(context.Background(), []int{41002, 41001, 41002})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if status.State != "ready" || status.Version != "1.4.0" {
		t.Fatalf("status = %+v", status)
	}
	if status.AutoKillEnabled == nil || !*status.AutoKillEnabled {
		t.Fatalf("auto-kill status = %v", status.AutoKillEnabled)
	}
	if !reflect.DeepEqual(status.SyncedPorts, []int{41001, 41002}) {
		t.Fatalf("synced ports = %v", status.SyncedPorts)
	}
	wantRun := fakeRun{
		name: "/Users/test/bin/killswitchctl",
		args: []string{"dev-cleanup", "sync-ports", "--source", sourceName, "--ports", "41001,41002", "--json"},
	}
	if got := runner.recordedRuns(); !reflect.DeepEqual(got, []fakeRun{wantRun}) {
		t.Fatalf("runs = %+v, want %+v", got, []fakeRun{wantRun})
	}
}

func TestSyncPassesExplicitEmptyPortsToClearSource(t *testing.T) {
	runner := &fakeRunner{
		paths: map[string]string{"killswitchctl": "killswitchctl"},
		run: func(_ string, _ []string) (CommandOutput, error) {
			return CommandOutput{
				Stdout: []byte(`{"version":"1.4.0","autoKillEnabled":false,"userPorts":[],"integrationPorts":{},"effectivePorts":[]}`),
			}, nil
		},
	}
	manager := newManager("darwin", runner, &fakeInstaller{}, func() (string, error) {
		return "/Users/test", nil
	})

	if _, err := manager.Sync(context.Background(), nil); err != nil {
		t.Fatalf("clear sync: %v", err)
	}
	got := runner.recordedRuns()
	if len(got) != 1 {
		t.Fatalf("runs = %+v", got)
	}
	wantArgs := []string{"dev-cleanup", "sync-ports", "--source", sourceName, "--ports", "", "--json"}
	if !reflect.DeepEqual(got[0].args, wantArgs) {
		t.Fatalf("args = %q, want %q", got[0].args, wantArgs)
	}
}

func TestCleanupParsesSharedEngineResult(t *testing.T) {
	runner := &fakeRunner{
		paths: map[string]string{"killswitchctl": "killswitchctl"},
		run: func(_ string, _ []string) (CommandOutput, error) {
			return CommandOutput{
				Stdout: []byte(`{"version":"1.4.0","autoKillEnabled":true,"candidateCount":2,"killedCount":1,"killedProcesses":[{"pid":123,"command":"node vite","runtime":"node","ageHours":13.5}]}`),
			}, nil
		},
	}
	manager := newManager("darwin", runner, &fakeInstaller{}, func() (string, error) {
		return "/Users/test", nil
	})

	result, err := manager.Cleanup(context.Background())
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if !result.AutoKillEnabled || result.CandidateCount != 2 || result.KilledCount != 1 || len(result.KilledProcesses) != 1 || result.KilledProcesses[0].PID != 123 {
		t.Fatalf("result = %+v", result)
	}
}

const readyJSON = `{"version":"1.4.0","autoKillEnabled":true,"userPorts":[],"integrationPorts":{},"effectivePorts":[]}`

func readyRunner() *fakeRunner {
	return &fakeRunner{paths: map[string]string{}, run: func(string, []string) (CommandOutput, error) {
		return CommandOutput{Stdout: []byte(readyJSON)}, nil
	}}
}

func writeExecutable(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("synthetic"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// locatedManager has an isolated home, state folder and system location.
func locatedManager(t *testing.T, installer Installer) (manager *Manager, home, system string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits and links are not portable to Windows")
	}
	root := t.TempDir()
	home, system = filepath.Join(root, "home"), filepath.Join(root, "system")
	manager = newManager("darwin", readyRunner(), installer, func() (string, error) { return home, nil })
	manager.systemPaths = []string{filepath.Join(system, "killswitchctl"), filepath.Join(system, "KillSwitch.app")}
	manager.Configure("", filepath.Join(root, "state"))
	return manager, home, system
}

type installerFunc func() error

func (f installerFunc) Install(context.Context) error { return f() }

func TestInstallRecordsPortoOwnershipAndAllowsUpdates(t *testing.T) {
	calls := 0
	var home string
	manager, home, _ := locatedManager(t, installerFunc(func() error {
		calls++
		writeExecutable(t, filepath.Join(home, "bin", "killswitchctl"))
		return nil
	}))
	for range 2 {
		status, err := manager.Install(context.Background(), false)
		if err != nil || !status.Installed || status.Version != "1.4.0" || status.ManagedBy != ManagedByPorto {
			t.Fatalf("status = %+v, err = %v", status, err)
		}
	}
	if calls != 2 {
		t.Fatalf("installer calls = %d", calls)
	}
}

func TestExistingInstallationIsUsedButNeverOverwritten(t *testing.T) {
	installer := &fakeInstaller{}
	manager, home, system := locatedManager(t, installer)
	external := writeExecutable(t, filepath.Join(system, "killswitchctl"))
	status, err := manager.Sync(context.Background(), []int{41001})
	if err != nil || status.BinaryPath != external || status.ManagedBy != ManagedByExternal || status.Adoptable {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	for _, adopt := range []bool{false, true} {
		if _, err := manager.Install(context.Background(), adopt); !errors.Is(err, ErrExternal) {
			t.Fatalf("adopt=%t error = %v", adopt, err)
		}
	}
	if err := os.Remove(external); err != nil {
		t.Fatal(err)
	}

	script := writeExecutable(t, filepath.Join(home, "bin", "killswitchctl"))
	if status := manager.DisabledStatus(); status.BinaryPath != script || !status.Adoptable {
		t.Fatalf("status = %+v", status)
	}
	if _, err := manager.Install(context.Background(), false); !errors.Is(err, ErrExternal) || installer.calls != 0 {
		t.Fatalf("calls = %d, error = %v", installer.calls, err)
	}
	if status, err := manager.Install(context.Background(), true); err != nil || installer.calls != 1 || status.ManagedBy != ManagedByPorto {
		t.Fatalf("adopted status = %+v, calls = %d, err = %v", status, installer.calls, err)
	}
}

func TestExistingAppRunsHeadlessThroughLink(t *testing.T) {
	manager, _, system := locatedManager(t, &fakeInstaller{})
	binary := writeExecutable(t, filepath.Join(system, "KillSwitch.app", "Contents", "MacOS", "KillSwitch"))
	status, err := manager.Probe(context.Background())
	if err != nil || filepath.Base(status.BinaryPath) != "killswitchctl" {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	if target, err := os.Readlink(status.BinaryPath); err != nil || target != binary {
		t.Fatalf("link target = %q, err = %v", target, err)
	}
}

func TestConfiguredPathIsAuthoritative(t *testing.T) {
	installer := &fakeInstaller{}
	manager, _, system := locatedManager(t, installer)
	writeExecutable(t, filepath.Join(system, "killswitchctl"))
	_, stateDir := manager.location()
	custom := t.TempDir()

	moved := writeExecutable(t, filepath.Join(custom, "first", "KillSwitch"))
	for _, target := range []string{moved, writeExecutable(t, filepath.Join(custom, "second", "KillSwitch"))} {
		manager.Configure(target, stateDir)
		status, err := manager.Probe(context.Background())
		if err != nil || status.ManagedBy != ManagedByExternal {
			t.Fatalf("status = %+v, err = %v", status, err)
		}
		if linked, err := os.Readlink(status.BinaryPath); err != nil || linked != target {
			t.Fatalf("link target = %q, want %q, err = %v", linked, target, err)
		}
	}
	for _, path := range []string{filepath.Join(custom, "missing", "killswitchctl"), writeExecutable(t, filepath.Join(custom, "wrapper")), custom} {
		manager.Configure(path, stateDir)
		if _, err := manager.Probe(context.Background()); err == nil || !strings.Contains(err.Error(), "configured KillSwitch path") {
			t.Fatalf("path %s error = %v", path, err)
		}
		if _, err := manager.Install(context.Background(), true); !errors.Is(err, ErrExternal) {
			t.Fatalf("path %s install error = %v", path, err)
		}
	}
	if installer.calls != 0 {
		t.Fatalf("installer calls = %d", installer.calls)
	}
}

func TestRequestSyncCoalescesToLatestPorts(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	twoRuns := make(chan struct{})
	var runCount int
	var runMu sync.Mutex
	runner := &fakeRunner{
		paths: map[string]string{"killswitchctl": "killswitchctl"},
		run: func(_ string, args []string) (CommandOutput, error) {
			runMu.Lock()
			runCount++
			current := runCount
			runMu.Unlock()
			if current == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			if current == 2 {
				close(twoRuns)
			}
			ports := args[5]
			return CommandOutput{
				Stdout: []byte(`{"version":"1.4.0","autoKillEnabled":true,"userPorts":[],"integrationPorts":{"porto":[` + ports + `]},"effectivePorts":[` + ports + `]}`),
			}, nil
		},
	}
	manager := newManager("darwin", runner, &fakeInstaller{}, func() (string, error) {
		return "/Users/test", nil
	})

	manager.RequestSync([]int{41001}, nil)
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		t.Fatal("first sync did not start")
	}
	manager.RequestSync([]int{41002}, nil)
	close(releaseFirst)
	select {
	case <-twoRuns:
	case <-time.After(time.Second):
		t.Fatal("latest sync did not run")
	}

	runs := runner.recordedRuns()
	if len(runs) != 2 || runs[1].args[5] != "41002" {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestUnsupportedPlatformDoesNotInvokeRunner(t *testing.T) {
	runner := &fakeRunner{paths: map[string]string{"killswitchctl": "killswitchctl"}}
	manager := newManager("linux", runner, &fakeInstaller{}, func() (string, error) {
		return "/home/test", nil
	})

	status, err := manager.Probe(context.Background())
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("error = %v", err)
	}
	if status.State != "unsupported" || len(runner.recordedRuns()) != 0 {
		t.Fatalf("status = %+v, runs = %+v", status, runner.recordedRuns())
	}
}

func TestDisabledStatusClearsStaleInstallationDetails(t *testing.T) {
	runner := &fakeRunner{
		paths: map[string]string{"killswitchctl": "killswitchctl"},
		run: func(_ string, _ []string) (CommandOutput, error) {
			return CommandOutput{
				Stdout: []byte(`{"version":"1.4.0","autoKillEnabled":true,"userPorts":[],"integrationPorts":{},"effectivePorts":[]}`),
			}, nil
		},
	}
	manager := newManager("darwin", runner, &fakeInstaller{}, func() (string, error) {
		return t.TempDir(), nil
	})
	if _, err := manager.Sync(context.Background(), nil); err != nil {
		t.Fatalf("sync: %v", err)
	}

	delete(runner.paths, "killswitchctl")
	status := manager.DisabledStatus()
	if status.Installed || status.BinaryPath != "" {
		t.Fatalf("disabled status kept stale installation details: %+v", status)
	}
}

func TestScriptInstallerUsesMainSourceAndRemovesTemporaryFile(t *testing.T) {
	var installerPath string
	runner := &fakeRunner{
		paths: map[string]string{
			"curl": "/usr/bin/curl",
			"bash": "/bin/bash",
			"env":  "/usr/bin/env",
		},
		run: func(name string, args []string) (CommandOutput, error) {
			switch name {
			case "/usr/bin/curl":
				for index, arg := range args {
					if arg == "--output" && index+1 < len(args) {
						installerPath = args[index+1]
						break
					}
				}
				if installerPath == "" {
					t.Fatal("curl output path was not provided")
				}
				if args[len(args)-1] != "https://raw.githubusercontent.com/mbianchidev/kill-switch/main/install.sh" {
					t.Fatalf("installer URL = %q", args[len(args)-1])
				}
				if err := os.WriteFile(installerPath, []byte("#!/bin/bash\n"), 0o600); err != nil {
					t.Fatalf("write fake installer: %v", err)
				}
			case "/usr/bin/env":
				want := []string{"KILLSWITCH_INSTALL_MODE=release", "/bin/bash", installerPath}
				if !reflect.DeepEqual(args, want) {
					t.Fatalf("installer args = %q, want %q", args, want)
				}
				if _, err := os.Stat(installerPath); err != nil {
					t.Fatalf("installer file unavailable during execution: %v", err)
				}
			default:
				t.Fatalf("unexpected command %q", name)
			}
			return CommandOutput{}, nil
		},
	}

	if err := (&ScriptInstaller{runner: runner, url: installScriptURL}).Install(context.Background()); err != nil {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(installerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary installer still exists: %v", err)
	}
}
