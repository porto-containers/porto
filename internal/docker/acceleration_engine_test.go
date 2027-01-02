package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/porto-containers/porto/internal/acceleration"
	"github.com/porto-containers/porto/internal/runtimes"
)

func TestChangingTranslatorPreservesExistingVZDevices(t *testing.T) {
	original := []byte("vmType: vz\nvmOpts:\n  vz:\n    rosetta:\n      enabled: true\n      binfmt: true\n")
	expression, err := accelerationEngineExpression(acceleration.Settings{Policy: acceleration.QEMUCompatible}, original)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(expression, ".vmOpts.vz.rosetta.enabled = true") || !strings.Contains(expression, ".vmOpts.vz.rosetta.binfmt = false") {
		t.Fatalf("QEMU policy changed existing VZ devices instead of only selecting its handler: %s", expression)
	}
}

func TestCapabilitiesRepairEmulationInTheEngineNamespace(t *testing.T) {
	const broken = "architecture=aarch64\nengine-binfmt=incomplete\nbinfmt=enabled\n"
	const healthy = "architecture=aarch64\nbinfmt=enabled\nhandler=qemu-x86_64\n"
	for _, test := range []struct {
		name      string
		probes    []string
		repairErr error
		repairs   int
		supported bool
	}{
		{name: "healthy", probes: []string{healthy}, supported: true},
		{name: "hidden handlers", probes: []string{broken, healthy}, repairs: 1, supported: true},
		{name: "unprotected namespace", probes: []string{strings.Replace(healthy, "binfmt=", "engine-binfmt=unprotected\nbinfmt=", 1), healthy}, repairs: 1, supported: true},
		{name: "failed repair", probes: []string{broken}, repairErr: errors.New("synthetic repair failure"), repairs: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			probes, repairs := 0, 0
			manager := NewWithStateDir(lifecycleDeadlineRunner(func(_ context.Context, command runtimes.Command) ([]byte, error) {
				joined := strings.Join(command.Args, " ")
				switch {
				case slices.Contains(command.Args, acceleration.GuestProbeScript):
					probes++
					return []byte(test.probes[min(probes, len(test.probes))-1]), nil
				case strings.Contains(joined, "nsenter -U"):
					if !slices.Contains(command.Args, limaOwnedRuntimeCommand) || !slices.Contains(command.Args, "synthetic-owner") {
						t.Fatalf("the repair did not verify engine ownership: %v", command.Args)
					}
					repairs++
					return nil, test.repairErr
				case command.Name == "limactl" && command.Args[0] == "list":
					return []byte(`{"name":"porto-engine","status":"Running","vmType":"vz"}`), nil
				case strings.Contains(joined, ".porto-engine-owner"):
					return []byte("synthetic-owner\n"), nil
				}
				return nil, nil
			}), t.TempDir())
			manager.lookPath = func(name string) (string, error) { return name, nil }
			manager.SetAccelerationManager(acceleration.New("", runtimes.ExecRunner{}))
			if err := manager.writeEngineState(engineState{Mode: "lima", Instance: engineInstanceName, OwnerID: "synthetic-owner"}); err != nil {
				t.Fatal(err)
			}
			capabilities, err := manager.AccelerationCapabilities(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if repairs != test.repairs || probes != len(test.probes) || capabilities.Binfmt.Supported != test.supported {
				t.Fatalf("repairs=%d probes=%d: %+v", repairs, probes, capabilities)
			}
			if _, err := acceleration.Select(capabilities, acceleration.Automatic, "linux/amd64"); (err == nil) != test.supported {
				t.Fatalf("amd64 selection: %v", err)
			}
		})
	}
}
