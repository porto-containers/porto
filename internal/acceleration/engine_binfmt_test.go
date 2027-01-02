package acceleration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	syntheticChildPID = "4242"
	syntheticMount    = "%s %s %s / /proc/sys/fs/binfmt_misc rw,relatime - binfmt_misc binfmt_misc rw\n"
)

type syntheticEngine struct {
	t    *testing.T
	root string
}

// newSyntheticEngine lays out a guest whose VM has every handler, and whose engine
// namespace still inherits the VM's mount.
func newSyntheticEngine(t *testing.T, handlers ...string) syntheticEngine {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the binfmt scripts execute inside the Linux guest")
	}
	engine := syntheticEngine{t: t, root: filepath.Join(t.TempDir(), "synthetic guest;$")}
	for _, directory := range []string{engine.vm(), engine.engine(), engine.path("proc/self"), engine.path("proc/sys/kernel"),
		engine.path("run/containerd-rootless"), engine.path("bin")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	engine.write("interpreter", "#!/bin/sh\nexit 99\n")
	engine.write("run/containerd-rootless/child_pid", syntheticChildPID)
	engine.write("proc/sys/kernel/osrelease", "7.0.0-synthetic\n")
	engine.write("proc/self/mountinfo", fmt.Sprintf(syntheticMount, "2", "1", "0:50"))
	engine.inherit()
	engine.write("vm/status", "enabled\n")
	for _, name := range handlers {
		engine.write("vm/"+name, engine.entry("enabled", "POF"))
	}
	return engine
}

func (e syntheticEngine) path(name string) string { return filepath.Join(e.root, name) }
func (e syntheticEngine) vm() string              { return e.path("vm") }
func (e syntheticEngine) engine() string {
	return e.path("proc/" + syntheticChildPID + "/root/proc/sys/fs/binfmt_misc")
}

func (e syntheticEngine) write(name, contents string) {
	e.t.Helper()
	if err := os.WriteFile(e.path(name), []byte(contents), 0o700); err != nil {
		e.t.Fatal(err)
	}
}

func (e syntheticEngine) entry(state, flags string) string {
	return state + "\ninterpreter " + e.path("interpreter") + "\nflags: " + flags + "\noffset 0\nmagic 7f454c46\nmask ffffffff\n"
}

func (e syntheticEngine) inherit() {
	e.write("proc/"+syntheticChildPID+"/mountinfo", fmt.Sprintf(syntheticMount, "3", "2", "0:50"))
}

func (e syntheticEngine) isolate(handlers ...string) {
	e.t.Helper()
	e.write("proc/"+syntheticChildPID+"/mountinfo",
		fmt.Sprintf(syntheticMount, "3", "2", "0:50")+fmt.Sprintf(syntheticMount, "4", "3", "0:58"))
	e.writeEngine("status", "enabled\n")
	e.writeEngine("register", "")
	for _, name := range handlers {
		e.writeEngine(name, e.entry("enabled", "POF"))
	}
}

func (e syntheticEngine) writeEngine(name, contents string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.engine(), name), []byte(contents), 0o700); err != nil {
		e.t.Fatal(err)
	}
}

func (e syntheticEngine) engineHandlers() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.engine())
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Name() != "status" && entry.Name() != "register" {
			names = append(names, entry.Name())
		}
	}
	return names
}

