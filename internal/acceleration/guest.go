package acceleration

import (
	"bufio"
	"errors"
	"strings"
)

// Parser subprocesses can exhaust BuildKit's gateway deadline under guest emulation.
const GuestProbeScript = `set -eu
printf 'architecture=%s\n' "$(uname -m)"
root=/proc/sys/fs/binfmt_misc
` + engineNamespaceScript + `
binfmt_enabled() {
  [ -r "$1/status" ] || return 1
  while IFS= read -r line || [ -n "$line" ]; do
    if [ "$line" = enabled ]; then return 0; fi
  done < "$1/status"
  return 1
}
read_handlers() {
  handlers=' '
  for name in rosetta qemu-x86_64 qemu-aarch64 qemu-arm qemu-i386 qemu-riscv64 qemu-ppc64le qemu-s390x; do
    file="$1/$name"
    [ -r "$file" ] || continue
    enabled=false
    fixed=false
    interpreter=
    interpreters=0
    while IFS= read -r line || [ -n "$line" ]; do
      case "$line" in
        enabled) enabled=true ;;
        'flags: '*F*) fixed=true ;;
        'interpreter '*)
          interpreter="${line#interpreter }"
          interpreters=$((interpreters + 1))
          ;;
      esac
    done < "$file"
    [ "$enabled" = true ] && [ "$fixed" = true ] || continue
    [ "$interpreters" -eq 1 ] && [ -n "$interpreter" ] && [ -x "$interpreter" ] || continue
    handlers="$handlers$name "
  done
}
# The last mount on a path is the visible one.
binfmt_device() {
  device=
  while read -r _ _ current _ point rest; do
    case "$point $rest" in
      '/proc/sys/fs/binfmt_misc '*' - binfmt_misc '*) device="$current" ;;
    esac
  done < "$1"
}
if ! binfmt_enabled "$root"; then
  printf 'binfmt=disabled\n'
  exit 0
fi
read_handlers "$root"
if engine_has_binfmt_namespace && [ -r "$proc/$child_pid/mountinfo" ]; then
  binfmt_device "$proc/self/mountinfo"
  guest_device="$device"
  binfmt_device "$proc/$child_pid/mountinfo"
  if [ -z "$device" ] || [ "$device" = "$guest_device" ]; then
    printf 'engine-binfmt=unprotected\n'
  else
    guest_handlers="$handlers"
    engine_root="$proc/$child_pid/root/proc/sys/fs/binfmt_misc"
    complete=true
    handlers=' '
    if binfmt_enabled "$engine_root"; then read_handlers "$engine_root"; else complete=false; fi
    for name in $guest_handlers; do
      case "$handlers" in *" $name "*) ;; *) complete=false ;; esac
    done
    for name in rosetta qemu-x86_64; do
      case "$guest_handlers" in *" $name "*) continue ;; esac
      case "$handlers" in *" $name "*) complete=false ;; esac
    done
    if [ "$complete" != true ]; then printf 'engine-binfmt=incomplete\n'; fi
  fi
fi
printf 'binfmt=enabled\n'
for name in $handlers; do printf 'handler=%s\n' "$name"; done
`

func WithGuestProbe(host Capabilities, output []byte) (Capabilities, error) {
	host.Handlers = map[string]string{}
	rosetta, qemuAMD64, enabled := false, false, false
	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	for scanner.Scan() {
		key, value, _ := strings.Cut(scanner.Text(), "=")
		switch key {
		case "architecture":
			host.GuestArchitecture = Architecture(value)
		case "engine-binfmt":
			host.EngineBinfmt = value
		case "binfmt":
			enabled = value == "enabled"
		case "handler":
			switch value {
			case "rosetta":
				rosetta = true
			case "qemu-x86_64":
				qemuAMD64 = true
				host.Handlers["amd64"] = "qemu"
			case "qemu-aarch64":
				host.Handlers["arm64"] = "qemu"
			case "qemu-arm":
				host.Handlers["arm"] = "qemu"
			case "qemu-i386":
				host.Handlers["386"] = "qemu"
			case "qemu-riscv64":
				host.Handlers["riscv64"] = "qemu"
			case "qemu-ppc64le":
				host.Handlers["ppc64le"] = "qemu"
			case "qemu-s390x":
				host.Handlers["s390x"] = "qemu"
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return host, err
	}
	if host.GuestArchitecture == "" {
		return host, errors.New("backend capability probe omitted its architecture")
	}
	host.Binfmt = Capability{Supported: enabled && len(host.Handlers) > 0,
		Reason: "no enabled, executable, fix-binary QEMU handler was found in this backend"}
	if host.EngineBinfmt == EngineBinfmtIncomplete {
		host.Binfmt.Reason = "foreign-architecture emulation is " + engineBinfmtMissing
	}
	if host.Binfmt.Supported {
		host.Binfmt.Reason = ""
	}
	switch {
	case rosetta && qemuAMD64:
		host.AMD64Handler = "ambiguous"
		host.Rosetta = Capability{Reason: "both Rosetta and QEMU amd64 handlers are registered; apply one selected engine policy"}
	case rosetta:
		host.AMD64Handler = "rosetta"
		host.Rosetta.Supported = host.Rosetta.Supported && host.VMType == "vz" && host.GuestArchitecture == "arm64"
		if host.Rosetta.Supported {
			host.Rosetta.Reason = ""
		}
	case qemuAMD64:
		host.AMD64Handler = "qemu"
		host.Rosetta = Capability{Reason: "this backend currently uses its QEMU amd64 handler"}
	default:
		host.Rosetta = Capability{Reason: "no verified Rosetta handler is active in this backend"}
	}
	return host, nil
}
