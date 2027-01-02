package acceleration

const (
	// EngineBinfmtUnprotected means the engine's user namespace has no visible binfmt_misc
	// instance: it either falls back to the VM's handlers or has a hidden, empty instance.
	EngineBinfmtUnprotected = "unprotected"
	// EngineBinfmtIncomplete means the engine's own instance does not match the VM's handlers.
	EngineBinfmtIncomplete = "incomplete"

	engineBinfmtMissing = "registered in the engine VM but missing where its containers run; run 'porto docker engine-start' to repair it"
)

// Since Linux 6.7 each user namespace can have its own binfmt_misc instance. The first mount
// inside RootlessKit's namespace, by any privileged container, creates an empty one that hides
// the VM's handlers until the engine restarts.
const engineNamespaceScript = `proc=/proc
child_pid=
engine_has_binfmt_namespace() {
  state="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/containerd-rootless"
  [ -r "$state/child_pid" ] || return 1
  read -r child_pid < "$state/child_pid" || [ -n "$child_pid" ] || return 1
  IFS=. read -r major minor _ < "$proc/sys/kernel/osrelease" || return 1
  minor="${minor%%[!0-9]*}"
  [ "$major" -gt 6 ] || { [ "$major" -eq 6 ] && [ "$minor" -ge 7 ]; }
}`

// readBinfmtEntry renders one enabled, fix-binary magic entry as a comparable line.
const readBinfmtEntry = `read_entry() {
  entry=
  [ -r "$1" ] || return 0
  entry_enabled=false entry_interpreter= entry_flags= entry_offset= entry_magic= entry_mask=
  while read -r key value; do
    case "$key" in
      enabled) entry_enabled=true ;;
      interpreter) entry_interpreter="$value" ;;
      flags:) entry_flags="$value" ;;
      offset) entry_offset="$value" ;;
      magic) entry_magic="$value" ;;
      mask) entry_mask="$value" ;;
    esac
  done < "$1"
  case "$entry_enabled:$entry_flags" in true:*F*) ;; *) return 0 ;; esac
  if [ -n "$entry_interpreter" ] && [ -n "$entry_magic" ]; then
    entry="$entry_offset|$entry_magic|$entry_mask|$entry_interpreter|$entry_flags"
  fi
}`

// engineBinfmtRepairScript keeps a binfmt_misc instance mounted in the engine's namespace with the
// VM's handlers. Copying the live registrations preserves the selected amd64 translator.
// It runs as the engine's user and takes the script to run inside the namespace as its argument.
const engineBinfmtRepairScript = `set -eu
root=/proc/sys/fs/binfmt_misc
` + engineNamespaceScript + `
` + readBinfmtEntry + `
# Windows SSH clients collapse doubled backslashes, so none may appear in this script.
backslash="$(printf '\134')"
escape() { printf '%s' "$1" | sed "s/../$backslash${backslash}x&/g"; }
engine_has_binfmt_namespace || exit 0
# Prepared in full first: emulation is unavailable between the mount and the registrations.
entries="$(for file in "$root"/rosetta "$root"/qemu-*; do
  read_entry "$file"
  [ -n "$entry" ] || continue
  printf '%s|%s|%s|%s\n' "${file##*/}" "$entry" "$(escape "$entry_magic")" "$(escape "$entry_mask")"
done)"
printf '%s\n' "$entries" | nsenter -U --preserve-credentials -m -t "$child_pid" -- sh -c "$1" porto-engine-binfmt
`

const engineBinfmtMirrorScript = `set -eu
root=/proc/sys/fs/binfmt_misc
` + readBinfmtEntry + `
register() { printf '%s\n' "$1" > "$root/register"; }
remove() { printf '%s\n' -1 > "$1"; }
# Only the namespace's own instance is writable; an inherited one belongs to the VM's root.
if [ ! -w "$root/register" ]; then
  mount -t binfmt_misc -o nosuid,nodev,noexec binfmt_misc "$root"
fi
if ! grep -qx enabled "$root/status"; then printf '1\n' > "$root/status"; fi
names=' '
missing=
while IFS='|' read -r name offset magic mask interpreter flags magic_bytes mask_bytes; do
  [ -n "$name" ] || continue
  names="$names$name "
  wanted="$offset|$magic|$mask|$interpreter|$flags"
  read_entry "$root/$name"
  [ "$entry" != "$wanted" ] || continue
  if [ -e "$root/$name" ]; then remove "$root/$name"; fi
  register ":$name:M:$offset:$magic_bytes:$mask_bytes:$interpreter:$flags" || true
  read_entry "$root/$name"
  [ "$entry" = "$wanted" ] || missing="$missing $name"
done
for name in rosetta qemu-x86_64; do
  case "$names" in *" $name "*) continue ;; esac
  if [ -e "$root/$name" ]; then remove "$root/$name"; fi
done
if [ -n "$missing" ]; then
  echo "Porto could not register emulation handlers in the container engine's namespace:$missing" >&2
  exit 1
fi
`

// EngineBinfmtRepairCommand returns the guest command that protects the engine's namespace.
func EngineBinfmtRepairCommand() []string {
	return []string{"sh", "-c", engineBinfmtRepairScript, "porto-engine-binfmt", engineBinfmtMirrorScript}
}
