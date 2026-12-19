package ports

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

// Connections counts established TCP connections accepted on a local port.
func Connections(ctx context.Context, port int) (int, error) {
	if runtime.GOOS != "linux" {
		output, err := exec.CommandContext(ctx, "lsof", "-nP", "-iTCP:"+strconv.Itoa(port), "-sTCP:ESTABLISHED", "-Fn").Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(output) == 0 && len(exit.Stderr) == 0 {
			return 0, nil // lsof exits with 1 when nothing matches.
		}
		if err != nil {
			return 0, fmt.Errorf("list TCP connections: %w", err)
		}
		return countLsof(string(output), port), nil
	}
	count := 0
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		content, err := os.ReadFile(table)
		if errors.Is(err, os.ErrNotExist) && table == "/proc/net/tcp6" {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("list TCP connections: %w", err)
		}
		count += countProcTCP(string(content), port)
	}
	return count, nil
}

// countLsof reads name lines such as n127.0.0.1:8080->127.0.0.1:50001. Both ends of a
// loopback connection are listed; only the end whose local port matches counts.
func countLsof(output string, port int) int {
	count, suffix := 0, ":"+strconv.Itoa(port)
	for line := range strings.Lines(output) {
		local, _, connected := strings.Cut(strings.TrimSpace(line), "->")
		if connected && strings.HasPrefix(local, "n") && strings.HasSuffix(local, suffix) {
			count++
		}
	}
	return count
}

// countProcTCP reads Linux rows: slot, local address, remote address, state, where 01 is established.
func countProcTCP(table string, port int) int {
	count, suffix := 0, fmt.Sprintf(":%04X", port)
	for line := range strings.Lines(table) {
		fields := strings.Fields(line)
		if len(fields) >= 4 && strings.HasSuffix(fields[1], suffix) && fields[3] == "01" {
			count++
		}
	}
	return count
}
