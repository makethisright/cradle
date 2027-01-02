<img src="assets/logo.svg" alt="cradle" width="96" height="96">

# cradle

`cradle` is a single-host VM runtime in Go, modeled after `exe.dev`. It runs persistent boxes from OCI images on declared IPv4 networks behind an authenticated HTTPS reverse proxy.

## Architecture

`cradle daemon` keeps its state in `/var/lib/cradle/state.db`. There are three kinds of object:

- **`box`**: A Cloud Hypervisor VM backed by a persistent ext4 ZFS zvol.
- **`network`**: An IPv4 `/24` bridge in `10.44.0.0/16`, with routes that send DNS names, or everything else, to services.
- **`service`**: Where a route leads: a prefab, such as a key-injecting proxy, or systemd units of your own, such as a WireGuard tunnel, in a network namespace. `direct`, the exit through the host, is built in.

The daemon writes a systemd unit for each object, serves the local API, and syncs box metadata and credentials. The `cradle` CLI changes objects through that API. `cradle-proxy` terminates TLS and forwards to exposed ports over connections that the daemon passes to it. It can also run on another host.

## Quick Start

```sh
cradle attach default direct                    # boxes reach the internet through the host
cradle box create web --cpu 2 --memory 4G --disk 25G --autostart  # --image defaults to ghcr.io/makethisright/cybuntu:latest

cradle box start web                        # seeds the ZFS disk on first start
cradle box set web --memory 8G              # applies when the box restarts
cradle box restart web
cradle box list                             # the context's tenant (-A: every tenant)
cradle box run web                          # PTY shell (over vsock)
cradle box console web                      # serial console (Ctrl-] or Enter ~ . detaches)
cradle box expose web app=8000              # https://app.web.default.<domain> (no ports: image defaults)
cradle box expose --public web site=8788    # public port, open to anyone
cradle token create web --note laptop       # prints secret and browser sign-in URL
cradle box unexpose web site
cradle request list                         # names that agents in boxes ask for
cradle box stop web
cradle box kill web                         # cuts power; unsaved data is lost
cradle box remove web                       # keeps disks; --purge deletes them
```

Run `cradle help <command>` for full CLI options, or `cradle completion bash|zsh|fish|powershell` for shell completions.

## Documentation

- [Configuration and Lifecycle](docs/configuration.md) — object kinds, tenants, key reference, systemd units, leases, states, resizing, and removal.
- [Boxes, Disks, and VMs](docs/boxes-and-runtimes.md) — ZFS zvol seeding, reseeding, volumes, execution modes, `cradle-init`, shell/console, `box.json`, and credentials.
- [Networking, DNS, and Services](docs/networking-and-services.md) — bridge isolation, routes, access requests, egress audit, services, the `inject` and `github` prefabs, WireGuard, and DNS.
- [Daemon, Proxy, and Authentication](docs/proxy-and-auth.md) — daemon and proxy flags, socket permissions, port exposure, grants and tokens, browser sign-in, ACME, and local CA.
- [Admin Panel](docs/admin-panel.md) — view a tenant's graph, manage boxes, routes, prefab services, secrets, and credentials.
- [A Proxy on Another Host](docs/remote-proxy.md) — endpoints, relays, keys, and the cryptographic policy of the tunnel.
- [Installation, NixOS, and Project Status](docs/installation.md) — host and guest kernel requirements, Nix flake, NixOS module, releases, and current testing status.

## Code Layout

The pipeline from settings to running box uses one package per stage. `conf`, `units` and `render` are pure and tested against golden files:

| Package / Binary | Responsibility |
| :--- | :--- |
| `internal/state` | Stores objects, leases and exposed ports in SQLite, and checks changes. |
| `internal/conf` | Parses and validates the settings of objects. |
| `internal/units` | Generates systemd units from them, and writes those that differ. |
| `internal/render` | Renders `ip`, `nft`, `sysctl`, and `wg` plans. |
| `internal/run` | Runs plans, manages disks, and supervises boxes. |
| `internal/driver`, `internal/runtime/cloudhypervisor` | Runtime interface, and Cloud Hypervisor behind it. |
| `internal/box`, `internal/lease` | Image unpacking, ZFS zvols, reseeding, volumes, and choosing address leases. |
| `internal/dns`, `internal/mapping`, `internal/egress` | Per-tenant `cradle dns` resolver (`cradle-dns@`) and its helpers (`cradle-map@`, `cradle-egress@`). |
| `internal/proxy`, `internal/localca` | HTTPS reverse proxy and local CA, in `cradle-proxy`. `cradle-github` also uses the CA. |
| `internal/gatewaydns` | HTTP transport of `cradle-inject` and `cradle-github`, which resolves names with the router's resolver. |
| `internal/proxy/link`, `internal/proxy/tunnel`, `internal/proxy/auth` | What a proxy asks the daemon for, the connection between two hosts, and who sent a request and what they may open. |
| `internal/proxy/plugin`, `internal/proxy/grants` | Plugin: endpoints, exposed ports, and the SQLite store of grants and tokens. |
| `internal/pages` | HTML pages of the proxy and the daemon. |
| `internal/core` | What plugins use of the daemon: objects, the firewall and boxes. `core/objects` changes objects and updates the host, `core/firewall` has the rules that say who reaches what, `core/boxes` reports on running boxes. |
| `internal/credential`, `internal/secret`, `internal/metrics`, `internal/export` | Plugins: credentials for boxes, secrets for services, box metrics, and exporting and importing boxes. |
| `internal/mcp` | Plugin: the boxes' MCP servers, access requests with their SQLite store, and the page to approve them. |
| `internal/panel` | Plugin: the admin panel. |
| `internal/serviceweb` | Plugin: forwards authenticated `/__cradle/services/<name>/` requests to web-enabled prefab services and cleans up their state on removal. |
| `internal/servicetype/inject`, `internal/servicetype/wireguard`, `internal/servicetype/github` | Service types: what `cradle service create --type inject\|wireguard\|github` runs. |
| `internal/sqlite` | Opens the SQLite databases of the core and the plugins. |
| `internal/server`, `internal/api`, `internal/httpapi`, `internal/client` | Daemon Unix socket API, and client. |
| `internal/agent`, `cmd/cradle-init` | Static VM PID 1, initramfs builder, and vsock exec/proxy agent. |
| `cmd/cradle`, `cmd/cradle-proxy`, `cmd/cradle-inject`, `cmd/cradle-github`, `cmd/cradle-wg` | CLI and daemon, the proxy and its relay, and what a service's units can run: header-injecting and GitHub OAuth proxies, and WireGuard setup. |
| `flake.nix`, `nix/` | Nix packages (`default`, `cradle`, `pages`, `guest-kernel`) and NixOS module. |

## Versions

Versions follow [PrideVer](https://pridever.org) (`PROUD.DEFAULT.SHAME`) in [VERSION](VERSION). See [Installation, NixOS, and Project Status](docs/installation.md) for release steps and what has been tested.