func (e syntheticEngine) guestScript(script, binfmtRoot string) string {
	e.t.Helper()
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	if !strings.Contains(script, "root=/proc/sys/fs/binfmt_misc\n") {
		e.t.Fatal("the synthetic guest cannot redirect binfmt access away from the host")
	}
	// Windows SSH clients collapse doubled backslashes in command arguments.
	script = strings.ReplaceAll(script, `\\`, `\`)
	return strings.NewReplacer(
		"root=/proc/sys/fs/binfmt_misc\n", "root="+quote(binfmtRoot)+"\n",
		"proc=/proc\n", "proc="+quote(e.path("proc"))+"\n",
	).Replace(script)
}

func (e syntheticEngine) run(script string, arguments ...string) (string, error) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", script, "synthetic"}, arguments...)...)
	command.Env = []string{
		"PATH=" + e.path("bin") + ":/usr/bin:/bin",
		"XDG_RUNTIME_DIR=" + e.path("run"),
		"SYNTHETIC_ENGINE=" + e.engine(),
		"SYNTHETIC_COMMANDS=" + e.path("commands"),
	}
	output, err := command.CombinedOutput()
	return string(output), err
}

func (e syntheticEngine) probe() Capabilities {
	e.t.Helper()
	output, err := e.run("uname() { printf '%s\\n' aarch64; }\n" + e.guestScript(GuestProbeScript, e.vm()))
	if err != nil {
		e.t.Fatalf("probe synthetic guest: %v: %s", err, output)
	}
	capabilities, err := WithGuestProbe(Capabilities{}, []byte(output))
	if err != nil {
		e.t.Fatal(err)
	}
	return capabilities
}

func TestGuestProbeReadsTheEngineNamespace(t *testing.T) {
	for _, test := range []struct {
		name      string
		vm        []string
		prepare   func(syntheticEngine)
		engine    string
		supported bool
		handler   string
	}{
		{name: "protected", vm: []string{"qemu-x86_64", "qemu-arm"},
			prepare: func(e syntheticEngine) { e.isolate("qemu-x86_64", "qemu-arm") }, supported: true, handler: "qemu"},
		{name: "empty engine instance", vm: []string{"qemu-x86_64", "qemu-arm"},
			prepare: func(e syntheticEngine) { e.isolate() }, engine: EngineBinfmtIncomplete},
		{name: "disabled engine instance", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.isolate("qemu-x86_64"); e.writeEngine("status", "disabled\n") }, engine: EngineBinfmtIncomplete},
		{name: "one missing handler", vm: []string{"qemu-x86_64", "qemu-arm"},
			prepare: func(e syntheticEngine) { e.isolate("qemu-x86_64") }, engine: EngineBinfmtIncomplete, supported: true, handler: "qemu"},
		{name: "handler without F", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) {
				e.isolate()
				e.writeEngine("qemu-x86_64", e.entry("enabled", "PO"))
			}, engine: EngineBinfmtIncomplete},
		{name: "QEMU returned beside Rosetta", vm: []string{"rosetta", "qemu-arm"},
			prepare: func(e syntheticEngine) { e.isolate("rosetta", "qemu-arm", "qemu-x86_64") },
			engine:  EngineBinfmtIncomplete, supported: true, handler: "ambiguous"},
		{name: "inherited mount cannot prove the engine state", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) {}, engine: EngineBinfmtUnprotected, supported: true, handler: "qemu"},
		{name: "kernel without namespaced binfmt", vm: []string{"qemu-x86_64"},
			prepare:   func(e syntheticEngine) { e.write("proc/sys/kernel/osrelease", "6.6.30-synthetic\n") },
			supported: true, handler: "qemu"},
		{name: "rootful engine", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) {
				if err := os.Remove(e.path("run/containerd-rootless/child_pid")); err != nil {
					t.Fatal(err)
				}
			}, supported: true, handler: "qemu"},
		{name: "stopped rootless engine", vm: []string{"qemu-x86_64"},
			prepare:   func(e syntheticEngine) { e.write("run/containerd-rootless/child_pid", "9999") },
			supported: true, handler: "qemu"},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := newSyntheticEngine(t, test.vm...)
			test.prepare(engine)
			capabilities := engine.probe()
			if capabilities.EngineBinfmt != test.engine || capabilities.Binfmt.Supported != test.supported || capabilities.AMD64Handler != test.handler {
				t.Fatalf("engine=%q supported=%t handler=%q, want %q %t %q: %+v", capabilities.EngineBinfmt,
					capabilities.Binfmt.Supported, capabilities.AMD64Handler, test.engine, test.supported, test.handler, capabilities)
			}
			if test.engine == EngineBinfmtIncomplete && !test.supported {
				if _, err := Select(capabilities, Automatic, "linux/amd64"); err == nil || !strings.Contains(err.Error(), "engine-start") {
					t.Fatalf("the missing engine handlers were not explained: %v", err)
				}
			}
		})
	}
}

func TestEngineBinfmtRepairMirrorsTheGuestHandlers(t *testing.T) {
	for _, test := range []struct {
		name      string
		vm        []string
		prepare   func(syntheticEngine)
		want      []string
		wantMount bool
		untouched bool
		wantError string
	}{
		{name: "namespace without an instance", vm: []string{"qemu-x86_64", "qemu-arm"},
			prepare: func(e syntheticEngine) {}, want: []string{"qemu-arm", "qemu-x86_64"}, wantMount: true},
		{name: "empty instance", vm: []string{"qemu-x86_64", "qemu-arm"},
			prepare: func(e syntheticEngine) { e.isolate() }, want: []string{"qemu-arm", "qemu-x86_64"}},
		{name: "already repaired", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.isolate("qemu-x86_64") }, want: []string{"qemu-x86_64"}, untouched: true},
		{name: "handler without F is replaced", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.isolate(); e.writeEngine("qemu-x86_64", e.entry("enabled", "PO")) },
			want:    []string{"qemu-x86_64"}},
		{name: "Rosetta removes QEMU amd64", vm: []string{"rosetta", "qemu-arm"},
			prepare: func(e syntheticEngine) { e.isolate("qemu-x86_64", "qemu-arm") }, want: []string{"qemu-arm", "rosetta"}},
		{name: "QEMU removes Rosetta", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.isolate("rosetta") }, want: []string{"qemu-x86_64"}},
		{name: "handlers Porto does not manage stay", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.isolate("synthetic-custom") }, want: []string{"qemu-x86_64", "synthetic-custom"}},
		{name: "unsafe guest handler is not copied", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.isolate(); e.write("vm/qemu-arm", e.entry("enabled", "PO")) },
			want:    []string{"qemu-x86_64"}},
		{name: "older kernel", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) { e.write("proc/sys/kernel/osrelease", "6.6.30-synthetic\n") }, untouched: true},
		{name: "mount failure", vm: []string{"qemu-x86_64"},
			prepare: func(e syntheticEngine) {
				e.write("bin/mount", "#!/bin/sh\necho 'synthetic mount denied' >&2\nexit 32\n")
			},
			wantError: "synthetic mount denied", untouched: true},
		{name: "registration failure", vm: []string{"qemu-x86_64"},
			prepare:   func(e syntheticEngine) { e.isolate(); e.write("bin/synthetic-register", "#!/bin/sh\nexit 1\n") },
			wantError: "qemu-x86_64", untouched: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := newSyntheticEngine(t, test.vm...)
			engine.write("commands", "")
			engine.write("bin/nsenter", `#!/bin/sh
set -eu
[ "$1 $2 $3 $4 $5 $6" = "-U --preserve-credentials -m -t `+syntheticChildPID+` --" ]
shift 6
exec "$@"
`)
			engine.write("bin/mount", `#!/bin/sh
set -eu
[ "$*" = "-t binfmt_misc -o nosuid,nodev,noexec binfmt_misc $SYNTHETIC_ENGINE" ]
echo mount >> "$SYNTHETIC_COMMANDS"
echo enabled > "$SYNTHETIC_ENGINE/status"
: > "$SYNTHETIC_ENGINE/register"
`)
			// Stands in for the kernel: accepts a registration string and exposes its entry.
			engine.write("bin/synthetic-register", `#!/bin/sh
set -eu
echo register >> "$SYNTHETIC_COMMANDS"
IFS=: read -r _ name kind offset magic mask interpreter flags
[ "$kind" = M ]
[ ! -e "$SYNTHETIC_ENGINE/$name" ]
hex() { printf '%s' "$1" | sed 's/\\x//g'; }
[ "$magic" = '\x7f\x45\x4c\x46' ]
printf 'enabled\ninterpreter %s\nflags: %s\noffset %s\nmagic %s\nmask %s\n' \
  "$interpreter" "$flags" "$offset" "$(hex "$magic")" "$(hex "$mask")" > "$SYNTHETIC_ENGINE/$name"
`)
			test.prepare(engine)
			const register, remove = `printf '%s\n' "$1" > "$root/register"`, `printf '%s\n' -1 > "$1"`
			if !strings.Contains(engineBinfmtMirrorScript, register) || !strings.Contains(engineBinfmtMirrorScript, remove) {
				t.Fatal("the synthetic kernel cannot intercept registrations")
			}
			mirror := strings.NewReplacer(register, `printf '%s\n' "$1" | synthetic-register`, remove, `rm "$1"`).
				Replace(engine.guestScript(engineBinfmtMirrorScript, engine.engine()))
			output, err := engine.run(engine.guestScript(engineBinfmtRepairScript, engine.vm()), mirror)
			if test.wantError != "" {
				if err == nil || !strings.Contains(output, test.wantError) {
					t.Fatalf("repair = %v, %s; want %q", err, output, test.wantError)
				}
			} else if err != nil {
				t.Fatalf("repair: %v: %s", err, output)
			}
			if got := engine.engineHandlers(); !slices.Equal(got, test.want) {
				t.Fatalf("engine handlers = %v, want %v: %s", got, test.want, output)
			}
			log, err := os.ReadFile(engine.path("commands"))
			if err != nil {
				t.Fatal(err)
			}
			if mounted := strings.Contains(string(log), "mount"); mounted != test.wantMount {
				t.Fatalf("mounted = %t, want %t", mounted, test.wantMount)
			}
			if test.untouched && len(log) != 0 {
				t.Fatalf("unexpected changes: %s", log)
			}
			if test.wantError == "" && !test.untouched {
				engine.isolate()
				if capabilities := engine.probe(); capabilities.EngineBinfmt != "" {
					t.Fatalf("the probe still reports %q after the repair", capabilities.EngineBinfmt)
				}
			}
		})
	}
}
