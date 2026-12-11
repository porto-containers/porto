# Tailscale sharing

Porto can publish a running project, or any local web service or portal, on
your [Tailscale](https://tailscale.com) tailnet with `tailscale serve`. Other
devices signed in to the tailnet (laptops, phones, a homelab dashboard) reach it
at `https://<machine>.<tailnet>.ts.net`, with a certificate Tailscale manages.
Nothing is opened on your LAN, and Porto's own control ports stay on loopback.

With `--funnel`, Porto uses `tailscale funnel` instead, which publishes the
service on the **public internet**. Use it only for services with their own
authentication.

## Requirements

- Tailscale installed and signed in (`tailscale up`) on the machine running
  Porto. Porto looks for `tailscale` on `PATH`, then the macOS app at
  `/Applications/Tailscale.app`; set `PORTO_TAILSCALE_BIN` to use another path.
- MagicDNS and HTTPS certificates enabled for the tailnet in the Tailscale
  admin console.
- For Funnel, the `funnel` node attribute in the tailnet policy file.
- On Linux, either run Porto as root or let your user manage serve once with
  `sudo tailscale set --operator=$USER`.

## Commands

```sh
porto tailscale status                       # JSON: readiness, hostname and every exposure
porto tailscale expose api                   # share project "api" on the tailnet
porto tailscale expose 8123 --https-port 8443  # share any local port (for example Home Assistant)
porto tailscale expose api --funnel          # public internet, Funnel ports only
porto tailscale unexpose api                 # remove every exposure of that project
porto tailscale unexpose --https-port 8443   # remove what is served on one tailnet port
```

`ts` is an alias for `tailscale`. Commands go through the daemon when it runs and
call the Tailscale CLI directly otherwise.

In the desktop app, open a project in **localhost-ing**: the **Tailscale
sharing** panel shows the tailnet URL, shares or stops sharing the project, and
asks for confirmation before enabling Funnel.

## Behavior

- Porto proxies `https://<machine>.ts.net[:<port>]/` to
  `http://127.0.0.1:<project port>`. Projects must have a port, so start them
  first. The URL keeps working across project restarts because the port stays
  the same; pin it with `porto port <project> <port>` if needed.
- Without `--https-port`, Porto picks the first free tailnet HTTPS port among
  `443`, `8443`, `10000` and, for tailnet-only sharing, `10001`-`10099`. Funnel
  only accepts `443`, `8443` and `10000`.
- Exposing a service that is already shared reuses its port, switching between
  tailnet-only and Funnel in place when that port allows Funnel. Porto refuses
  to overwrite a port that already serves something else.
- Exposures use `tailscale serve --bg`, so Tailscale persists them across
  restarts of Porto, Tailscale, and the machine. Porto keeps no copy; `status`
  reads the live configuration and labels exposures that point to a project.
  Exposures you created outside Porto are listed too.
- Porto refuses to expose its unauthenticated control ports (`37623`, `37680`,
  `37681`).
- Apps receive requests with `Host: <machine>.ts.net` and
  `X-Forwarded-*` headers from Tailscale, and `Tailscale-User-*` identity
  headers for tailnet (not Funnel) traffic. Apps that only allow specific
  hostnames must allow the `ts.net` name.

## Troubleshooting

| Message | Fix |
| --- | --- |
| `tailscale CLI not found` | Install Tailscale or set `PORTO_TAILSCALE_BIN`. |
| `tailscale is needslogin` / `stopped` | Run `tailscale up`. |
| `serve config denied` or access errors on Linux | `sudo tailscale set --operator=$USER`. |
| Funnel not enabled | Add the `funnel` node attribute in the tailnet policy, or drop `--funnel`. |
| `already serves ...` | Run `porto tailscale status`, then unexpose that port or pass another `--https-port`. |
