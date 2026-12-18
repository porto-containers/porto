# KillSwitch integration

Porto can optionally connect to [KillSwitch](https://github.com/mbianchidev/kill-switch) on macOS. The integration has three explicit capabilities:

- detect or install a compatible KillSwitch release;
- publish ports for processes the current Porto daemon is actively managing;
- ask KillSwitch to run its configured Dev cleanup pass.

The integration is disabled by default.

## Requirements

- macOS 13 or later;
- KillSwitch, installed by you or by Porto;
- network access only when installing or updating KillSwitch.

Linux and Windows builds keep the setting disabled and report the integration as unsupported.

## Enable and install

Open Porto's dashboard, enable **KillSwitch**, and save the setting. Enabling does not install software automatically. If no KillSwitch is found, use **Install KillSwitch** or:

```sh
porto kill-switch install
```

Porto downloads the official installer from KillSwitch's `main` branch over HTTPS into a private temporary file, runs it in release mode, removes the file, and verifies the installed CLI before reporting success. The KillSwitch installer verifies the latest release checksum and installs the app under `~/bin`.

## Use an existing KillSwitch

Porto looks for `killswitchctl` on the daemon's `PATH`, in `~/bin`, Homebrew and
`/usr/local/bin`, then for `KillSwitch.app` in `/Applications` and
`~/Applications`. If yours is somewhere else, set **Existing KillSwitch** in
Settings to the absolute path of `killswitchctl` or `KillSwitch.app`. A configured
path is the only one used: if it is wrong, Porto reports it instead of falling
back to another copy.

For an app or standalone binary, Porto creates a private link named
`killswitchctl` in its state folder, because KillSwitch opens its window when
started under another name. The original is not changed.

A copy Porto did not install shows as **existing installation** and is never
updated or overwritten. If that copy is `~/bin/killswitchctl`, where the official
installer writes, you can hand its updates to Porto with **Let Porto manage
updates** or:

```sh
porto kill-switch install --adopt
```

This replaces it with the latest release. Update any other copy the way you
installed it. Versions installed by a Porto release that predates this check also
show as existing until adopted.

## Port ownership

Porto registers only the actual ports of processes held by the running daemon. Stopped projects, stale database entries, preferred ports that were not assigned, and Porto's own daemon/router ports are excluded.

KillSwitch stores Porto's ports under the source name `porto`, separately from the user's KillSwitch watch list. Repeated updates are coalesced so a newer process start or exit cannot be lost behind an in-progress sync.

Disabling the integration clears the `porto` source without modifying user-managed ports. Porto retries that clear the next time the daemon starts if KillSwitch was unavailable during disable.

## Commands

```sh
porto kill-switch status
porto kill-switch install [--adopt]
porto kill-switch sync
porto kill-switch cleanup
```

When the Porto daemon is running, these commands use its integration API. `sync` requires the daemon because only the daemon can identify processes it currently owns. `status`, `install`, and `cleanup` can run directly when the daemon is stopped.

`cleanup` uses KillSwitch's saved Dev cleanup policy. Porto does not override the auto-kill toggle, age threshold, runtime list, dev-server indicators, or protected exclusions. The command reports the number of candidates and terminated processes.

## Troubleshooting

- **missing**: Install KillSwitch, or set **Existing KillSwitch** in Settings if you already have it.
- **unsupported**: Run the integration on macOS 13 or later.
- **error**: Read the status message, then retry **Sync active ports**. CLI stderr is kept separate from JSON output so native framework warnings do not corrupt the response.
- **busy**: Wait for the current install, sync, or cleanup operation to finish.
