# Networking, DNS, and Services

[The routes spec](specs/routes.md) has the design and its reasons. This page is about using it.

## Networks and Isolation

Each `network` creates an IPv4-only bridge (`crn<number>`) with a `/24` subnet in `10.44.0.0/16`:

- The tenant's router uses `.1`.
- Boxes use `.3` through `.254` (**252** addresses).
- Boxes receive no IPv6 addresses, including link-local.
- The host has no IP address on the bridge (`addrgenmode none`), drops all input from `crn*`, and does not forward to or from a bridge.
- `nftables` pins every bridge port to its assigned MAC and IPv4 address so a box cannot spoof another address.
- A network without `Route=` is sealed: its boxes reach only each other, and it has no resolver.

## Routes

A `Route=` in a network or a service sends one DNS name, or everything else, to a service. `cradle attach` adds routes, and `cradle detach` removes them:

```sh
cradle attach dev nanogpt               # Route=nanogpt.cyac.internal service:nanogpt
cradle attach dev mullvad github.com    # Route=github.com service:mullvad
cradle attach dev direct                # Route=default service:direct
cradle attach service:mullvad direct    # a route of a service

cradle detach dev mullvad github.com
cradle detach dev mullvad               # all of dev's routes to mullvad
```

A name has one route, so attaching it to another service moves it. To move the `default` route, add `--replace`.

Changes apply to running boxes. Open connections stay open, except when an exit is added to or removed from the tenant's router, or `direct` changes. This includes the first and last route to `direct`. The router then restarts, and connections through it break. Removing the last route of a network cuts off its boxes at once, and their connections break. After the first or last route of a network, its boxes also need `cradle box restart`; the command lists them.

What no route allows is dropped. A network with only name routes has an allowlist: other names don't resolve, and other addresses are unreachable. If a service is down, traffic to it is dropped and never takes another route.

Each tenant has one router, a network namespace (`cradle-rt-<tenant>`) that `cradle-router@<tenant>` creates. It drops traffic to private, CGNAT, link-local (cloud metadata), Azure WireServer (`168.63.129.16`) and special-use ranges, and between networks.

A routed name resolves to a virtual IP in `198.18.0.0/15`. The router sends it to the service, or translates it to the name's real address and sends it out of the exit.

A name route is not enforced on a network that also has a `default`: a client that finds the name's real address without the router's resolver uses the `default` exit.

## Access Requests

An agent in a box can ask for more names. The daemon has an MCP server for each running box, which works without a network. `cradle-init` connects to it over vsock:

```json
{"mcpServers": {"cradle": {"command": "/run/cyac/init", "args": ["mcp"]}}}
```

| Tool | Does |
| :--- | :--- |
| `list_access` | Shows the network's routes, the tenant's services, and the box's last requests. |
| `request_access` | Asks for up to **20** DNS names, with a reason. |
| `check_request` | Shows a request, and can wait for its decision. |

Approving a request adds the same routes as `cradle attach`, for **every box of the network**. A request can't move a name that already has a route, and a box in a sealed network can't request anything.

A box that was started by an older `cradle` needs `cradle box restart` before it has `init mcp`.

### Approving in a browser

This needs the daemon's [`--pages`](proxy-and-auth.md#daemon-and-cli). The NixOS module sets it to the endpoint of `proxy.domain`. Without it, approve with `cradle request`.

```sh
cradle token create --allow approve --note laptop
```

1. Open the printed sign-in link once in each browser that approves.
2. When an agent shows a link such as `https://<root domain>/__cradle/requests/7`, open it.
3. Choose **Approve** or **Deny**.

The page also lists the routes that the tenant's networks have, and can revoke those that came from a request. `https://<root domain>/__cradle/requests` lists all pending requests.

This token opens no hosts, and a token for hosts can't approve. Don't store one that approves in a box: software there could then approve its own requests. `cradle grant add <identity> --allow approve` lets an identity of another login method approve.

### On the host

```sh
cradle request list
cradle request approve 7
cradle request deny 7
```

