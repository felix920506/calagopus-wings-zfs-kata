# Calagopus Wings on ZFS, with game servers in Kata microVMs

A worked setup for a [Calagopus](https://calagopus.com) Wings node running in Docker, that:

1. stores every game server on **its own ZFS dataset** with the disk limit enforced as a ZFS `refquota`,
2. uses **ZFS snapshots as the backup driver**, and
3. runs every **game server and installer inside a Kata Containers microVM**, so a kernel
   local-privilege-escalation (LPE) inside a server only gets root in a throwaway VM, not on the node.

Wings itself and its helper containers keep running as normal containers on `runc`. The
routing is done by a small Docker API proxy (`proxy/`), so **the Wings image is not modified**.

> **Status:** experimental. It has been tested end to end with one vanilla Minecraft server
> (install, start, console, LAN connection), but not with heavy load, many servers, or every
> Wings feature. Read [Known limitations](#known-limitations) before you put players on it.

## Why

Containers share the host kernel. Seccomp, AppArmor, dropped capabilities and user
namespaces make kernel bugs harder to reach, but an LPE that works inside the container
still owns the host, and new ones keep turning up. A hardware virtualisation boundary is the standard
defence: each server gets its own guest kernel. Wings has no VM executor and no option to
pick a Docker runtime, which is what this repository works around.

## How it fits together

```
 panel ──► Wings (container, runc, privileged, /dev/zfs)
             │  docker API
             ▼
   calagopus-docker-proxy  (host systemd service)
     │  POST /containers/create that mounts .../volumes/<uuid>
     │    → HostConfig.Runtime = "kata"
     │    → drop /sys/class/dmi/* mounts, mount a direct-DNS resolv.conf
     │  everything else → passed through unchanged
     ▼
   dockerd ──► runc:  Wings, firewall/bandwidth helpers, tundra
           └─► kata:  game servers + installers  (QEMU/KVM microVM each)
                        └─ /home/container = ZFS dataset <pool>/server-<uuid> (virtio-fs)
```

## Tested with

| Component | Version |
|---|---|
| Host | Ubuntu, kernel 7.0, AMD Ryzen 9 3950X, bare metal |
| OpenZFS | 2.4.1 (host module), 2.4.4 (userland in the Wings image) |
| Docker Engine | 29.10.1 (containerd snapshotter) |
| Calagopus Wings | 1.2.11 (`calagopus/wings:latest`) |
| Kata Containers | 4.3.1 static release, Rust runtime (`runtime-rs`) + QEMU |
| Go (proxy build) | 1.25 |

## Repository layout

| Path | What |
|---|---|
| `proxy/` | `calagopus-docker-proxy`: source, unit tests, `build.sh` |
| `deploy/compose.yml` | The Wings compose file used on the node |
| `deploy/wings-config-changes.yml` | The two keys changed in Wings' `config.yml` |
| `deploy/daemon.json` | `/etc/docker/daemon.json`: registers the `kata` runtime (default stays `runc`) |
| `deploy/calagopus-docker-proxy.service` | systemd unit for the proxy |
| `deploy/kata/install-override.sh` | Writes the Kata config override (memory reclaim) |
| `scripts/` | Checks used while building this: ZFS mount propagation, Kata DNS, memory reclaim, Minecraft ping |
| `docs/findings.md` | What broke along the way, why, and the measurements |

## Before you start

* A dedicated host with no live servers, an existing Calagopus panel, and Wings already
  running from `docker compose` (the paths below assume `~/calagopus-wings/` with `compose.yml`
  and `config/config.yml`, and Wings' default `/var/lib/calagopus-wings`).
* A ZFS pool. The examples use a pool named `tank`; replace it with yours.
* A CPU with hardware virtualisation (AMD-V/SVM or Intel VT-x), which you must be able to
  enable in the firmware.
* Everything below runs as root on the node (`sudo -i`).

Back up `compose.yml` and `config/config.yml` before each step.

---

## Step 1: Put server storage on ZFS, one dataset per server

Stop Wings, then move `/var/lib/calagopus-wings` onto a dataset, with `volumes` as a child:

```sh
cd ~/calagopus-wings && docker compose down

mv /var/lib/calagopus-wings /var/lib/calagopus-wings.pre-zfs
zfs create -o mountpoint=/var/lib/calagopus-wings tank/calagopus
zfs create tank/calagopus/volumes            # inherits .../volumes as its mountpoint
chmod 755 /var/lib/calagopus-wings; chmod 700 /var/lib/calagopus-wings/volumes

# copy existing state across (keeps the SFTP host key in volumes/.sftp)
cd /var/lib/calagopus-wings.pre-zfs && tar -cf - . | tar -C /var/lib/calagopus-wings -xpf -
```

In `compose.yml` (see [`deploy/compose.yml`](deploy/compose.yml)):

* `privileged: true` and `devices: [/dev/zfs:/dev/zfs]`, so Wings can run `zfs` and mount datasets.
  (The Calagopus docs also describe a narrower `cap_add: [SYS_ADMIN, SYS_RAWIO]` +
  pool-device variant.)
* Mount `/var/lib/calagopus-wings` with **`propagation: rshared`**. Without it, the datasets
  Wings mounts inside its own container never reach the host, and Docker bind-mounts the
  *empty* directories underneath into your game servers.

In `config.yml`, set `system.disk_limiter_mode: zfs_dataset`.

Start Wings again and check that a dataset created inside the container is visible everywhere:

```sh
docker compose up -d
sh scripts/zfs-propagation-test.sh      # expects "hello" from host and from a fresh container
```

New servers are created as **`<pool>/server-<uuid>`** directly under the pool root (that's how
Wings names them), mounted at `/var/lib/calagopus-wings/volumes/<uuid>`. Existing servers need
`wings migrate-disk-limiter` (see the Calagopus ZFS disk limiter docs).

> The node's disk total/free in the panel still shows the **root filesystem**, not the pool.
> Wings 1.2.11 hard-codes `/` for node disk stats (`application/src/stats.rs`). Per-server
> usage and quotas are correct.

## Step 2: Use ZFS snapshots for backups

This is set in the panel, not on the node:

1. **Admin → Storage → Backup Configurations → Create**, set **Backup Disk** to **ZFS** (no extra
   fields), leave **Shared** off, click **Test** against your node, then **Save**.
2. **Admin → Nodes → (your node)**: set **Backup Configuration** to it. (Or set it on the location.
   The order is server → node → location.)

The ZFS driver only works for servers that are their own dataset, which is what step 1 does.
Snapshots live on the same pool as the server, so they are **not off-host backups**.

## Step 3: Enable KVM

```sh
ls -l /dev/kvm || dmesg | grep -i -E 'svm|vmx'
```

`SVM disabled (by BIOS)` (or no `/dev/kvm`) means you must enable **SVM Mode** (AMD) or
**Intel Virtualization Technology** in the firmware and reboot. The ZFS datasets mount before
Docker at boot, so Wings comes back on its own.

## Step 4: Install Kata Containers

Use a release that has been out for a while. Verify the published SHA-256:

```sh
V=4.3.1
curl -fLO https://github.com/kata-containers/kata-containers/releases/download/$V/kata-static-$V-amd64.tar.zst
gh api repos/kata-containers/kata-containers/releases/tags/$V \
  --jq ".assets[] | select(.name==\"kata-static-$V-amd64.tar.zst\") | .digest"   # compare with:
sha256sum kata-static-$V-amd64.tar.zst

zstd -d kata-static-$V-amd64.tar.zst -o kata.tar && tar -C / -xf kata.tar && rm kata.tar
ln -sf /opt/kata/runtime-rs/bin/containerd-shim-kata-v2 /usr/local/bin/containerd-shim-kata-v2
```

The 4.x `kata-static` archive ships only the Rust runtime (`/opt/kata/runtime-rs/`); there is no
`kata-runtime check` binary in it.

Register Kata with Docker **without** making it the default ([`deploy/daemon.json`](deploy/daemon.json)):

```sh
install -m 644 deploy/daemon.json /etc/docker/daemon.json
systemctl restart docker
docker run --rm --runtime kata busybox:1.37 uname -r    # prints the guest kernel, not the host's
```

Do **not** set `"default-runtime": "kata"`. Wings cannot run in a VM at all (it needs the Docker
socket, host PID/cgroup/network namespaces, `/dev/zfs` and mount propagation), and its
firewall/bandwidth helpers start without errors but stop working (see [findings](docs/findings.md#1-everything-in-kata)).

## Step 5: Let VMs give memory back

By default a Kata VM keeps every page it has ever touched: after the guest frees 1.5 GB, QEMU
still holds it. Turn on virtio-balloon free page reporting:

```sh
sh deploy/kata/install-override.sh   # writes /etc/kata-containers/runtime-rs/configuration.toml
sh scripts/balloon-test.sh           # RSS should fall from ~1.8 GB back to ~0.4 GB within ~20 s
```

Re-run `install-override.sh` after every Kata upgrade. It copies the new default and flips one
setting. (A `config.d` drop-in was not picked up by Kata 4.3.1 when the base config is a symlink.)

## Step 6: Install the proxy

```sh
sh proxy/build.sh                                   # runs gofmt/vet/tests, builds a static binary
install -m 755 proxy/calagopus-docker-proxy /usr/local/bin/
install -m 644 deploy/calagopus-docker-proxy.service /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now calagopus-docker-proxy
journalctl -u calagopus-docker-proxy -n 5
```

Rules, applied only to `POST /containers/create`:

| Condition | Action |
|---|---|
| A mount or bind source under `/var/lib/calagopus-wings/volumes/` and no runtime requested | `HostConfig.Runtime = "kata"` |
| ↳ and a mount targets `/sys/class/dmi/…` | Dropped: the Kata guest kernel has no DMI sysfs, so Wings' per-server `product_uuid` mount fails container creation with `Read-only file system` |
| ↳ and no `/etc/resolv.conf` mount | Adds a read-only `resolv.conf` with the request's `Dns`/`DnsOptions`/`DnsSearch`: Docker's embedded DNS `127.0.0.11` is unreachable from a VM |
| Anything else | Unchanged |

Every decision is logged in the journal. The socket (`/run/calagopus-docker-proxy/docker.sock`) is
root-only and **as powerful as the Docker socket**.

## Step 7: Point Wings at the proxy

In `compose.yml` ([`deploy/compose.yml`](deploy/compose.yml)):

* replace the `/var/run/docker.sock` mount with
  `"/run/calagopus-docker-proxy/:/var/run/calagopus-docker-proxy/"`. Mount the **directory**, so a
  proxy restart (new socket inode) doesn't leave a stale mount, and leave no direct Docker socket in
  the container, so Wings can't bypass the proxy;
* add `runtime: runc` to the Wings service, as a safety pin.

In `config.yml` set `docker.socket: /var/run/calagopus-docker-proxy/docker.sock`
([`deploy/wings-config-changes.yml`](deploy/wings-config-changes.yml)).

```sh
cd ~/calagopus-wings && docker compose down && docker compose up -d
for c in $(docker ps -q); do docker inspect -f '{{.Name}} {{.HostConfig.Runtime}}' $c; done
# wings and calagopus-wings-firewall-* should both say runc
```

## Step 8: Verify with a real server

1. Create a server in the panel and let the installer run. The proxy journal should show
   `<uuid>_installer: server volume mount -> runtime "kata"`. If the installer can't resolve
   hostnames, the DNS rewrite isn't applied; `scripts/kata-dns-check.sh` shows the difference.
2. Start it and check on the node:
   ```sh
   docker inspect -f '{{.HostConfig.Runtime}}' <uuid>      # kata
   zfs list tank/server-<uuid>                              # its own dataset, refquota = disk limit
   ```
3. From another machine: `python3 scripts/mc-status.py <node-ip> <port>` (Minecraft Java).
4. Take a backup in the panel, then `zfs list -t snapshot`.

---

## Known limitations

* **Memory.** Each VM costs about 300 MB of host RAM when idle. With free page reporting the host gets back
  memory the guest *frees*, but Java rarely returns heap to the OS. Consider
  `-XX:G1PeriodicGCInterval=60000` in the startup command (untested here). Guest page cache
  is not reclaimed until the VM is under memory pressure, and file data is cached both in
  the guest and in the host's ZFS ARC.
* **Reported memory limit.** Wings reports a Kata server's memory *limit* as the host's total RAM.
  The real limit is enforced by the VM's size.
* **Terminal path.** Server consoles get a working terminal (`isatty`, `/dev/tty`, `stty` all work;
  console input/output works), but `ttyname()` fails because Kata's agent creates the pty in the
  guest's `/dev/pts`, not the container's. `tty`, `screen` and similar report "not a tty".
* **`docker exec -it` into a Kata server** gets no TTY (Kata `runtime-rs`). Wings doesn't use TTY exec.
* **No container-name DNS** on `calagopus_nw` for sandboxed servers, because the embedded resolver is bypassed.
* **No per-server hardware UUID** (`system.machine_id`) inside VMs. `/etc/machine-id` still works.
* **Not yet verified:** ZFS snapshot backup/restore against a Kata server, bandwidth limits,
  per-server firewall rules, server transfers, many concurrent servers.
* The **Kata guest kernel, QEMU, virtio-fs and the host's KVM** are now the security boundary.
  Keep the host and Kata updated. Wings itself still runs privileged on the host.

## Rollback

```sh
# send all containers back to runc
cp ~/calagopus-wings/config/config.yml{,.bak} && sed -i 's#^  socket: .*#  socket: /var/run/docker.sock#' ~/calagopus-wings/config/config.yml
# restore the docker.sock mount in compose.yml, then:
cd ~/calagopus-wings && docker compose down && docker compose up -d
systemctl disable --now calagopus-docker-proxy
```

Kata can stay installed and unused. Remove `/etc/docker/daemon.json` and `/opt/kata` to drop it
entirely. Undoing the ZFS layout is a data migration. Don't attempt it with live servers.

## License

MIT, see [LICENSE](LICENSE). Calagopus and Kata Containers are separate projects with their
own licenses. This repository only contains configuration and a small proxy.
