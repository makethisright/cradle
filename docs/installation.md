# Installation, NixOS, and Project Status

## Host Requirements

- Linux with systemd, root privileges, and a ZFS pool (`$CRADLE_ZFS`, for example `rpool/cradle`).
- Tools on `PATH`: `ip` (`iproute2`), `nft`, `mount` and `umount`, `cp`, `zfs`, `mkfs.ext4`, `dumpe2fs`, `e2fsck`, `resize2fs`, GNU `tar`, `sysctl` (`procps`), and `wg` (for `cradle-wg`).
- CA certificates (for example `/etc/ssl/certs/ca-certificates.crt`), for pulling images and for `cradle-inject` and `cradle-github` with `https` upstreams.
- For boxes: `/dev/kvm`, `cloud-hypervisor`, `/var/lib/cradle/vmlinux`, and `cradle-init`.
- `cradle` loads `cradle-init` from `$CRADLE_INIT`, or from the directory containing `cradle`.
- Without `-tags embedpages`, `cradle` and `cradle-proxy` load themed HTML pages and admin panel assets from `$CRADLE_PAGES`, then `../share/cradle/pages` relative to the executable, then `/usr/share/cradle/pages` (falling back to minimal built-in HTML pages, with the admin panel returning 404). With `-tags embedpages`, the pages are embedded in the binaries and `$CRADLE_PAGES` can still override them at runtime.
- `cradle daemon` runs as root, from a service that must be called `cradle.service`, with `Type=notify`. Enable the service, because it writes and starts the units of the boxes after a boot. Set `KillMode=mixed` and a generous `TimeoutStopSec=` (such as **5min**): the daemon runs filesystem checks and resizes, and killing them mid-operation can damage the filesystem.
- If another host firewall drops forwarded traffic, allow forwarding for the `direct` services' host interfaces (`crgw*`).

### Guest Kernel Requirements

The guest kernel requires ext4, `virtio-pci` with `virtio-blk` and `virtio-net`, `CONFIG_IP_PNP`, `CONFIG_BLK_DEV_INITRD`, `CONFIG_VIRTIO_VSOCKETS`, and on `x86_64`, `CONFIG_PVH` and ACPI. The flake's `guest-kernel` package includes these plus TUN, policy routing, and nftables for Tailscale inside boxes, veth, bridge, dummy, and WireGuard devices and netem for network testing, overlayfs and bridge netfilter for Docker, and CPU quotas, pressure metrics, VXLAN, IP sets, and the netfilter modules kube-proxy and CNIs use for Kubernetes.

## Nix and NixOS