[The access requests spec](specs/access-requests.md) has the design and its limits.

## Egress Audit

`cradle` records, for each box on a network with routes, the names it looks up and the connections it opens to addresses that it did not look up. The records are lines of JSON in `/var/log/cradle-egress/<tenant>/<box>.jsonl`, which only root can read:

```json
{"time":"2026-12-24T10:00:00Z","name":"github.com.","type":"A","addresses":["140.82.121.4"]}
{"time":"2026-12-24T10:00:07Z","address":"203.0.113.7","protocol":"tcp","port":443}
```

The second kind has no `name`. This lists all of them for a box:

```sh
jq -c 'select(.address)' /var/log/cradle-egress/default/web.jsonl
```

To drop these connections instead of only recording them, run `cradle network set <network> --egress enforce`, and restart the network's boxes. Check the records first: programs that contain fixed addresses, or that use DNS over HTTPS, stop working. Detaching a network's last route clears `Egress=` automatically.

In both modes, the router rejects ports 53 and 853 to anything but its own resolver and names that have a route.

[The egress audit spec](specs/egress-audit.md) has the design and its limits.

## Services

A `service` is a network namespace (`cradle-svc-<name>.<tenant>`) with something that runs in it. The router is its only way out, and its resolver is the router's: `/etc/resolv.conf` names it, except for [`inject`](#inject), which asks its default gateway directly. What runs is one of these:

