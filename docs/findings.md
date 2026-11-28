# Findings

Notes from building this setup on one node. Commands and numbers are from that host
(kernel 7.0, OpenZFS 2.4.1, Docker 29.10.1, Wings 1.2.11, Kata 4.3.1 runtime-rs + QEMU).

## ZFS

**Mount propagation is the critical detail.** Wings runs `zfs create` inside its container, and
ZFS mounts the new dataset in *the container's* mount namespace. Game-server containers are
created by dockerd on the host, from host paths. With a default (`rprivate`) bind mount the host
never sees the dataset, and servers would get the empty directory underneath it.
`propagation: rshared` on the `/var/lib/calagopus-wings` bind fixes it (`/` on the host is
`shared` by default on systemd distros). `scripts/zfs-propagation-test.sh` checks it.

**Dataset naming.** Wings finds the pool by the longest matching mountpoint for the volumes
path, then creates `<pool>/server-<uuid>`, always directly under the pool root (not under the
dataset that covers the volumes directory), with an explicit `mountpoint` and `refquota`.
Server datasets therefore inherit properties from the pool root.

**Quota test pitfall.** Writing zeros "exceeded" a 1G `refquota` because lz4 compresses zeros
to nothing. Test with `/dev/urandom`; then writes stop at about 1023 MB.

**Node disk stats.** Wings' node stats use the filesystem mounted at `/` in its container
(`application/src/stats.rs`: `disks.iter().find(|d| d.mount_point() == Path::new("/"))`). That is
the overlay rootfs on the host's root disk, so the panel shows root's free space whatever the
data path is. Moving `/var/lib/calagopus-wings` onto ZFS doesn't change it. Putting
`/var/lib/containerd` (and `/var/lib/docker`) on ZFS would, because overlayfs reports the upper layer's
filesystem. That was not done here.

## 1. Everything in Kata

Setting `"default-runtime": "kata"` and recreating the Wings stack:

| Wings needs | Under Kata |
|---|---|
| `privileged: true` | Container creation fails: `get host path failed` (Kata can't map every host device) |
| Docker socket bind | Fails: `agent create container … Input/output error` (no Unix sockets over virtio-fs) |
| `pid: host` | Starts, but sees the VM's 3 processes |
| `cgroup: host` | Starts, but sees the VM's cgroup root |
| `network_mode: host` | Starts, but only has the VM's loopback |
| `/dev/zfs` | The device node appears, but `Failed to initialize the libzfs library` (no ZFS in the guest kernel) |
| `rshared` bind | Files are visible; mounts made in the VM can't propagate back |

With Wings pinned to `runc`, its **firewall helper** (`network_mode: host`, `NET_ADMIN`, nftables)
still started under Kata, *without errors*, inside a VM with only `lo`. Its rules would never touch
real traffic. The bandwidth helper has the same design. This is why the proxy routes by "mounts a
server volume" instead of making Kata the default.

## 2. A game server under Kata

A container built like Wings' server containers (read-only rootfs, Wings' capability drops,
`no-new-privileges`, limits, `calagopus_nw`, published ports, UID 988) on its own dataset worked:

* guest kernel 6.18.56 (host 7.0.0)
* files both ways over virtio-fs with the right ownership; `refquota` enforced
* ZFS snapshot taken while running contains the latest data
* inbound TCP and UDP from the LAN; `docker attach` console input; `docker logs -f`, `stats`,
  `events`, `cp`; SIGTERM delivered (stop takes about 0.3 s longer than with runc)

### Problems that only a real Wings server showed

**`Read-only file system (os error 30)` from the agent.** With `system.machine_id` enabled, Wings
bind-mounts a per-server file over `/sys/class/dmi/id/product_uuid`. The Kata guest kernel has no
DMI sysfs, so the mountpoint doesn't exist and can't be created on the read-only `/sys`. Testing
the mounts one at a time pinned it down. `/etc/machine-id`, the read-only rootfs and the
`.trash` tmpfs were all fine. The proxy drops `/sys/class/dmi/` mounts for Kata containers. Inside
a VM the host's UUID isn't visible anyway.

**Installer "succeeded" but downloaded nothing.** `curl: (6) Could not resolve host`. On
user-defined networks Docker sets `nameserver 127.0.0.11` (its embedded resolver, served from
inside the container's host-side network namespace). In a VM that address is the guest's own
loopback, so lookups time out. Direct queries to `1.1.1.1` worked from the same VM. The proxy mounts a
`resolv.conf` built from the create request's `Dns`/`DnsOptions`/`DnsSearch` (which Wings fills
from `docker.network.dns`). Docker skips its own resolv.conf handling when one is mounted.

### Terminal

Wings creates servers with `Tty: true` and `OpenStdin: true`. Under Kata:

| Check | runc | kata |
|---|---|---|
| `[ -t 0 ]`, `[ -t 2 ]` (`isatty`) | yes | yes |
| open `/dev/tty` | works | works |
| `tty` (`ttyname`) | `/dev/pts/0` | `not a tty` |
| `ls /dev/pts` in container | `0 ptmx` | `ptmx` |
| console input via attach (with a pty on the client) | works | works |
| `docker exec -it … tty` | `/dev/pts/N` | `not a tty` (also on the direct Docker socket) |

The pty exists but lives in the guest's devpts, not the container's, so only path lookups fail.

## 3. Memory

Idle VM: about 280–310 MB of host RSS. Measured with `scripts/balloon-test.sh` (allocate and free 1.5 GiB):

| | idle | after free | +10 s | +25 s |
|---|---|---|---|---|
| default config | 307 MiB | 1,798 MiB | 1,798 MiB | 1,800 MiB |
| `reclaim_guest_freed_memory = true` | 307 MiB | 1,797 MiB | 511 MiB | 375 MiB |

Without the setting, QEMU has no balloon device at all (the guest driver is loaded but there is no
device). With it, QEMU gets `virtio-balloon,free-page-reporting=on`. A `config.d` drop-in next to
`/etc/kata-containers/runtime-rs/configuration.toml` (a symlink to the default) had no effect. A full
copy of the config did.

A real Minecraft server (2 GB limit, idle, 0 players): QEMU RSS about 770 MiB, Java about 480 MiB in
the guest.