- `nix build .#cradle` builds the standalone Go binaries (`cradle`, wrapped with all host tools except `zfs`, which must match the host kernel; `cradle-proxy`; `cradle-inject`; `cradle-github`; `cradle-wg`; `cradle-migrate`; static `cradle-init` in `libexec/cradle`; and shell completions) with no dependency on `pages` or `cy-design-system`.
- `nix build .#pages` builds `cradle-pages` from `internal/pages/web` and `internal/panel/web` using [cy-design-system](https://github.com/makethisright/cy-design-system) (pinned in `flake.nix`), installed under `share/cradle/pages`.
- `nix build` (`.#default`) combines `cradle` and `pages` by building `cradle` with `-tags embedpages` so the pages are embedded in the binaries. For another theme, set `services.cradle.proxy.theme.default = "cyberacme"` on NixOS, or override `default.override { theme = "cyberacme"; }` (or `pages.override { theme = "cyberacme"; }`); `panelThemes` (`theme.selectable` on NixOS) selects the themes offered in the admin panel.
- `flake.nix` also provides `guest-kernel`.
- `nix develop` provides Go and the same toolset. Plain `go build` and `go test` work without building `pages`; to test an embedded build locally, run `nix run .#pages` first and pass `-tags embedpages`.

### NixOS Module

The module configures the host for `cradle`:

- Sets `CRADLE_ZFS`, ZFS, `tun`/`bridge` modules, and IP forwarding.
- Creates the `cradle` group, and a group `cradle-link-<endpoint>` for each endpoint's socket.
- Installs `cradle.service`, which runs `cradle-migrate` before the daemon, and the guest kernel.
- With `proxy.domain` or `proxy.sites`, installs `cradle-proxy.service` (user `cradle-proxy`, `CAP_NET_BIND_SERVICE` only, state in `/var/lib/cradle-proxy`). `proxy.domain` is the endpoint `local`.
- For each of `relays`, installs `cradle-relay-<name>.service`, which connects the endpoint of that name to [a proxy on another host](remote-proxy.md).
- Adds a systemd drop-in for `cradle-box@` to set `CRADLE_ZFS`, add host `zfs` to `PATH`, and order after `zfs.target`.
- Exposes `services.cradle.package` to override the package.

```nix
{
  inputs.cradle.url = "github:makethisright/cradle";

  outputs = { nixpkgs, cradle, ... }: {
    nixosConfigurations.host = nixpkgs.lib.nixosSystem {
      modules = [
        cradle.nixosModules.default
        {
          services.cradle = {
            enable = true;
            buildGuestKernel = true;
            # guestKernel = ./vmlinux; # or bring your own
            dataset = "rpool/cradle";
            proxy = {
              domain = "boxes.example.com";
              openFirewall = true;
            };
          };
          security.acme = {
            acceptTerms = true;
            defaults.email = "you@example.com";
          };
          # Alternate page theme: services.cradle.proxy.theme.default = "cyberacme";
          # Offline hosts: services.cradle.proxy.localCA.enable = true;
          # Optional (must be set together): certFile (Nix path) and
          # keyFile (runtime path string outside the Nix store).
        }
      ];
    };
  };
}
```

Warning: `networking.nftables.flushRuleset = true` clears the host's nftables tables for routers (`direct` uplinks), networks, and boxes on every firewall reload until those units restart.

If `net.bridge.bridge-nf-call-iptables` is `1` (Docker and Kubernetes usually set it), traffic inside a cradle network also passes the host's own firewall rules. A firewall that drops forwarded traffic by default, as Docker's can, then blocks it. Allow traffic that stays on a cradle bridge, for example with `iptables -I DOCKER-USER -i crn+ -o crn+ -j ACCEPT`.

### Running Beside cyac

`cradle` was called `cyac`, and still is on `main` of `makethisright/cy`. Both can run on one NixOS host. Their units, users, directories, sockets, network interfaces, nftables tables and address ranges (`10.42.0.0/16` for `cyac`, `10.44.0.0/16` for `cradle`) differ. Give `cradle` its own ZFS dataset, domain and proxy ports:

```nix
# flake.nix
inputs.cyacrt.url = "github:makethisright/cy/main";
inputs.cradle.url = "github:makethisright/cradle";
```

```nix
# a module of the host
{
  imports = [ cyacrt.nixosModules.default cradle.nixosModules.default ];
  services.cyac = { enable = true; dataset = "rpool/cyac"; /* ... */ };
  services.cradle = {
    enable = true;
    buildGuestKernel = true;
    dataset = "rpool/cradle";
    proxy = {
      domain = "cradle.example.com";
      httpPort = 8080;
      httpsPort = 8443;
      localCA.enable = true; # Let's Encrypt only connects to 80 and 443
    };
  };
}
```

- The module refuses to build if `cradle` has `cyac`'s dataset or ports.
- The systemd units that you write for services can't be shared. Each belongs to one network namespace, so write a second one for `cradle`.
- `cradle` doesn't read `cyac`'s state, and can't import its exports. [Copy a disk by hand](boxes-and-runtimes.md#copying-a-disk-by-hand) to move a box.
- Boxes see the same interface under both: the image labels `cyac.nullvoid.space/*`, the files in `/run/cyac`, and the domain `cyac.internal`. The same images therefore work with both.

## Upgrading

`cradle-migrate` upgrades the state of an older version, and does nothing if it is current. The NixOS module runs it before each start of the daemon. On other hosts, add it to `cradle.service` as `ExecStartPre=`. It needs `$CRADLE_ZFS`, and `zfs`, `systemctl` and `systemd-run` on `PATH`. If it fails, the daemon doesn't start. `journalctl -u cradle` shows why, and the next start continues the migration.

A migration can't be undone, and copying `/var/lib/cradle/*.db` alone is not enough to roll back because datasets, logs, and credentials are also renamed. Before an upgrade that has a migration, stop the daemon, snapshot `$CRADLE_ZFS` recursively, and back up `/var/lib/cradle`.

### Egress Portals

`Egress=` on networks is replaced by [portals](specs/portals.md). When the daemon opens a database with `Egress=enforce` on a network that has a `default` route, it moves that route behind `<network>-egress.<tenant>` in `enforce` mode with no allow rules (refusing all domains until allowed) and restarts running boxes on formerly-enforcing networks to remove the old bridge rules. To restore traffic while you build an allowlist, switch the portal to audit mode and then promote observed domains:

```sh
cradle portal set <portal> --mode audit
cradle portal allow-observed <portal> --enforce
```

### Full Names in the Default Tenant

Objects of the tenant `default` used to have no tenant in their name on the host: `web` is now `web.default`. The migration renames their disks, logs and credentials, and stops what runs under the old names, including boxes. Once the daemon is up, the same units start again under their new names.

What you have to change yourself:

- Exposed ports move from `https://<port>.<box>.<root domain>` to `https://<port>.<box>.default.<root domain>`. The old hostnames stop working, and the proxy gets new certificates. The wildcard DNS record stays the same.
- Scripts and units that name `cradle-box@web`, `/var/lib/cradle/disks/web` or `$CRADLE_ZFS/boxes/web` need `web.default`. So do clients of the API. CLI commands don't change.

## Releases and Versioning

Versions follow [PrideVer](https://pridever.org) (`PROUD.DEFAULT.SHAME`) and are stored in [VERSION](../VERSION). Nix builds inject it and the commit into `internal/version` via `-ldflags`, so `cradle version` prints `0.1.1 (092066c)`. Plain `go build` reports `dev` with the commit from Go's build info.

To release (`.github/workflows/release.yml`):

1. Dispatch the **release** GitHub Actions workflow with `proud`, `default`, or `shame`. It updates `VERSION`, regenerates `CHANGELOG.md`, and opens a pull request titled `Release v<x.y.z>`. To do this by hand, or to set an exact version, run `scripts/release.sh proud|default|shame|<x.y.z>`. The script only changes the two files, so open the pull request with that title yourself.
2. Merge the pull request into `main`. When `VERSION` changes on `main`, the **release** workflow tags the merge commit `v<x.y.z>` and publishes the GitHub release with its `CHANGELOG.md` section.

## Testing Status

CI (`.github/workflows/go.yml`) builds `.#cradle` and runs `gofmt`, `go vet`, `go test`, `staticcheck`, and `deadcode` (warning annotations, non-failing) on every pull request and push to `main`. `go test` checks golden outputs for `internal/units` and `internal/render`, and validates rendered nftables scripts with `nft -c` when `nft` and user namespaces are available.

### Tested

- Pure stages (`conf`, `units`, `render`) and `nft -c` validation via `go test`.
- Seeding a box and bringing up its network on a NixOS host with KVM, before disks were ZFS zvols.
- With the removed `runc` runtime, prior to conf files: image `USER`, proxy auth/header/cookie stripping, and **404**/**502** responses.
- `cradle-init` initramfs under QEMU (TCG) with the flake kernel (busybox in all three modes and a NixOS disk).
- Exec agent protocol over a pipe.
- The daemon's units, live route changes and a reboot, in a systemd 259 container without VMs.
- On a NixOS host with KVM and ZFS, with an Alpine image in `command` mode: seeding a box, `cradle box run`, the `direct` service and DNS, exposed ports with tokens and browser sign-in, access requests from a VM, exporting and importing a box, restarting the daemon under running boxes, `cradle box remove --purge`, a local CA, access to the socket as a member of the `cradle` group, a box with a volume, a clean stop, and `cradle box kill`.

### Not Tested Yet

- `cradle-migrate` on a real host. `go test` runs it on databases and files, without ZFS or systemd.
- Reseeding a box and [copying a disk by hand](boxes-and-runtimes.md#copying-a-disk-by-hand) on a real ZFS host.
- `cradle` and `cyac` running on one host. The NixOS configuration of both together has been evaluated.
- Routes to services other than `direct` with VMs. They were tested under systemd with real WireGuard, but with network namespaces in place of the boxes.
- Boxes in `init` mode on ZFS, and stopping one while it boots.
- Stopping a box while a new image is formatted, a volume is filled or a data disk grows.
- [A proxy on another host](remote-proxy.md). `go test` runs the tunnel between two ends in one process.
- Online disk growth in a VM.
- `exeuntu` `/etc/fstab` compatibility with a bare ext4 `/dev/vda`.
- Real ACME issuance.

### Not Built Yet

- API socket authentication (beyond the `SO_PEERCRED` root check on state updates).
- Terminal resize forwarding in `cradle box run` and the admin panel shell. The guest gets the terminal size once, when the command starts.
- Exit status propagation in `cradle box run`. The admin panel shell shows it.
- SSH front door.
- Cloud Hypervisor `--landlock` confinement.
- Auto-starting stopped boxes on proxy request.
- Multi-network boxes.
- Per-box secrets in services (services currently receive only the box source IP).