- a prefab, with `--type`. `cradle` writes its unit, including the sandbox and the secrets;
- [systemd units of your own](#your-own-units), with `--unit`.

There are two kinds:

- **An exit** has `Exit=<interface>` and forwards packets out of an interface that one of its units creates. It can be a `default`.
- **Any other service** accepts connections on the virtual IPs of the names routed to it. It sees the box's own address as the source.

The services' own `Route=` lines say where their traffic goes, so services can be chained.

### `direct`

`service:direct` is the exit through the host. It exists in every tenant. The host masquerades its traffic (`crgw*` interfaces in `10.44.254.0/24`) and drops the same private ranges as the router. To limit it to one host interface or change its resolver, create a service called `direct`:

```sh
cradle service create direct --uplink eth0 --dns 192.168.1.1
```

### `inject`

This prefab is an HTTP proxy that adds a header with a secret to every request, so that boxes can use an API without having its key:

```sh
cradle secret set nanogpt               # asks for the key
cradle service create nanogpt --type inject --upstream https://nano-gpt.com/api/v1 \
  --scheme Bearer --value-file secret:nanogpt
cradle attach service:nanogpt direct    # what it reaches the upstream by
cradle attach dev nanogpt               # also starts it
```

The [admin panel](admin-panel.md#services) does all of this in one form.

Boxes on `dev` then use `http://nanogpt.cyac.internal/...`, and the proxy appends the path to the upstream's.

Without the first route, the proxy returns `502` for every request. `cradle service create`, `cradle attach`, and `cradle service list` print any routes a prefab still needs.

The upstream must have a public IPv4 address or be another service. The router drops traffic to private addresses without a warning.

| Flag | Is |
| :--- | :--- |
| `--upstream` | The `http` or `https` URL that requests go to. Required. |
| `--value-file` | Source of the single-line header value: `secret:<secret>` or a host file path (readable by root; no spaces, quotes, or backslashes). Required. |
| `--header` | The header to set. The default is `Authorization`. |
| `--scheme` | A word to put before the value, with a space after it. |

- The proxy replaces the header if the box sent it, and removes `X-Forwarded-*` headers.
- It uses Go's resolver to send upstream DNS queries to the service's default gateway on port **53** (or `-dns` if invoked directly), ignoring `/etc/resolv.conf` nameservers and search domains; `/etc/hosts` still applies.
- It streams responses.
- It reads the value at startup. `cradle secret set` restarts it automatically; after editing your own file or upgrading `cradle`, run `cradle service restart nanogpt`.
- If the file is missing, `cradle attach` fails, and `systemctl status cradle-service@nanogpt.default` shows why. The unit tries again every second.
- `cradle service set nanogpt` changes the settings, and restarts the proxy. It also starts one that failed, if a route leads to it.

### `github`

This prefab is a GitHub API and Git Smart HTTP proxy (`cradle-github`) that handles GitHub OAuth on behalf of the user so boxes need no GitHub credentials:

```sh
cradle secret set gh-oauth-secret       # GitHub OAuth App or GitHub App client secret
cradle service create github --type github \
  --client-id Ov23li... \
  --client-secret-file secret:gh-oauth-secret
cradle attach service:github direct     # reaches github.com, api.github.com, uploads.github.com
cradle attach dev github                # routes github.cyac.internal to the service
```

| Flag | Is |
| :--- | :--- |
| `--client-id` | The GitHub OAuth App or GitHub App client ID. Required. |
| `--client-secret-file` | Source of the single-line OAuth client secret: `secret:<secret>` or a host file path. Required. |
| `--scopes` | Comma- or space-separated GitHub OAuth scopes (default `repo,read:org`; use `none` for GitHub Apps). |
| `--host` | Hostname boxes use to reach the service (default `<service>.cyac.internal`). |

To authorize the service with GitHub, register `https://<pages-domain>/__cradle/services/<service>.<tenant>/callback` (for example `https://<pages-domain>/__cradle/services/github.default/callback`) as the OAuth App's callback URL, sign in to the `--pages` endpoint with a **tenant-level `open` grant** (`cradle token create --tenant <tenant>`), and open `https://<pages-domain>/__cradle/services/<service>.<tenant>/`. The token and a name-constrained local CA are stored in `/var/lib/cradle-service/<service>.<tenant>`.

Inside a box on `dev`:

```sh
# 1. Trust the service's local CA (required for gh, which uses https://)
curl -fsSL http://github.cyac.internal/ca.crt -o /usr/local/share/ca-certificates/cradle-github.crt
update-ca-certificates

# 2. Point gh at the service (any Authorization sent by the box is ignored and replaced)
export GH_HOST=github.cyac.internal
export GH_ENTERPRISE_TOKEN=ignored
gh api user
git clone https://github.cyac.internal/<owner>/<repo>.git
# Plain HTTP also works for git without installing the CA:
git clone http://github.cyac.internal/<owner>/<repo>.git
```

Notes:

- Every box on a network routed to the service shares the connected GitHub account's permissions.
- Disconnecting removes the token stored in Cradle; revoke the OAuth app in GitHub settings to invalidate it upstream.
- Browser-originated cross-origin requests and CORS preflights to the service are refused so web pages opened in a box's browser cannot use the connected account.
- Archive tarballs, release asset downloads, and Actions logs redirect to other GitHub hosts (such as `codeload.github.com` and `objects.githubusercontent.com`); route those hosts separately if boxes need them. Git LFS is not proxied.

### Secrets

A secret belongs to a tenant, and only its services can use it, as `secret:<secret>`:

```sh
cradle secret set nanogpt               # asks for the value, or reads stdin
cradle secret set nanogpt ./key         # reads a file
cradle secret list                      # also shows which services use them
cradle secret unset nanogpt
```

- `cradle` stores secrets in `/var/lib/cradle/secrets/<tenant>/<secret>` (directories **0700**, files **0600**) and never displays their values. Secrets can be up to **64 KiB**; a trailing line break is stripped.
- Updating a secret restarts the running services that use it.
- A secret in use by a service can't be removed, and a tenant with secrets can't be removed.
- Boxes don't receive secrets; images use [credentials](boxes-and-runtimes.md#credentials) instead.
- With sops-nix or agenix, pass the file path they write, such as `/run/secrets/nanogpt`.

### Your own units

`cradle` adds a drop-in to each `Unit=` that puts it in the service's namespace. Everything else about the process is up to the unit: its sandbox, its secrets (`LoadCredential=`), its restarts.

Don't enable these units. The routes that lead to a service start it, and without its `service` a unit runs in the host's namespace.

In the example below, `cradle`'s binaries are in `/usr/bin`. On NixOS, use `${config.services.cradle.package}/bin`.

### WireGuard

`Type=wireguard` runs `cradle-wg` as an exit on `wg0`, configured from a `wg-quick` file:

```sh
cradle secret set mullvad ./mullvad.conf
cradle service create mullvad --type wireguard --config-file secret:mullvad --dns 10.64.0.1
cradle attach service:mullvad direct
cradle attach dev mullvad
```

The [admin panel](admin-panel.md#services) does all of this in one form, including pasting the `wg-quick` configuration into a new secret.

| Flag | Is |
| :--- | :--- |
| `--config-file` | Source of the `wg-quick` file: `secret:<secret>` or a host file path (readable by root; no spaces, quotes, or backslashes). Required. |
| `--dns` | The IPv4 resolver to use through this exit (default `1.1.1.1` and `1.0.0.1`). |

- IPv4 `Address=` and `MTU=` entries are applied; IPv6 addresses are skipped.
- `DNS=` in the file is ignored by `cradle-wg`. Set it with `--dns` (the panel pre-fills it from the pasted config).
- Hooks (`PreUp=`, etc.), `Table=`, and `SaveConfig=` are rejected.
- The encrypted packets follow the service's own routes. A public endpoint needs `Route=default service:direct`.
- Two interfaces must not use the same key.
- `cradle` refuses a secret without an IPv4 `Address=`, a `PrivateKey=`, and a `[Peer]` with a `PublicKey=`, or with a malformed key or unsupported `wg-quick` setting. It doesn't check a host file.
- If the tunnel can't start, for example because the endpoint's name doesn't resolve, systemd tries again every few seconds. Changes don't wait for it: the panel and `systemctl status cradle-service@mullvad.default` tell whether it runs.

If you prefer to manage your own systemd unit instead of `Type=wireguard`:

```sh
cradle service create mullvad --unit mullvad.service --exit wg0 --dns 10.64.0.1
cradle attach service:mullvad direct
```

```ini
# mullvad.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/cradle-wg up wg0 %d/conf
ExecStop=/usr/bin/cradle-wg down wg0
LoadCredential=conf:/etc/wg/mullvad.conf
DynamicUser=yes
AmbientCapabilities=CAP_NET_ADMIN
CapabilityBoundingSet=CAP_NET_ADMIN
```

## DNS

`cradle-dns@<tenant>` runs `cradle dns <tenant>` unprivileged (`DynamicUser=yes`) in the router's network namespace, and serves port **53** over UDP and TCP on every leg. It has two helpers with `CAP_NET_ADMIN`: `cradle-map@<tenant>` sets the real address behind a virtual IP, and `cradle-egress@<tenant>` runs the [egress audit](#egress-audit).

- The daemon writes a zone file per tenant to `/run/cradle-dns/<tenant>.json`, which `cradle dns` rereads at most once per second.
- Answers depend on the client's source address. A client resolves the names it has routes for, and a box also `<name>.cyac.internal` for the boxes on its own network. Unknown sources are refused.
- Other names go to the resolver of the client's `default` exit, through that exit. Without a `default`, they are refused.
- An exit's resolver is its `DNS=` (defaults to **1.1.1.1** and **1.0.0.1**).
- A box's `/etc/resolv.conf` contains only `nameserver <DNS>`. `Domains=cyac.internal` is written to `/etc/systemd/network/10-cyac.network`, so bare `<name>` works only if `systemd-networkd`/`systemd-resolved` handle DNS.
- `cradle-dns` caches forwarded `NOERROR` and `NXDOMAIN` replies per exit (up to **4096** entries, **1-hour** max TTL, **30s** default TTL).
- On upstream failure, `cradle-dns` serves stale cache entries for up to **1 hour**.
- Forwarded queries retry UDP twice (**2s** each) and fall back to TCP on truncated replies. Concurrency is capped at **256** for each of UDP and TCP, and per client at **32** UDP queries and **16** TCP connections.
