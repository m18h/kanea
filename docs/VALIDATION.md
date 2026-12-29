# Validation: what has been exercised on real hardware

Most of what this platform claims is covered by tests, and those claims are
kept honest by CI. A handful are not coverable that way: §21's UX budget is a
stopwatch on a human being, the kernel floor needs the kernel, and functions
end to end need a node with a datapath. This page is where those runs are
recorded, so that a reader can tell which claims have evidence behind them and
which are still assertions.

It is deliberately a short page with dates on it. "We ran it once on a laptop"
is not a durable record, and a claim whose evidence nobody can find is
indistinguishable from one nobody checked.

| Claim | Where it is claimed | Evidence |
|---|---|---|
| `init` → first HTTPS ≤ 5 min on a fresh VM | §21 UX, §20 | [§1](#1-init--first-https), **pending** |
| Functions end to end on a node | §20, the functions exit criterion | [`spikes/wasm-functions/REPORT.md`](../spikes/wasm-functions/REPORT.md) check H, **harness written, run pending** |
| Kernel floor ≥ 5.10 | §21 Platform | [`spikes/ebpf-datapath/REPORT.md`](../spikes/ebpf-datapath/REPORT.md) Kernel A, **pending**; run `go test -tags bpfload` on the node |
| S3 interoperability | §15.3 | `s3-interop` CI (MinIO, both addressing styles); real providers via `s3-cloud.yml`, **pending secrets** |
| OOM kills are attributed, not guessed | §17, §5.2.11 (v1.68) | [§5](#5-oom-attribution-v168), **pending** |
| Intel GPU occupancy is real and reaches the dashboard | §9.1, §17 (v1.96) | [§12](#12-intel-gpu-occupancy-v196), **confirmed 2026-08-21** |
| A `USER <non-root>` build step cannot reach the metadata service | §10.2, §14 A10 (v1.105) | [§8](#8-a-build-cannot-reach-the-metadata-service-v175-v1105) check ③, **pending** |
| :80 binds with no capability; restricted runs drop-ALL | §6.2 R13 (v1.105) | [§13](#13-the-v1105-posture-on-a-real-alloc), **pending** |
| Components at containerd 2.4.2 / runc 1.5.3 / buildkit 0.35.1 run the lifecycle, build and wasm spikes | `internal/provision/components.json` | **pending**; re-run `spikes/containerd-lifecycle`, `spikes/kaniko-build`, `spikes/wasm-functions` |
| An installed node migrates its unit flags into kanea.hcl on upgrade, with no workload restart | §15.1 (v1.115) | **pending**; on a VM with the previous release: `sudo kanea upgrade`, then `systemctl is-active kanead kanea-edge` (both active within 30 s), `systemctl cat kanead` shows a bare `ExecStart`, `/etc/kanea/kanea.hcl` holds the old values, `kanea ps` ages unchanged |
| A changed `acme.directory` reissues, a failed issuance is retried on the schedule, and `kanea cert renew` works against a real CA | §7.3 (v1.116) | **pending**; on a node with staging certificates issued by this release: set `directory = "production"`, restart kanead, `kanea cert list` shows every ACME row with a production issuer; `kanea cert renew <name>` moves its expiry; a name with no DNS record shows `failed` with `retry in 15m` and a `cert.failed` event |
| A secret file is owned by the uid an image-declared user runs as | §6.2 R3 (v1.119) | **pending**; deploy a `gcr.io/distroless/static:nonroot` service with a `secret:` env value and no `user` block: the alloc starts, and on the node `stat -c '%u:%g %a' /run/kanea/secrets/<alloc>/<scope>/<name>` prints `65532:65532 400` |
| A debug session joins a running task with no shell, sees what it sees, and leaves nothing behind | §16.2 (v1.120) | **pending**; against that same service: `kanea debug --image busybox:1.36 <svc> -- ps` lists the task's process as PID 1; `-- ls /proc/1/root` lists the task's root filesystem; `-- cat /proc/1/root/run/kanea/secrets/<alloc>/<scope>/<name>` prints the secret; `-- id -u` prints `65532`; `--user 0 -- ls /proc/1/root` is refused by the kernel; after each, `ctr -n kanea-<project> containers ls` shows no `.debug.` container; start an interactive session, `systemctl restart kanead`, and the next reconcile pass removes the container it left |
| The deploy events report a real rollout, a notification names its node, and a restart of kanead announces nothing | §11 (v1.124, v1.125) | **pending**; on a node with a notification channel on `deploy.*` and `service.*`: `kanea apply` a new image and the channel shows `deploy.started` (`image a → b, applied by ...`) and then `deploy.succeeded` only after `kanea ps` shows every alloc on the new image; apply an image that exits at once and `deploy.failed` arrives when the restart budget is spent, with `service.crashed` messages counting `restart N of M` before it; every message reads `on <hostname>`; `systemctl restart kanead` sends no `deploy.*` event |
| A service that stays short is announced as degraded, with why, and as recovered once it holds | §11 (v1.126) | **pending**; on the same node: deploy a one-alloc service whose command exits non-zero after it has run once (so the rollout itself succeeds), and after the restart budget is spent and a minute has passed the channel shows one `service.degraded` reading `0 of 1 allocs ready ...; alloc 0 gave up after N restarts: ...`; `kanea restart` it with a working command and `service.recovered` arrives a minute after it is running, with how long it was short; a service with an `init` step that exits 1 says `init "<name>" (1 of 1) exited with code 1, before its task could start`; `systemctl restart kanead` while a service is degraded sends no second `service.degraded`; a reboot of the node sends neither event for services that come back |
| A node with no destination keeps its change log empty, its `state.db` shrinks at the next start, and a snapshot of a large one fits in the control plane's memory | §5.2.3, §15.3 (v1.128) | [§14](#14-the-change-log-on-a-node-with-no-destination-v1128): the drop and the shrink **confirmed 2026-12-01**; the snapshot of a large file **pending**, on a node whose `state.db` is still large when a destination is set: `wrote a state snapshot` follows, `Anonymous` in `/proc/$(pidof kanead)/smaps_rollup` stays in the hundreds of MiB while it is written, and no `kanea-snapshot-*` file is left in the data directory |
| A node with a task stranded by an interrupted delete creates the alloc again by itself | §5.2.4 (v1.129) | **confirmed 2026-12-03** on the owner's node, where one alloc had been in `backoff` with `task <alloc>: already exists` since 2026-11-30 and its shim from that day was still alive. `sudo kanea upgrade --version v0.44.3`: kanead started at 10:05:13 UTC, logged `a task was already on record for a new container; deleted it and creating again` once for that alloc at 10:05:15, and `action applied` 150 ms later. `kanea ps` shows it running on the image of the deploy it had been refusing, 59 allocs running and none in backoff; the old shim is gone and `pgrep -af 'containerd-shim-runc-v2.*-id <alloc>'` prints one, started at 10:05:14; no `action failed` since the restart. Also `integration`-tested on a VM, where the state is manufactured, against containerd 2.3.3 and 2.4.2. Not exercised on a node: `Remove` finishing an interrupted delete as it happens (the node was already past that step), which only the integration test covers |
| `kanea init` on a fresh node leaves the edge enabled and running | §5.2.6 (v1.130) | **confirmed 2026-12-15** on a fresh Debian 12 VM (arm64, a build of the branch): after `sudo kanea init --listen none --admin-user admin`, `systemctl is-enabled kanea-edge` and `is-active` print `enabled` and `active`, the unit runs as `kanea-edge` with `NRestarts=0`, `ss -ltnp` shows it on `:80` and `:443`, `curl http://127.0.0.1/` answers 404 (the empty route table), and `kanea doctor` prints `ok    edge unit        enabled and running`. Doctor's two warnings were produced on the same VM by `systemctl disable --now kanea-edge` (neither enabled nor running) and then `systemctl start kanea-edge` (running but not enabled). Not exercised: an edge that fails to start during init (unit-tested only), and a node installed by an earlier release |
| An offline bundle installs the build daemon on a node with no network | §5.2.12 | **confirmed 2026-12-21** on the VM of the row below (arm64, a build of the branch): `kanea bundle create` wrote a 155 MiB bundle; with the buildkit image and every blob removed from containerd's content store and buildkit's binaries deleted, `unshare -n -- kanea install --bundle <bundle> --force` printed `installed  buildkit v0.35.1-rootless`, the image record carries the pinned index digest, `kanea-buildkit` came back active and `kanea doctor --offline` passed `version matrix` and `buildkit`. The same bundle, installed by a build of `main` before this fix, failed at `import …/images/buildkit.oci.tar: content digest sha256:c8f8…: not found`, with the image already in the store and with it removed. Not exercised: `amd64`, and a bundle published by a release (the release workflow authors them with the same command) |
| `kanea init` installs the id-mapping tools, and the build daemon starts | §5.2.12 (v1.132) | **confirmed 2026-12-21** on a fresh Debian 12 VM (arm64, a build of the branch) that had neither `newuidmap` nor the `uidmap` package: `sudo kanea init` printed `Installed the uidmap package` before the first download, apt's history shows the one command (`apt-get install -y --no-install-recommends -o DPkg::Lock::Timeout=120 uidmap`), `kanea-buildkit` was active with `NRestarts=0`, a `buildctl` build with a `RUN` step completed, and `kanea doctor` printed `ok    id mapping       newuidmap and newgidmap`. On the same VM: after `apt-get remove uidmap`, doctor warned `id mapping` and named both packages while `buildkit` still passed (the running daemon stays up); with `/var/lib/apt/lists` emptied, `kanea install` installed the package again, which is the refresh-and-retry path; after `apt-mark auto uidmap`, `kanea install` printed `Marked the uidmap package as manually installed` and a second run printed nothing; with the package removed, `kanea install --bundle` and `kanea init --bundle` were refused before anything was unpacked, with the command to run, and ran no package manager; `kanea install --dry-run` installed nothing; with `apt-get` moved aside, the install was refused naming both packages. Not exercised: the `dnf` path (unit-tested only), an install that waits on a held dpkg lock, and the owner's node, where the package was installed by hand before this release |
| `kanea init` run from a home directory leaves the edge running | §5.2.6 (v1.133) | **confirmed 2026-12-21** on fresh Debian 12 VMs (arm64, OrbStack). First the failure, with the published v0.45.2 archive unpacked in `/root` and `./kanea init` run there: init ended `kanea-edge did not start`, the journal said `Failed to execute /root/kanea: Permission denied` and `status=203/EXEC`, kanead was active. With a build of the branch at `/home/debian/dl/kanea` (the home directory at 0700) on a node with no `/usr/local/bin/kanea`: init printed `Installed this binary at /usr/local/bin/kanea; both units run that copy.`, both units' `ExecStart` name it, `kanea-edge` was enabled and active with 0 restarts, listening on `:80` and `:443` and answering HTTP. Repair of the broken node: `kanea doctor` printed `WARN edge unit kanea-edge cannot run /root/kanea (it is under /root, which the kanea-edge unit cannot see)`, and a re-run of `./kanea init` installed the copy, rewrote both units and started the edge. Refusal: with the v0.45.2 binary at `/usr/local/bin/kanea`, init run from `/root` stopped before its first question, exit 1, the installed binary and the unit byte-identical afterwards. Unchanged: a node installed by `install.sh` re-ran init with no new line and the same `ExecStart`. **Not exercised**: the `ProtectHome=yes` and `PrivateTmp=yes` halves themselves. OrbStack adds a drop-in that turns both off for every service, so on these VMs the failure came from `/root` and `/home/debian` being mode 0700; a binary under an open directory in `/home` (Homebrew's `/home/linuxbrew`) or in `/tmp` is refused by the path rule, which is unit-tested only. Also not exercised: `amd64`, and a real Homebrew install |
| `kanea init` and `kanea upgrade` under a root umask of 077 | §5.2.12 (v1.134) | **confirmed 2026-12-22** on fresh Debian 12 VMs (arm64, OrbStack). The failures first, with the published v0.45.3. Init under `umask 077` stopped at the build daemon, `Failed at step EXEC spawning /usr/local/lib/kanea/bin/rootlesskit: Permission denied`, with `/usr/local/lib/kanea`, its `.receipts` and `/etc/kanea` at 0700. On a healthy node, `kanea upgrade --version v0.45.2 --allow-downgrade` under `umask 077` left `/usr/local/bin/kanea` at 0700 and the edge at `203/EXEC`, with nothing on `:80` or `:443`. With a build of the branch: init under `umask 077` on a fresh node ended `Kanea is running`, and the mode and owner of all 76 paths within three levels of `/etc/kanea`, `/usr/local/lib/kanea`, `/var/lib/kanea`, `/var/log/kanea`, the binary and the units were identical to a v0.45.3 node installed under `022`. A re-run on the node the failed init had left opened the three directories, `kanea-buildkit` came up and init finished; its one difference from the reference was `/var/lib/kanea/containerd` at 0710, which is what any re-run sets until containerd next starts. `kanea upgrade --version v0.45.3 --allow-downgrade` under `umask 077` ended `UPGRADE SUCCEEDED` with the binary at 0755 and the edge restarted and listening. On the node the v0.45.3 upgrade had broken, `chmod 0755 /usr/local/bin/kanea` brought the edge back in seconds with nothing restarted by hand. **Not exercised**: `kanea config migrate` under `077` (the umask is unit-tested, the migration was not run), `amd64`, and a host whose sudo sets a umask of its own |
| The workload ceiling is in force, and a workload that declares no limit is killed under it | §5.2.11 (v1.135) | **confirmed 2026-12-25** on a fresh Debian 12 VM (arm64, OrbStack, 8 GiB, a build of the branch). On the node as the published v0.45.4 left it, `kanea-workloads.slice/memory.max` read `max` and doctor warned `memory.max is max, not 7.6GiB`. After the kanead restart the log said `workload memory ceiling applied` and the file held 8121761792, `MemTotal` less the 256 MiB in `kanea.slice/memory.min`; a second restart logged `already in force`. The value survived `systemctl daemon-reload` and a containerd restart. After a restart of the VM with no alloc declared, kanead created the cgroup and applied the same value before any alloc existed. **The kill**: with swap off and the reserve raised to 7700 MiB (doctor named the stale value, a kanead restart applied 301.5 MiB), the `tail /dev/zero` hog of the v1.68 checks below, with no `resources` block, was killed at 308 MiB of anonymous memory; the kernel named the workload cgroup as the limit that was hit (`constraint=CONSTRAINT_MEMCG`, `oom_memcg=…/kanea-workloads.slice`), `kanea describe` said `OOMKilled: out of memory under the node's workload ceiling (no limit declared)`, and kanead, the edge and containerd stayed up with 0 restarts. `systemctl set-property kanea-workloads.slice MemoryMax=…` was tried first and did not move the cgroup allocs are in. **Not exercised**: `amd64`, a node with swap in use, and lowering the ceiling under live workloads that hold more than it |
| The swap limit, the control plane's CPU weight, the out-of-memory order and memory admission | §5.2.11 (v1.136) | **confirmed 2026-12-26** on two fresh Debian 12 VMs (arm64, OrbStack, 8 GiB, 17 CPUs, systemd 252, a build of the branch). **A fresh install** ended with `kanea.slice/memory.swap.max` 0, the workload cgroup's 0 beside its ceiling, `cpu.weight` 10000 on kanead, kanea-edge and kanea-containerd and 100 on the slice, the build daemon and the workloads, scores of -900, -800, -900 and +500, and doctor's `swap limit`, `cpu priority` and `oom order` all `ok`. **An upgraded node** (installed by the published v0.45.5, binary replaced, kanead restarted as `kanea upgrade` does) logged `workloads barred from swap` and `alloc processes given the default OOM score processes=25`: the running alloc's 25 processes went from -899 to 0 and it kept running. Doctor then warned on `cpu priority` (`kanead at 100, kanea-edge at 100 and kanea-containerd at 100, not 10000`) and on `oom order` for the build daemon, and said the node had no swap for the slice to be kept out of. `sudo kanea init` on that node rewrote the units, the live cgroup values moved at once, the PIDs of kanead, kanea-edge, kanea-containerd and kanea-buildkit were unchanged, and a reserve edited to 700M was still 700M. **Swap**, with a 1 GiB swap file and the ceiling shrunk to 301 MiB: with the workload cgroup's `memory.swap.max` at `max`, as every release before this left it, a `tail /dev/zero` hog with no limit held 302 MiB of RAM and 1024 MiB of swap before it was killed; with the limit kanead applies it held 302 MiB and 0. **CPU**, a 24-process build step and a 24-process alloc both spinning: at today's weights the build took 8.7 cores and the workloads 7.9; with `CPUWeight=10000` on `kanea.slice`, as §5.2.11 had it, 16.5 and 0.5, and `kanea status` took 17 s per call against 3.6 s; with the units as installed, on a host that was also running the other VM, 3.9 and 5.2, and 17 spinning threads in a unit at the control plane's weight took 3.84 cores against the build's 0.08 beside them. **OOM order**, read from scores and not from a kill: a new alloc's process and a `kanea exec` into it both read `oom_score_adj` 0, build steps read 500, and `/proc/<pid>/oom_score` gave 666 for the alloc against 70 for kanead and 72 for containerd. **Admission**: `kanea plan` printed the budget and the declared total (`13.0GiB across 8 allocs, 1.8 times the budget`), and that apply was admitted and all 8 allocs ran; a service declaring 16 GiB on the 8 GiB node was refused by `kanea plan` and by `kanea run` with the same sentence and nothing was stored; with the reserve raised until the budget was 1.5 GiB, re-applying a stored 2 GiB limit was admitted and raising it to 2.2 GiB was refused. **On `amd64`, read 2026-12-29** from the owner's node (Debian 13, systemd 257, 60 allocs, v0.46.2 by `kanea upgrade`): `kanea-workloads.slice/memory.max` 24342421504, which is the node's 24610856960 less the 268435456 in `kanea.slice/memory.min`; `memory.swap.max` 0 on both slices; `cpu.weight` 10000 on kanead, kanea-edge and kanea-containerd and 100 on the build daemon and both slices; scores of -900, -800, -900 and +500; doctor's `workload ceiling`, `swap limit`, `cpu priority` and `oom order` all `ok`; and kanead's start logged `workloads barred from swap` and `alloc processes given the default OOM score processes=270`. Read from a node at rest: nothing was pushed against the ceiling there. **Not exercised**: a real global out-of-memory kill; a kernel with no `memory.swap.max`; an adopted containerd's drop-in; a GitOps sync refused on a real node (the path is tested with a real Store, not with a repository) |
| An init re-run applies the units' cgroup lines on systemd 257, and its summary says what the daemon answered | §5.2.11, §16.2 (v1.137) | **confirmed 2026-12-26**. **The finding, on a real node** (the owner's, Debian 13, systemd 257.13, amd64, 61 allocs): after `kanea upgrade` to v0.46.0 and `sudo kanea init`, `systemctl show` reported `CPUWeight=10000` for kanead, kanea-edge and kanea-containerd while each `cpu.weight` read 100; they read 10000 after `systemctl restart kanea-buildkit`. **Reproduced on a fresh Debian 13 VM** (arm64, OrbStack, systemd 257.13) with the published v0.45.5 and v0.46.0: 20 s after the re-run the three weights still read 100 and `kanea.slice/memory.swap.max` read `max` under a unit saying 0; a second `daemon-reload` changed nothing; `systemctl set-property --runtime` on one unit applied all of them, and so did one `systemd-run --slice=kanea.slice --wait true`, slice `MemoryMin` and `MemorySwapMax` included, with no PID changed. **With a build of the branch on that VM**: a re-run over stale values printed `Applied to the running units, with no restart: kanea.slice MemoryMin=268435456, kanea.slice MemorySwapMax=0, kanead CPUWeight=10000 and kanea-containerd CPUWeight=10000`, every live value matched its unit, and the four daemon PIDs were unchanged; the next re-run printed nothing and started no unit (one transient unit in the journal across four runs). The documented reserve edit (400M in `kanea.slice`, `daemon-reload`, restart kanead) left `memory.min` stale after the reload and correct after the restart, and kanead logged the ceiling at total less 400 MiB. **Summary**: with no destination the reminder printed; with `backup { dir }` in `kanea.hcl` it printed `Backups        replicating to file:///var/backups/kanea` and no reminder; with `api_addr = "0.0.0.0:8600"`, `api_tls = "self-signed"` and `api_domain = "kanea.test.lan"`, the summary and `kanea ui` both printed `https://kanea.test.lan:8600`, and an unidentified `GET /v1/healthz` over the network returned `{"status":"ok"}` and nothing else. **Not exercised**: `amd64` with the fix (the finding was on amd64, the fix was run on arm64); a systemd between 252 and 257, so which release changed is unknown; a node where the transient unit does not apply the values, which is the warning path and is covered by tests only; an adopted `containerd.service` |
| A request cannot set the pin, a failing tag check is announced once and so is its recovery, a stopped service is not polled, and an upgrade stages on disk | §6.2 R19, §11, §5.2.11, §15.4 (v1.138) | **confirmed 2026-12-29** on a fresh Debian 13 VM (arm64, OrbStack, systemd 257, 8 GiB). **The pin, with the published v0.46.2**: a service on `nginx:1.27-alpine` with `update { auto = true }`, then `kanea deploy demo/web docker.io/library/nginx:1.28-alpine`. The command answered `demo/web is running docker.io/library/nginx:1.28-alpine`; `kanea describe` showed that image over the pin of 1.27's digest; `nginx -v` in the alloc said 1.27.5, and still did after `kanea restart`. **With a build of the branch** over the same store: `kanea deploy` to `1.29-alpine` pinned 1.29's digest in the same write and the alloc ran 1.29.8, and back to `1.27-alpine` pinned 1.27's digest and ran 1.27.5. **The check**, with `registry-1.docker.io` pointed at loopback in `/etc/hosts` and each poll forced by re-applying the spec: after one failure the journal had one WARN, `kanea describe` had `Tag check    failed 1 in a row` with the registry error, and there was no event; after the second, one `image.check_failed` (`... has failed 2 times in a row: ...`); after the third, and after a restart of kanead and a fourth, still one. `kanea stop` and 150 s: no WARN and no event. `kanea start`: a fifth failure within 75 s, still one event. With the hosts line removed, the next poll sent one `image.check_recovered` (`... succeeds again, after 5 failed in a row`) and the `Tag check` line was gone. **Admission**: a spec whose `init` step declared 64 GiB on the 8 GiB node was refused by `kanea plan` and by `kanea run` with the step named, and nothing was stored. **Upgrade staging**: `kanea upgrade --version v0.46.2 --allow-downgrade` run from the branch build, with a loop listing both places five times a second: `/usr/local/bin/.kanea-upgrade-*` was there for 43 samples, nothing named `kanea-upgrade-*` ever appeared in `/tmp` (a tmpfs on that VM), and neither was left afterwards. **The rest**: kanead's start logged the LDAP warning under v0.46.2 and not under the branch build; `kanea backup list` printed `0 project configurations`; `kanea install --dry-run` on the installed node ended `every component is already at its pinned version`; a boot under v0.46.2 logged two `projection failed the trust check` errors from the edge, and a boot under the branch build logged none and two `projection absent` lines at INFO. **Not exercised**: `amd64`; a registry that refuses a credential (401), which is the case this was found on, as opposed to one that cannot be reached; a notification channel receiving the two events; the dashboard's upgrade path, which shares `selfUpdate`; a 1 GB node, where the staging change matters |
| `kanea init` sets up service certificates, and a service deployed afterwards is served with one | §7.3 (v1.131) | The `self-signed` choice **confirmed 2026-12-15** on the VM of the row above: `sudo kanea init --tls-mode self-signed --base-domain home.lan` wrote `base_domain` and `tls { default_mode }`, restarted kanead and left the edge running; `kanea run` of a service with `expose {}` then gave `web.demo.home.lan` in `kanea cert list` as `self-signed`, `valid`, and `curl -k --resolve web.demo.home.lan:443:127.0.0.1 https://web.demo.home.lan/` answered 200 with a certificate issued by `Kanea local CA (home.lan)`. With those attributes removed again, `sudo kanea init` on a terminal asked the question, refused `192.168.139.24` for `sslip` as not public, and on `self-signed` wrote the same settings and printed `Restarting kanead so the certificate settings take effect`. The two Let's Encrypt choices **pending**, on a node with a public IPv4 address: answer `sslip` (or `acme` with a domain whose wildcard record points at the node), deploy a service with `expose {}`, and `kanea cert list` shows its name as `acme`, `valid`; also check that the address init proposes for `sslip` is the node's own |

---

## 1. `init` → first HTTPS

§21's UX row is the acceptance standard, and it is more specific than "it
works":

> `init`→first HTTPS service ≤ 5 min on a fresh VM, **including on a node with
> no public name**, where that means `tls.default_mode = "self-signed"`,
> `kanea ca show`, and one certificate installed on one device (§7.3)

So this is **two timed runs**, and the first needs no domain at all. Both start
from a *fresh* VM. A node with history, whether hand-edited units or a previous
install, cannot produce an honest number, and the failure class this is hunting is the
one that only appears on a machine nothing has been done to yet. (Both bugs in
the v1.53 and #59 genre were invisible in dev and fatal on the first real
systemd node.)

Time from the first command to a browser showing a valid certificate. Note
anything that required reading a doc, guessing, or a second attempt. That is
the finding, not a footnote.

### Run A: no public name (local VM)

The `tls.default_mode = "self-signed"` path. No DNS, no ACME, no inbound ports: this
one runs on a laptop.

```bash
# 1. a fresh Linux VM: OrbStack, UTM, multipass, anything
#    (OrbStack: orb create ubuntu kanea-uxtest)

# 2. install
curl -fsSL https://raw.githubusercontent.com/m18h/kanea/main/scripts/install.sh | sudo sh

# 3. init: key ceremony, listen prompt, first admin
sudo kanea init

# 4. a service with a self-signed certificate from the node's own CA
sudoedit /etc/kanea/kanea.hcl
#   base_domain = "home.lan"
#   tls {
#     default_mode = "self-signed"
#   }
sudo systemctl restart kanead

# Checked against the real parser. The blocks are on their own lines on
# purpose: HCL's single-line block form takes exactly one argument, so
# `network { port "http" { container = 80 } }` is a parse error, not a
# shorthand (PRD v1.10 records the same trap in the §6.1 example).
cat > web.hcl <<'HCL'
spec_version = 1

project "demo" {}

service "web" {
  project = "demo"

  task "web" {
    image = "docker.io/library/nginx:1.27-alpine"
  }

  network {
    port "http" {
      container = 80
    }
  }

  expose {}
}
HCL
kanea plan web.hcl        # validates before anything touches the node
kanea apply web.hcl

# 5. trust the node's CA on one device, then open the service
kanea ca show > kanea-ca.crt
```

Record: time to a green browser at `web.demo.home.lan`, and whether the
dashboard was reachable at the address `init` chose.

### Run B: a real name (cloud VM)

The ACME path. This needs a cheap cloud VM with a public A record, because
HTTP-01 needs inbound :80 from Let's Encrypt and forwarding a laptop VM's port
is not an honest substitute for what an operator will do.

Same walk, with `base_domain = "<your.domain>"` and `tls.default_mode = "acme"` (plus
`acme.email`) in `/etc/kanea/kanea.hcl`. Record time to a browser-green Let's Encrypt certificate.

### Results

| | Run A (self-signed) | Run B (ACME) |
|---|---|---|
| Date | *(pending)* | *(pending)* |
| kanea version | | |
| VM (image, arch, vCPU/RAM) | | |
| install → `init` complete | | |
| `init` → first HTTPS green | | |
| Within §21's 5 min? | | |
| Friction worth fixing | | |

---

## 2. Functions end to end (check H)

Driver and prerequisites: [`spikes/wasm-functions/check-h/`](../spikes/wasm-functions/check-h/).
Results belong in that spike's REPORT.md, beside checks A to G, which is the
discipline every other spike follows. This table points at it rather than
duplicating it.

## 3. Kernel floor (spike ⑤ Kernel A)

`spikes/ebpf-datapath/`'s Kernel A column (Debian 11 / 5.10) is still
`PENDING` in every row. What is owed, in the report's own words: verifier
acceptance of the four programs and the 20-byte-key v6 maps, `PROG_TEST_RUN` on
sched_cls (Q11a), and the `bpf_sock_addr.protocol` field (Q11b).

Two of those have caveats worth knowing before the run, so a failure is read
correctly rather than treated as a blocker:

- **Q11b is not a blocker.** `bpf_sock_addr.protocol` is read only by the
  spike's own `_proto` probe. The shipping `kanea.c` never reads it, and its
  only `protocol` reads are off the IP header, so the field's absence at the
  floor costs nothing that ships.
- **Batch map operations (Q9) may legitimately fail.** The report already
  treats the errno as recorded rather than as a failure.

Verifier acceptance is now also checked continuously: `internal/datapath`'s
`bpfload`-tagged floor test loads the shipping object and asserts all four
programs and sixteen maps verify. **CI does not run it.** Booting a 5.10 kernel
there was tried through `cilium/little-vm-helper` and abandoned, because the
action fetches the image and then hands `lvh` the qcow2 path where it expects a
registry reference, and a check that always fails is worse than one that does not
exist. So it runs by hand, here, as part of this same session:

```bash
sudo -E go test -tags bpfload -run Floor -v ./internal/datapath/
```

It does not replace the full harness, because it never attaches and attachment
is where the datapath meets netlink and cgroups. It is still the cheapest
question worth asking first, and it fails fast if the object will not verify at all.

**One thing to confirm during the run:** below kernel 5.11, BPF memory is
charged against `RLIMIT_MEMLOCK` rather than the cgroup memory controller, and
`kanead.service` sets no `LimitMEMLOCK`, so it inherits systemd's 8 MiB
default. Five of the datapath's maps are `PERCPU_HASH` at roughly 360 KiB per
CPU, so a machine with enough cores would exceed that. `loadPinned` now calls
`rlimit.RemoveMemlock()` to remove the question; the floor run is where "would
have failed without it" stops being arithmetic and becomes an observation. Try
it once with the call disabled on a many-core 5.10 box.

Run:

```bash
cd spikes/ebpf-datapath
./build.sh && GOOS=linux go build -o spike-linux .
sudo ./spike-linux
```

## 4. S3 interoperability

CI covers MinIO in both addressing styles (`s3-interop`). Real providers are
`s3-cloud.yml`: on demand and monthly, never required, skipping cleanly until
the per-provider secrets exist. Record here which providers have passed and
when, since that is the claim `docs/DR_RUNBOOK.md` §8 makes to someone
configuring a destination during an incident.

| Provider | Addressing | Last green | Notes |
|---|---|---|---|
| MinIO | path + virtual-hosted | every CI run | |
| AWS S3 | | *(pending secrets)* | |
| Cloudflare R2 | | *(pending secrets)* | |
| Backblaze B2 | | *(pending secrets)* | |
| Wasabi | | *(pending secrets)* | |

---

## 5. OOM attribution (v1.68)

§17 claims an alloc says *why* it died, and that the OOM half is **read rather
than inferred**. Unit tests cover the classifier and the cgroup parser against
a temp directory, which is exactly the part a fake can prove. What no test here
can answer is the one thing the whole feature rests on:

> **is the alloc's cgroup still readable at the moment the reconciler observes
> the stopped task?**

The kill is recorded in `memory.events`, and that file lives in a cgroup runc
removes when the *container* is deleted, not when the task exits. The
reconciler observes the exit first and tears down after, so the window should
hold, and the containerd-lifecycle spike read the counter after exit successfully
([`spikes/containerd-lifecycle/cgroups.go`](../spikes/containerd-lifecycle/cgroups.go),
check "alloc cgroup oom_kill incremented"). "Should hold" on a timing question
is exactly the genre of claim v1.53 and PR #59 were: invisible in dev, wrong on
the first real node. So it gets a run.

Five checks, on a node installed the ordinary way (`install.sh` + `kanea init`):

```bash
# ① a declared limit, exceeded: the message must name the number
cat > oom.hcl <<'EOF'
spec_version = 1

project "val" {}

service "hog" {
  project = "val"
  count   = 1

  task "hog" {
    image   = "alpine:3.20"
    command = ["sh", "-c", "tail /dev/zero"]   # allocates until it is stopped

    resources { memory = 64 }
  }

  restart { attempts = 1 }
}
EOF
kanea run oom.hcl
kanea describe val/hog     # REASON: OOMKilled: exceeded its 64 MiB memory limit
kanea ps                   # unchanged from before v1.68: no REASON column here

# ② no declared limit: the kill came from the collective ceiling, and the
#    message must say so rather than naming a limit nobody typed. Squeeze the
#    node: --reserve leaves total-RAM − reserve for the whole workload slice.
#    (Remove the resources block from the spec above, then re-run.)
kanea describe val/hog     # REASON: OOMKilled: out of memory under the node's
                           #         workload ceiling (no limit declared)

# ③ THE NEGATIVE CASE, and the reason the counter is read at all: a forced stop
#    produces exit 137 too. It must NOT be reported as a memory problem.
kanea run examples/… ; kanea stop val/quiet   # any service that ignores SIGTERM
kanea describe val/quiet   # REASON: Signalled: killed by SIGKILL (exit 137)

# ④ an alloc that never starts explains itself instead of sitting at `pending`
kanea run --set image=ghcr.io/nope/nope:v0 …
kanea describe val/nope    # REASON: ImageFailed: <the registry's own words>
                           # and it keeps retrying: restarts stays 0, state
                           # never reaches `failed`

# ⑤ the notification carries the cause without anyone changing a filter
#    (an `on = ["service.crashed"]` route must still fire for ①)
```

**What a failure looks like, and what to do about it.** If ① reports
`Signalled: killed by SIGKILL` instead of `OOMKilled`, the cgroup was gone
before it was read, and the window assumption is wrong. The fix is not to
loosen the classifier, since inferring OOM from 137 would break ③, which is the
check that matters most. The fix is to move the read earlier: containerd publishes a
`/tasks/oom` event, and `runtime.Driver.Exits()` is already implemented and
currently unwired, so subscribing is the additive path.

| Check | Result | Date | Node |
|---|---|---|---|
| ① declared limit named | | | |
| ② collective ceiling named | `OOMKilled: out of memory under the node's workload ceiling (no limit declared)`, with the kernel naming `kanea-workloads.slice` as the limit hit; it could not be run before v1.135, when no ceiling was applied | 2026-12-25 | fresh Debian 12 VM (arm64, OrbStack), a build of the v1.135 branch |
| ③ `kanea stop` is not an OOM | | | |
| ④ start failure explained | | | |
| ⑤ `service.crashed` carries the cause | | | |

## 6. The edge runs as its own user

The §5.2.6 boundary is only real if the edge is not root (the audit's K-02:
uid 0 matches the owner of every root-owned file without needing one
capability). Unit tests pin the directive; what they cannot prove is that a
real init wires the account, the unit and the bundle's group together. On a
freshly inited node:

```bash
# ① the account exists
id kanea-edge

# ② the process runs as it
ps -o user= -p "$(systemctl show -p MainPID --value kanea-edge.service)"

# ③ the certificate bundle is group-readable by exactly that group
stat -c '%a %U %G' /run/kanea-edge/certs.json

# ④ doctor has no edge-user finding
kanea doctor
```

| Check | Result | Date | Node |
|---|---|---|---|
| ① `id kanea-edge` resolves | | | |
| ② edge process uid is kanea-edge | | | |
| ③ bundle is 0640 root:kanea-edge | | | |
| ④ `kanea doctor` is quiet about the edge user | | | |

## 7. The seccomp filter is real on a running alloc

PRD §14 A05 has claimed a default seccomp profile from the start; the audit found
it applied nowhere (K-06). The unit tests pin the spec. What they cannot prove
is that a real runc on a real kernel accepts the resolved profile and a
workload actually runs under it:

```bash
# ① a stock alloc runs under a filter (2 = SECCOMP_MODE_FILTER)
kanea run val/web --image nginx:1.27-alpine
pid=$(pgrep -f "nginx: master" | head -1)
grep Seccomp "/proc/$pid/status"

# ② a baseline alloc cannot call the gated syscalls
kanea exec val/web -- cat /proc/kallsyms >/dev/null 2>&1   # works (read)
kanea exec val/web -- /bin/true
# inside the alloc: `mount -t tmpfs none /tmp` must fail with EPERM *and* the
# syscall must be the one refusing (strace shows EPERM before any cap check)

# ③ the wasmtime shim starts under the same profile (functions node)
```

| Check | Result | Date | Node |
|---|---|---|---|
| ① `/proc/<pid>/status` shows `Seccomp: 2` | | | |
| ② `mount` fails with EPERM inside a baseline alloc | | | |
| ③ a wasm function serves under the profile | | | |

## 8. A build cannot reach the metadata service (v1.75, v1.105)

A Dockerfile `RUN` step is repo-controlled code with host networking
(THREAT_MODEL §3.21), and the alloc-veth egress guard never sees it. The
control is an nftables drop of `169.254.0.0/16` for the `kanea-buildkit`
uid, and since v1.105 a second rule for its whole `/etc/subuid` range,
because a `USER <non-root>` step runs as a subuid and escaped the uid match.
Unit tests pin both rules' shapes; what they cannot prove is that the
rootless daemon's processes really do carry those uids on the host - and,
for the range rule specifically, that the kernel's byte-wise `nft_cmp`
accepts the big-endian range comparison and *matches*: a wrong byte order
here is a rule that sits in the table and drops nothing, which no
expression-shape test can see.

```bash
# ① both rules are there: the uid match and the skuid range beside it
sudo nft list table ip kanea

# ② a RUN step cannot reach metadata, but the registry still works
cat > /tmp/Dockerfile <<'EOF'
FROM alpine:3
RUN wget -q -T 3 -O- http://169.254.169.254/latest/meta-data/ && exit 1 || exit 0
EOF
kanea build shop/meta-probe --path /tmp   # succeeds; the wget timed out

# ③ the same probe from a non-root Dockerfile user (v1.105): USER maps to a
#    subuid of kanea-buildkit on the host, which only the range rule catches
cat > /tmp/Dockerfile <<'EOF'
FROM alpine:3
USER 1000
RUN wget -q -T 3 -O- http://169.254.169.254/latest/meta-data/ && exit 1 || exit 0
EOF
kanea build shop/meta-probe-subuid --path /tmp   # succeeds; the wget timed out

# ④ buildkitd itself pulls/pushes: a normal build still pushes its image
```

| Check | Result | Date | Node |
|---|---|---|---|
| ① both drop rules are in the `kanea` table | | | |
| ② a RUN step to 169.254.169.254 times out | | | |
| ③ a `USER 1000` RUN step times out too (the range rule matched) | | | |
| ④ a normal build pushes to its registry | | | |

## 9. The audit hardening pass (K-09, K-20, K-12)

The security remediation wave landed three controls whose correctness is
architectural but whose activation needs a node: the maps have to exist, the
mount has to be a mount, and the relay has to drop. Unit tests pin the shapes;
this run proves the wiring.

```bash
# ① K-09: the binding exists, and a forged source is dropped
sudo bpftool map show | grep veth_src            # both maps pinned
sudo bpftool map dump name veth_src               # one entry per alloc veth
kanea run --name probe --image alpine/curl       # in some project
# from the probe: forge another alloc's source address and fail
kanea exec probe -- sh -c 'ip addr add 10.200.0.99/32 dev eth0 2>/dev/null; ping -c1 -W1 10.200.0.1'
# (the add needs no capability Kanea grants; if it works, the ping must
#  still fail: the binding checks the veth's assigned address, not eth0's)
sudo bpftool map dump name stats_drops | grep -c SPOOF   # grew
```

```bash
# ② K-20: the mount source is the staging bind, not the checked path
kanea inspect shop-data | grep /run/kanea/host-volumes/   # per-alloc staging
mount | grep /run/kanea/host-volumes                       # the binds exist
# rename a symlink in the checked path after apply; the alloc restarts onto
# the pinned object, and the spec's next deploy re-derives cleanly.
```

```bash
# ③ K-12: one datagram gets at most 4 KiB back, and the 9th socket from one
#    address is refused
# (a udp-published service whose backend answers big; two datagrams lift the
#  cap; the counters kanea_edge_udp_refused_total{reason="unverified_cap"}
#  and {reason="source_limit"} move)
```

| Check | Result | Date | Node |
|---|---|---|---|
| ① veth_src maps exist and spoof drops count | | | |
| ② host volumes mount from the staging tree | | | |
| ③ the unverified byte cap and per-source cap bite | | | |

---

## 10. Init containers end to end (v1.84, §6.2 R32/R33)

The state machine is a pure function over a `World`, so the planner's every
transition is unit-tested against fixtures a node cannot easily produce: a step
running past its timeout, a vanished container mid-sequence, a spec change
between steps. What no test here can answer is the half that is a conversation
with containerd and the kernel:

> **does a second container of the same alloc actually join that alloc's
> network namespace, mount its volumes, and see its secrets - and does the
> reconcile loop keep serving every other service while a five-minute step
> runs?**

Everything about the design assumes yes. `initSpecFor` hands runc the alloc's
`NetnsPath` rather than one derived from the step's own id, the volume mounts
and the secrets bind come across from the alloc's spec unchanged, and the pass
returns after starting a step rather than waiting on it. Each of those is the
v1.53 genre: dev mode has no runc, so a wrong netns path or a mount that lands
empty is invisible until the first systemd node runs a migration.

Seven checks, on a node installed the ordinary way (`install.sh` + `kanea init`):

```bash
# The canonical shape: root fixes a directory the task will own as 999, then a
# migration reaches the database by name, then the task starts.
cat > init.hcl <<'EOF'
spec_version = 1

project "val" {}

storage "d" { type = "local" }

service "db" {
  project = "val"
  count   = 1

  task "db" {
    image = "postgres:17-alpine"
    env   = { POSTGRES_PASSWORD = "val" }
  }

  network {
    port "pg" {
      container = 5432
    }
  }

  health_check "up" {
    type = "tcp"
    port = "pg"
  }
}

service "app" {
  project = "val"
  count   = 2

  volume "data" {
    storage    = "d"
    mount_path = "/data"
  }

  init "fix-perms" {
    image        = "busybox:1.36"
    command      = ["sh", "-c", "chown -R 999:999 /data && echo fixed"]
    capabilities = ["CAP_CHOWN"]
    timeout      = "1m"
  }

  init "wait-db" {
    image   = "busybox:1.36"
    command = ["sh", "-c", "until nc -z $HOST 5432; do sleep 1; done; echo up"]
    env     = { HOST = "${service.db.host}" }
    timeout = "2m"
  }

  task "app" {
    image = "nginx:1.27-alpine"
    user {
      uid = 999
      gid = 999
    }
  }
}
EOF
kanea run init.hcl

# ① the sequence is visible while it runs, and names the step
kanea describe val/app     # STATE: init 2/2 wait-db
kanea ps                   # the other services keep their states; nothing stalls

# ② each step's output is its own log
kanea logs val/app -c fix-perms   # "fixed"
kanea logs val/app -c wait-db     # "up"  <- proves the shared netns and DNS

# ③ the task started after the last step, as uid 999, into a chowned directory
kanea exec val/app -- id          # uid=999
kanea exec val/app -- ls -ld /data

# ④ a failing step spends the restart budget rather than looping forever
#    (change fix-perms's command to `exit 1` and re-apply)
kanea describe val/app     # REASON: InitFailed: init "fix-perms" (1 of 2) exited with code 1
                           # then backoff 10s / 30s / 1m / 5m, then STATE failed

# ⑤ a hung step is killed and classified, within a reconcile interval of its
#    timeout (command = ["sleep", "600"], timeout = "30s")
kanea describe val/app     # REASON: InitTimeout: … exceeded its 30s timeout

# ⑥ a restart mid-sequence waits rather than re-running a finished step
#    (start a long step, then:)
sudo systemctl restart kanead
kanea describe val/app     # still on the same step; step 1 does not run again
sudo ctr -n kanea-val containers ls | grep '\.init\.'   # completed steps kept

# ⑦ pull_policy = "never" fails by name on an absent image, and starts on a
#    preloaded one
printf 'images {\n  pull_policy = "never"\n}\n' | sudo tee /etc/kanea/kanea.hcl
sudo systemctl restart kanead
kanea run init.hcl         # REASON: ImageFailed: … pull_policy is "never"
sudo ctr -n kanea-val images pull docker.io/library/busybox:1.36
kanea run init.hcl         # starts, with no registry reachable
```

Two things to watch for that the checks above will not spell out. The alloc must
**never appear as an LB backend while it is in `init`** (`backendsFor` gates on
the *main* container reporting running, so `curl` against the VIP during a
sequence must refuse at connect, not hang); and `kanea ps` for the *other*
services on the node must keep updating throughout ⑤, which is the whole
"the pass never waits" claim.

| Check | Result | Date | Node |
|---|---|---|---|
| ① the sequence is visible and names the live step | | | |
| ② each step's log is readable with `-c` | | | |
| ③ the task runs as its own user into the chowned volume | | | |
| ④ a failed step spends the restart budget | | | |
| ⑤ a hung step is killed and classified `init_timeout` | | | |
| ⑥ a kanead restart resumes without re-running finished steps | | | |
| ⑦ `pull_policy = "never"` refuses and preloading works | | | |

## 11. Env groups and config files (v1.85, §6.2 R34/R35)

The parse half is unit-tested hard, including the three properties that make a
secret placeholder unforgeable. What no test here can answer is the half that is
a conversation with runc and the kernel:

> **does a bind-mounted file actually appear at its path, with the right mode
> and owner, when the parent directory does not exist in the image - and does a
> secret-bearing one really live on a tmpfs rather than on disk?**

Everything about the design assumes yes. runc creates a missing mountpoint
before binding and does so before the rootfs is remounted read-only; the
secret-bearing tree is a tmpfs mounted lazily on first use; the plain tree lives
under the data dir precisely so that mount cannot hide it. Each is the v1.53
genre: dev mode has no runc and no `CAP_SYS_ADMIN`, so a wrong path, a mode that
does not apply, or a file written to disk instead of RAM is invisible until the
first systemd node runs one.

```bash
cat > files.hcl <<'EOF'
spec_version = 1

project "val" {}

env_group "common" {
  LOG_LEVEL = "info"
}

service "web" {
  project  = "val"
  count    = 2
  env_from = ["common"]

  file "nginx" {
    path    = "/etc/nginx/conf.d/default.conf"
    content = <<-EOT
      server {
        listen 8080;
        # a literal dollar-brace, which must survive as one
        proxy_set_header Host $${host};
      }
    EOT
  }

  file "pgpass" {
    path    = "/etc/app/pgpass"
    mode    = "0400"
    content = "db:5432:app:${secret.val["password"]}"
  }

  task "app" {
    image = "nginx:1.27-alpine"
    user {
      uid = 101
      gid = 101
    }
  }
}
EOF
kanea secret put val/password 's3cr3t'
kanea run files.hcl

# ① the plain file is at its path, world-readable, read-only, and the parent
#    directory did not exist in the image for the second one
kanea exec val/web -- cat /etc/nginx/conf.d/default.conf   # ${host}, not $${host}
kanea exec val/web -- stat -c '%a %U' /etc/nginx/conf.d/default.conf   # 644
kanea exec val/web -- sh -c 'echo x >> /etc/nginx/conf.d/default.conf' # read-only

# ② the secret-bearing file is 0400, owned by the workload, and on a tmpfs
kanea exec val/web -- stat -c '%a %u' /etc/app/pgpass      # 400 101
kanea exec val/web -- cat /etc/app/pgpass                  # …:app:s3cr3t
findmnt -no FSTYPE /run/kanea/files                        # tmpfs
grep -r s3cr3t /var/lib/kanea/ ; echo "exit=$?"            # must find nothing

# ③ the value is nowhere in the platform's own state
kanea describe val/web            # names the reference, never the value
curl -s .../v1/services | grep -c s3cr3t                   # 0
kanea backup create && kanea backup verify <id>            # then grep the archive

# ④ rotation lands at the next replacement, not before
kanea secret put val/password 'rotated'
kanea exec val/web -- cat /etc/app/pgpass                  # still s3cr3t
kanea restart val/web
kanea exec val/web -- cat /etc/app/pgpass                  # rotated

# ⑤ an unresolvable reference fails the alloc before any container exists
kanea secret rm val/password && kanea restart val/web
kanea describe val/web                                     # REASON: files_failed

# ⑥ an unchanged spec re-applied rolls nothing
kanea run files.hcl && kanea ps                            # same alloc ids, no restarts

# ⑦ the plain tree survives the tmpfs being mounted after it
#    (deploy a plain-file-only service first, then one with a secret file)
```

| Check | Result | Date | Node |
|---|---|---|---|
| ① a plain file mounts at its path, 0644, read-only | | | |
| ② a secret file is 0400, owned by the workload, on tmpfs | | | |
| ③ the value is absent from the Store, the API and a backup | | | |
| ④ a rotation lands at the next replacement | | | |
| ⑤ an unresolvable reference fails the alloc `files_failed` | | | |
| ⑥ re-applying an unchanged spec rolls nothing | | | |
| ⑦ the plain tree is not hidden by the files tmpfs | | | |

## 12. Intel GPU occupancy (v1.96)

Everything about the arithmetic is unit-tested against a fake sampler: the
delta, the busiest-engine rule, a counter that resets, the clamp, the refusal to
attribute across two cards. None of that touches the two things only hardware
can answer:

> **does `perf_event_open` against the i915 PMU actually succeed from a daemon
> running the way `kanead` runs, and is the number it produces the same number
> the GPU is doing?**

Both are now answered, in two stages.

**The mechanism**, by spike 7 ([`spikes/i915-gpu-util/REPORT.md`](../spikes/i915-gpu-util/REPORT.md),
7/7, 21 Aug 2026) on the media server, an Intel UHD 630 under Debian 12:

- `perf_event_paranoid` is **3** on that node - Debian's hardened setting,
  stricter than upstream's maximum - and a root open succeeded anyway. `kanead`
  already runs as root with no `CapabilityBoundingSet`, so **no capability is
  granted and no unit changes**. This was the likeliest reason to refuse the
  feature and it does not apply.
- A looped HEVC decode read `vcs0` at **70.82%** with `rcs0`, `bcs0` and
  `vecs0` at exactly 0.00%. `intel_gpu_top`, reading the same PMU through its
  own code over the following window, averaged **71.17%** across 18 samples:
  **0.35 percentage points** apart.
- That measurement is also what decided the busiest-engine rule. A mean across
  the four engines would have published **17.7%** for that GPU.
- Cost: **~4µs** per full sample against a 5-second scrape, and four file
  descriptors held for the process's life.

**The wiring**, on 21 Aug 2026: the reader built into `kanead`, deployed to the
same node, and the dashboard's Overview rendering the Intel card's utilisation
under load. That is the step neither the unit tests nor the spike could reach -
the spike proves the syscall, the tests prove the arithmetic, and only a real
daemon proves the two are connected.

Not recorded here because they were not measured: the exact figure the dashboard
showed. The claim this section supports is that the path works end to end, and
the numbers above are the spike's, which were.

### What is still assumed

- **Multi-GPU attribution.** The reader refuses to attribute utilisation unless
  exactly one `i915` card is visible, because the plain `i915` PMU names one
  device and the kernel names several per PCI address. That refusal is
  unit-tested; the two-Intel-GPU node it exists for has never been seen.
- **The `xe` driver.** Newer Intel hardware uses it, and its PMU is named per
  card rather than `i915`. `openI915Sampler` finds nothing there and reports the
  absence, which is correct but untested on such a node.

## 13. The v1.105 posture on a real alloc

The hardening amendment's kernel half. Unit tests pin the sysctl write, the
shrunk baseline and the restricted projection; what none of them can answer is
whether a real netns, a real runc and a real image agree:

> **does an alloc with no `CAP_NET_BIND_SERVICE` actually bind :80 under the
> per-netns `ip_unprivileged_port_start=0`, and does a stock PUID image run
> under `hardening = "restricted"` with an empty capability set?**

The first is the v1.53 genre at its purest: if the sysctl write silently fails
(a read-only `/proc/sys`, an unshared netns, a kernel oddity), every web
workload on the node fails to bind on the next roll, and no test environment
has the netns to notice. The second is the §6.1 postgres example's claim, now
spelled as one word in the spec.

```bash
# ① the floor is gone inside the netns, and nginx binds :80 without the cap
cat > posture.hcl <<'HCL'
spec_version = 1

project "val" {}

service "web" {
  project = "val"
  task "web" {
    image = "docker.io/library/nginx:1.27-alpine"
  }
  network {
    port "http" {
      container = 80
    }
  }
}
HCL
kanea run posture.hcl
kanea exec val/web -- cat /proc/sys/net/ipv4/ip_unprivileged_port_start   # 0
kanea exec val/web -- grep CapBnd /proc/1/status
# decode it: capsh --decode=<value> must NOT list cap_net_bind_service,
# while nginx is serving on :80 through the VIP anyway

# ② a restricted postgres starts: chown in the init step, drop-ALL task
cat > restricted.hcl <<'HCL'
spec_version = 1

project "val" {}

storage "d" { type = "local" }

service "pg" {
  project   = "val"
  hardening = "restricted"

  init "fix-perms" {
    image        = "busybox:1.36"
    command      = ["chown", "-R", "999:999", "/data"]
    capabilities = ["CAP_CHOWN"]
  }

  task "db" {
    image = "docker.io/library/postgres:17-alpine"
    env   = { POSTGRES_PASSWORD = "val", PGDATA = "/data/pgdata" }
    user {
      uid = 999
      gid = 999
    }
  }

  volume "data" {
    storage    = "d"
    mount_path = "/data"
  }

  network {
    port "pg" {
      container = 5432
    }
  }
}
HCL
kanea run restricted.hcl
kanea exec val/pg -- grep CapEff /proc/1/status    # 0000000000000000
kanea exec val/pg -- id                            # uid=999

# ③ the signature refusal is real where cosign is: CI has no cosign, so the
#    verify-passes path only exists on a node. With cosign installed:
sudo KANEA_REQUIRE_SIGNATURE=1 bash install.sh     # prints "Signature verified"
sudo kanea upgrade --require-signature --check     # and the upgrade path agrees
```

| Check | Result | Date | Node |
|---|---|---|---|
| ① :80 binds with no `CAP_NET_BIND_SERVICE` in the bounding set | | | |
| ② a restricted postgres runs with `CapEff` all zero | | | |
| ③ `KANEA_REQUIRE_SIGNATURE=1` verifies for real with cosign present | | | |

## 14. The change log on a node with no destination (v1.128)

The tests build a change log of a few hundred thousand records and prove the
batching, the compaction at open and the refusal to ship a log with a hole in
it. What they cannot reach is the size that caused the incident this amendment
answers:

> **does a `state.db` of tens of gigabytes, on the node that grew it, come back
> down without the control plane being killed on the way?**

Run on 1 Dec 2026 on the owner's node (Debian 13, kernel 6.12, 23 GB of RAM, no
swap; 58 allocs, 56 services, 18 projects), which had never had a destination
until two days earlier and no longer had one. `state.db` was **19,498,696,704
bytes**. `sudo kanea upgrade --version v0.44.2`, with an offline copy of the
file taken first, since nothing else held the state.

| Check | Result |
|---|---|
| The log nothing will ship is dropped | `dropped change records nothing will ship`, **13,886,009 records in 8m40s**; kanead read 18.3 GB and wrote 5.6 GB doing it |
| The drop fits in memory | `Anonymous` in `smaps_rollup` peaked at **~514 MB**; no OOM kill |
| The file shrinks at the next start | `compacted the state database`, `was_bytes=19498696704 free_bytes=19459203072`; `state.db` is **1,048,576 bytes** |
| The compaction fits in memory | `Anonymous` rose by ~320 MB as that start began and settled at ~30 MB |
| Nothing was lost | 58 allocs, 56 services, 18 projects, 24 certificates and 15 secrets before and after |
| It stays that way | 3 Dec 2026, 35 hours on: `state.db` still 1,048,576 bytes, `NRestarts=0`, `MemoryPeak` 334,655,488, no OOM kill in the journal |

**The check this row used to name was wrong, and the run is how that was
found.** It said `systemctl show kanead -p MemoryPeak` would stay in the
hundreds of MiB. It reached **11.5 GB** during the drop, on a run that went
well: the cgroup's memory counter includes the pages of the mapped database
file kanead has touched, and reading 18 GB of change records touches most of
them. Those pages are reclaimable and were reclaimed; they are not what an OOM
kill is made of. The number that says whether the batching works is the
process's own anonymous memory:

```bash
grep Anonymous /proc/$(pidof kanead)/smaps_rollup
```

`MemoryPeak` is still the right thing to read afterwards, on a node in steady
state, which is what the last row of the table does.

### What is still assumed

- **The snapshot of a large file.** By the time a destination could have been
  set the file was one megabyte, so the bounded-transaction copy in
  `store.Compact` has only been exercised at size by the compaction at open,
  which shares it, and never by the snapshot path itself. The row above keeps
  that part pending.
- **A node with a destination.** The log there is pruned by the replicator, as
  it always was. This run says nothing about it.
- **A compaction with less free disk than the file needs.** The node had several
  times the file's size free. The refusal path is unit-tested only.
