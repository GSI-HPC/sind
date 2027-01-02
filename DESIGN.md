# sind - Slurm in Docker

SPDX-License-Identifier: LGPL-3.0-or-later

https://github.com/GSI-HPC/sind

A CLI tool for running local Slurm clusters using Docker containers, inspired by [kind](https://kind.sigs.k8s.io/) (Kubernetes in Docker).

## Prerequisites

- Linux host with the unified cgroupv2 hierarchy at `/sys/fs/cgroup` (not systemd's hybrid mode) and the `nsdelegate` mount option (`mount -o remount,nsdelegate /sys/fs/cgroup`), which `sind create cluster` and `sind create worker` check on the daemon's kernel before they create a node (`cluster.CheckNsdelegate`; see Container Startup); sind runs on the Docker host itself, not against Docker Desktop or a remote daemon, which `sind doctor` reports with a warning (see Host Diagnostics)
- Docker Engine 28.0+ (required for `--security-opt writable-cgroups=true` and the `gw-priority` network option), with a Docker CLI of the same release
- A rootful Docker daemon without `userns-remap`: Docker refuses `writable-cgroups` in rootless mode and with `userns-remap`, at `docker start`. `sind doctor` checks `docker info`'s `SecurityOptions` for `name=rootless` and `name=userns`, and `sind create cluster` does the same (`cluster.CheckDaemon`) before the mesh is set up or an image pulled; it also refuses a daemon whose `CgroupVersion` is `1`, and one whose `ServerVersion` is older than 28.0, which would refuse every node at `docker create`, and a docker CLI older than 28.0 (`docker info`'s `ClientInfo.Version`; a CLI before 24.0 writes `ClientInfo` without it), which parses the `gw-priority` of the nodes' network endpoints itself and refuses it
- For 10 or more nodes on the Docker host, in one cluster or in several: `fs.inotify.max_user_instances >= 1024` (the kernel's default of 128 is too low; `sind doctor` warns below it)

## Supported Versions

- Slurm 26.11, 26.05 and 25.11 (one node image per release line)
- OpenMPI 5.0 (with PMIx 5.x, PRRTE 3.x, UCX 1.23)
- libjwt 1.x, for Slurm's `auth/slurm` (identity `clientIds`)
- llhttp (Rocky Linux 10), for slurmrestd on the `api` node (Slurm 26.05 and later)
- Monitoring (opt-in, see Monitoring): Slurm 26.05 and later; Grafana Alloy 1.23, Prometheus 3.17, Loki 3.7 and Grafana 13.4, pinned in `internal/observability`

## Overview

sind creates and manages containerized Slurm clusters for development, testing, teaching, and CI/CD workflows. Each node runs as a separate Docker container with systemd as init, providing a realistic multi-node Slurm environment without requiring bare-metal infrastructure.

### Operational Model

While the cluster configuration file resembles a Kubernetes manifest, sind is **not** a reconciling controller. The configuration is a one-shot, one-way input for cluster creation:

- `sind create cluster` interprets the manifest once to generate the cluster (via `--config FILE`, or `--config -` for stdin)
- sind does not continuously watch or reconcile cluster state
- sind does not automatically repair drift or failures

sind provides commands for inspection (`get`), modification (`create/delete worker`), and simulation (`power`) but these are imperative operations, not declarative state management.

This design is intentional: sind is a development and testing tool that aids the creation of more sophisticated Slurm cluster management tooling, not a production cluster controller.

### Container Startup

sind creates cluster resources in a specific order to ensure dependencies are available:

**Phase 1: Global Infrastructure**
1. Create `sind-mesh` network (if not exists)
2. Create and start the `sind-dns` container (if not exists), or start it (if stopped), in parallel with step 3. A DNS container that never started gets an empty configuration if it has no Corefile, before any command starts it, as a killed or failed create can leave one between its `docker create` and the copy of its Corefile. A running DNS container without a Corefile, as an earlier sind could start one, counts as one without records: the next DNS update writes the Corefile and restarts the container (its pinned address stays), as CoreDNS started without a Corefile serves its default and does not load one on SIGUSR1
3. Create the `sind-ssh-config` volume (if not exists)
4. Create the `sind-ssh` container (if not exists), copy a new keypair into a new volume through it, and start it (or start it, if stopped), after `sind-dns`, whose address it resolves through. An existing volume without the public key, as a killed or failed create leaves one between the volume and the keys, gets a new keypair too: no node can hold a key that never existed

A mesh that exists but is stopped, as after a host reboot, is started, the DNS container first (see Host Reboot and Docker Daemon Restart).

**Phase 2: Cluster Resources** (concurrent pipelines; the volumes wait for the network)

With `--pull`, sind pulls each distinct image of the cluster's nodes once (`docker pull`), concurrently with the preflight check, the mesh lookups and the creation of the network and volumes; the steps that run an image (the helper containers, the Slurm version check, the CVMFS check, the nsdelegate check and the nodes) wait for it and create their containers without `--pull always`, so every node runs the same image and the registry is asked once per image. Without `--pull`, sind does the same for the distinct images the daemon does not have (`docker image inspect`), so that no node container's `docker create` pulls one: it would hold one of the docker client's call slots for as long as it pulls, and the readiness checks of the nodes that have started need them. `sind create worker` pulls an `--image` the daemon does not have the same way. The mesh pulls the images of the DNS and relay containers it creates the same way, before their `docker create`, so that the pull reports its bytes in the mesh step.

1. Create cluster network → connect the realm's SSH relay container and its external containers (see External Containers) to it
2. Create config volume → write Slurm configuration, `slurmdbd.conf` for a managed db node and `jwt_hs256.key` for a managed api node (managed clusters only; see Unmanaged Cluster)
3. Create munge volume → generate and write munge key (not with identity `clientIds`, whose `slurm.key` goes to the config volume)
4. Create data volume (if needed)
5. Create state volume (backup controller only)
6. Create home volume (`users` only)
7. Detect the CVMFS backend (`storage.cvmfs` only; see CVMFS Mount)
8. Check that the Docker host mounts cgroup2 with `nsdelegate` (`cluster.CheckNsdelegate`)
9. Create the realm's journal volume `<realm>-journal` (if not exists) → make the nodes' journal directories in it (`monitoring` only; see Monitoring)

The volumes of steps 2 to 6 and 9 are created once the network of step 1 is: `docker network create` of a name that exists fails, while `docker volume create` of one succeeds and hands over the existing volume. Two creates whose realm and cluster names give the same resource names (`ci` + `42-dev` and `ci-42` + `dev` both give `ci-42-dev-*`) hold different realm locks, so both can pass the preflight check; the network decides which one gets the names before either writes into a volume, and the other fails with `cluster.ErrClusterExists`.

The nsdelegate check runs `cat /proc/self/mounts` in a throwaway container of the controller's image (`--network none`, and `--entrypoint cat`, as a custom image may set an entrypoint) and fails with the commands that enable the option, the ones `sind doctor` prints. Docker mounts a cgroup filesystem in every container, so a mount table without one is output `docker run` lost, which it can do for a container that exits at once on a busy daemon: the check runs the container again, up to three times, rather than report cgroup v1. It reads the kernel the daemon runs on, wherever that is: `nsdelegate` is an option of the whole cgroup2 hierarchy (the kernel's `cgroup-v2.rst` calls it system wide, set only by a mount or remount in the init namespace and ignored on other mounts), and the kernel lists it in every cgroup2 mount, including the one Docker gives each container in its own cgroup namespace. Without the check, a host without `nsdelegate` gets as far as the nodes and fails later, as a node or Slurm daemon that does not become ready. The check runs alongside the other steps of this phase, after the pull with `--pull`, so a create that passes it waits for no extra container start; a create that fails it rolls back the network, volumes and helper containers made by then, before any node container exists. Running it before them instead would make every create wait for a container start, for a failure that is rare: systemd mounts cgroup2 with `nsdelegate` by default.

A monitored cluster (`monitoring: true`) adds three things to this phase. The pull takes the monitoring stack's four images along with the node images, the missing ones or with `--pull` all of them, so that Phase 4 and its `--wait` limit do not wait for a download. The image probe replaces the Slurm version check: one throwaway container per distinct image that runs slurmctld or a managed slurmd, or a managed db node's MariaDB, checks that the image can serve the HTTP endpoints the stack uses and reports the Slurm version (see Monitoring), and an image that cannot fails the create with `cluster.ErrImageUnsupported` before any node container exists. And step 9 runs the journal helper, `<realm>-<cluster>-journal-helper`, a throwaway container of the controller's image without a network, which removes what an earlier cluster of the name left in `<cluster>/` of the journal volume and makes an empty directory `<cluster>/<node>` for each node; it runs after the preflight check, which rejects a cluster that exists, so it never clears a live cluster's journals.

**Phase 3: Node Containers**
1. Create and start each node container in parallel, on its cluster network and the realm's mesh (see Cluster Network)
2. Start per-node systemd D-Bus monitor immediately after each container starts
3. Wait for each node to become ready, accelerated by events
4. Set each node up in one `docker exec`, a shell script that runs these steps in order and stops at the first command that fails:
   1. On managed workers with identity `nssSlurm` or `clientIds`, check for nss_slurm and put it first in `/etc/nsswitch.conf` (see Identity Modes)
   2. On a managed api node, check for slurmrestd and its unit, then add the drop-in that lets it start in the container (see API Node)
   3. Add the cluster users and groups where the identity mode puts them (`users` and `groups` only; see Users)
   4. On the controllers of a cluster with users and a data volume, open the volume to the users (see Data Mount)
   5. Append the realm's SSH public key to root's `authorized_keys` and collect the host key (see Public Key Injection and Host Key Collection)

The script writes a marker line to stderr before each step, so that a failure names its step and shows what that step wrote, with the exit status of the command that failed (`node worker-0: adding users: exit status 9: groupadd: group 'munge' already exists`). It runs after the node's readiness wait, as ssh-keyscan needs sshd, and nss_slurm and the users are in place before Phase 4 starts the Slurm daemons and creates the Slurm accounts. A node takes the same docker calls from `docker create` to its host key whatever its role or identity mode: create, start, the readiness probes, an inspect for its addresses (alongside the setup) and the setup exec.

Every node container starts with a short `/bin/sh` entrypoint instead of the image's own entrypoint or command. As PID 1, it moves itself into `init.scope`, enables each controller of the container's root cgroup in its `cgroup.subtree_control`, and execs `/sbin/init`. On a monitored cluster it first writes the journald drop-in `/etc/systemd/journald.conf.d/zz-sind-monitoring.conf` with `SystemMaxUse=64M`, and the node mounts its directory of the journal volume at `/var/log/journal` (see Monitoring). `docker exec` puts its process in the container's root cgroup unless that cgroup has controllers enabled, and a process there makes systemd's own attempt to enable them fail (cgroup v2's no internal processes rule). An exec of sind's that landed before systemd had enabled controllers would otherwise leave every unit without them, including `Delegate=yes` daemons such as slurmd.

There is no barrier between node creation and readiness probing — each node's goroutine creates its container, starts a systemd monitor, and begins probing in a single pipeline. This allows early-starting nodes to be probed while later nodes are still being created.

#### Event-Driven Readiness

sind uses two event sources to accelerate readiness detection:

- **Docker events** — a single `docker events` stream watches all cluster containers for start/die events, filtered by the labels `sind.realm` and `sind.cluster`, both of which must match, so that the same-named cluster of another realm sends none (`monitor.DockerRealmEventsArgs`). `docker events` reads no standard input and learns that nobody reads its output only when it writes the next event, so on Linux the kernel kills it when sind dies (`execopt.WithDiesWithParent`, `Pdeathsig`): a sind that SIGKILL or the OOM killer ends leaves no `docker events` process. The stream of sind ui has the same option
- **Systemd D-Bus monitors** — per-node `busctl monitor --watch-bind=yes` streams watch for unit state changes (e.g., sshd.service becoming active or slurmd.service failing). They run until the command ends, through the waits for the Slurm daemons and the accounts. Each runs as `docker exec -i <node> sh -c 'exec 3<&0; "$@" </dev/null 3<&- & p=$!; (cat <&3 >/dev/null; kill "$p") >/dev/null 2>&1 & wait "$p"' sh busctl monitor …` (`docker.TiedExecArgs`), whose standard input is a pipe that sind keeps open, without data, while the stream runs (`cmdexec.Start`): Docker cannot signal a process that `docker exec` started, and killing the docker CLI does not stop it, but the daemon closes the exec's standard input when the CLI ends, and the shell then kills `busctl`, which would otherwise stay on the node's bus as a monitor until the node stops

When an event of the node arrives, its readiness probes re-evaluate immediately instead of waiting for the next poll tick; the events queued by then go with it, so a burst of unit changes during boot costs one probe round. A poll tick takes the events queued by then before its round as well, so the round runs the probes they concern. Each node's wait receives only its own container's events, and the docker events stream asks only for the start, die, oom, pause and unpause actions, not for the exec events of the probes. If the event sources are unavailable, sind falls back to poll-only mode transparently.

Each round runs a node's checks in order and stops at the first that fails. Within one wait, a check that has passed is not run again in later rounds while the events can tell that what it checks has changed:

- The sshd, munge and Slurm daemon checks follow their systemd units (`sshd.service`, `munge.service`, ...): an event of the unit, which became active again or failed, runs the check again, and for munge and the Slurm daemons a failed unit then ends the wait (see Readiness Checks). Events of other units run no passed check again. systemd sends unit events on the system bus only while some D-Bus client has subscribed to them (`Manager.Subscribe`), which `busctl monitor` does not do: in the sind-node image `dbus-broker-launch` keeps a subscription for as long as the bus runs, but an image without such a client, or a node before one has subscribed, sends none, and the monitor neither fails nor reports anything. So a unit check that passed is skipped only once the wait has had a unit event of the node; until then it runs again in every round.
- Any other event of the container (start, oom, pause, unpause) runs every passed check again; a die event ends the wait. The container and systemd checks have no unit, so only these events run them again.
- When the events may be incomplete, the passed checks run again: after the wait's event buffer was full, as the watcher drops what a full subscriber has no room for (but never a monitor error, which takes the place of the oldest event the buffer holds), and in every round once a monitor has stopped (the docker events stream, or the node's busctl monitor, failed or ended, e.g. in an image without `busctl`; the monitor error carries the error of its docker command with the first and last 2 KiB of the command's standard error, which `-vvv` logs, and a daemon that cannot be reached as `docker.ErrUnreachable`), once the watcher has stopped, and in poll-only mode, where nothing tells a wait what changed.

While systemd boots, a round then costs one `docker exec`, the systemd check, instead of a `docker inspect` and the exec, and once systemd runs, a round that waits for munge no longer repeats the systemd and sshd checks. The trade-off: a change that no event reports goes unnoticed until the wait ends, such as a unit that stops without failing (the systemd monitor reports only units that became active or failed). As the wait ends once every check has passed, that window is the time from a check passing to the last one passing, and the steps after the wait (the node setup's ssh-keyscan, the Slurm daemons) fail on such a node with their own errors. A final round that runs every check again before the wait ends would close the window, at the price of the calls the skipping saves in the deciding round; skipping in poll-only mode too would keep a container that exits from failing the wait at once, as the container check would not run again.

#### Readiness Checks

| Check | Description |
|-------|-------------|
| Container running | Docker container in running state |
| systemd ready | `systemctl is-system-running` returns `running` or `degraded` |
| sshd listening | Port 22 accepting connections |
| munge ready | munge service active (not with identity `clientIds`, which masks munge) |
| slurmctld ready | `scontrol ping` reports this controller UP (controllers of managed clusters; each controller of a backup pair is checked for its own host); while it does not, a failed slurmctld unit ends the wait |
| slurmctld HTTP | `GET /metrics/nodes` on port 6817 answers 2xx on `controller`, `GET /livez` on `controller-backup`, whose standby slurmctld redirects the metrics (monitored clusters only, after slurmctld ready). The request goes through bash's `/dev/tcp`, as the sshd check does; a failure names `CommunicationParameters` and `SlurmctldDebug`, as slurmctld logs a missing HTTP parser only at debug level |
| slurmd ready | slurmd service active (managed workers only) |
| workers registered | `sinfo --nodes=<workers>` on the controller lists each managed worker in a registered state (`slurm.NodeStateRegistered`: not `unknown`, `future`, `down`, `inval`, and no `*` for a node that does not answer; a drained node has registered). One `sinfo` for all the workers in each round, after their slurmd units are active: slurmd tells systemd it is ready before it registers with slurmctld. `inval` (slurmctld rejected the registration, e.g. fewer CPUs or less memory than the node's definition) ends the wait at once, with slurmctld's reason |
| sackd ready | sackd service active (the submitter of a managed cluster with identity `clientIds`) |
| slurmrestd ready | slurmrestd service active and port 6820 accepting connections (managed api node) |
| slurmdbd ready | slurmdbd service active (managed db nodes). mariadb is started before it with `systemctl enable --now`, which returns once the unit is active |
| cluster registered | `sacctmgr show cluster` on `controller` lists the cluster (`accounts` only, before the accounts are created) |

A unit that has failed does not recover on its own: a failed munge, slurmctld, slurmd, sackd, slurmrestd or slurmdbd unit fails `sind create cluster` and `sind create worker` at once, with the tail of the unit's journal. So does a container that exits, and a worker whose registration slurmctld rejects. Thus exit status `0` of `sind create cluster` and `sind create worker` means that slurmctld has the registration of every managed worker they made.

`--wait DURATION` (default `SIND_WAIT`, else `5m`; `0` for no limit) bounds how long `sind create cluster` and `sind create worker` wait for the nodes and Slurm: the node checks above, the Slurm daemons, the workers' registration, and with `accounts` the cluster's registration with slurmdbd and the `sacctmgr` commands. Each node's limit counts from when its container has started, so image pulls do not count; the steps after the nodes are ready (Phase 4) end the limit after the last node container started. When a node or check is not ready in time, the command fails with status `1`, not `130`, with an error that names the node and its last failing check (`cluster "dev" not ready within 5m0s: node worker-0: timed out; last probe error: probe munge: ...`; `sind create worker` says `workers of cluster "dev" not ready within …`, and a worker that does not register `… workers' registration with slurmctld: timed out; last probe error: probe registered: not registered with slurmctld: worker-0 (unknown*)`). The library returns that error wrapping `cluster.ErrNotReady`; `config.Cluster.Wait` and `WorkerAddOptions.Wait` set the limit, and zero sets none. The delay between probe rounds is `CreateOptions.Interval`, `WorkerAddOptions.Interval` and `WaitOptions.Interval` (with `WaitOptions.Wait` the limit of `WaitNodes`); zero is `cluster.DefaultReadinessInterval`.

The power commands that start nodes (`on`, `reboot`, `cycle`, `unfreeze`) wait for the same checks with `--wait` (see Power Control).

When a check fails for good, or the limit runs out, `sind create cluster` removes the resources it created, and the mesh if this invocation set it up and no other cluster uses it (a library caller can reuse one `mesh.Manager` for several creates). If that cleanup fails too, `sind delete cluster` removes what is left.

**Phase 4: Mesh Registration, Slurm and Home Directories** (concurrent)

After all nodes are ready, sind runs mesh registration (batch DNS → known_hosts: the DNS records first, so that a create that fails or is killed leaves no `known_hosts` entry of the cluster without a DNS record, which is what a later delete looks for), Slurm enablement, with `users` the creation of the home directories and, with `monitoring`, the monitoring stack (the progress step `monitoring`: create or start the realm's stack, wait until it is ready, and sync Alloy with the new nodes) concurrently. This is safe because Slurm uses short hostnames (`controller`, `worker-0`) resolved by Docker's embedded DNS on the cluster network, which nodes join with gateway priority 1 so that it answers before the mesh (see Cluster Network). The mesh DNS records (`*.cluster.realm.sind`) are only used for SSH relay access and host-side resolution. Unmanaged clusters skip Slurm enablement.

With a managed db node, Slurm enablement starts on the db node: mariadb, the accounting database and user, then slurmdbd, which must be active before slurmctld and slurmd are enabled (in parallel, as without a db node). slurmrestd on a managed api node, and sackd on the submitter with identity `clientIds`, are enabled alongside slurmctld and slurmd. Once every daemon is ready, sind waits on the controller until slurmctld has the registration of every managed worker (the check workers registered: `sind create cluster` on `controller`, `sind create worker` on the controller in control). slurmctld registers the cluster with slurmdbd when it starts (see Database Node). With `accounts`, sind then waits until `sacctmgr show cluster` lists the cluster and creates the Slurm accounts and associations (see Slurm Accounts).

On a monitored cluster, the stack's mesh DNS names (`grafana.<realm>.sind`, `prometheus.<realm>.sind`, `loki.<realm>.sind`) are registered once the concurrent group has finished: `AddDNSRecords` reads, edits and rewrites the Corefile, and the realm lock serializes commands but not the goroutines of one, so a second writer running beside the nodes' registration would lose one set of records.

### Design Goals

- Familiar UX for kind users
- sind itself needs no root/admin privileges (sudo) and starts no container with `--privileged` (what the nodes can reach is in Security Model); the Docker daemon must be rootful, and 10 or more nodes on one host need a higher `fs.inotify.max_user_instances`, which takes root to set (see Prerequisites)
- SELinux compatible: clusters work on hosts whose Docker daemon labels containers, without host
  policy changes (the nodes then run unconfined, see Mount Options)
- Support for both static and dynamic Slurm node configurations

### Implementation

sind is written in Go and designed for dual use:

1. **CLI tool** - Standalone command-line interface
2. **Go library** - Embeddable package for wrapper tools and integrations

The CLI command structure is reflected in the library API, allowing programmatic access to all sind operations.

Library API: the packages under `pkg/` are sind's public Go API: `cluster` (the operations, their options and read models, the sentinel errors, and the `Label*` constants of sind's resources on the daemon), `config` (the schema, `Parse`, `ApplyDefaults`, `Validate`, `ValidateAll`, `Warnings`), `state` (the state directory and the realm lock), `mesh` (`Manager`), `docker` (`Client`, its identifier types and results), `cmdexec` (`Executor`, `OSExecutor`, `Process`, `ExitError`, `LoggingExecutor`) and `log`. Nothing under `internal/`, `cmd/` or `tools/` is: the node construction, readiness probes, Slurm config generation, the monitoring stack, the SSH export, the doctor checks and the options of `OSExecutor` live there, and change with any release. The module is v0, for which Go's module versioning promises nothing; sind's rule is that a change that breaks the public API, a removed or changed exported name, signature, field or method, or a changed constant value, comes only in a minor release, from a pull request labelled `breaking-api` whose commit is marked `!` with a `BREAKING CHANGE:` line, which the release notes list. Where the old name can stay for a release, that release marks it `Deprecated:` first. The API workflow (`.github/workflows/api.yml`) runs `.github/scripts/api-check.sh`, which compares the public packages of a pull request with those of its base with `apidiff` and fails on an incompatible change unless the label is set. From v1.0.0 on, the public packages follow semantic versioning. Pinned versions that change with every bump are functions, not constants (`mesh.DNSImage()`, `config.DefaultNodeImage()`), so that a bump is no API change. The `go` line of `go.mod` is the oldest Go a library caller can build sind with; its `toolchain` line, which sind's own builds use, does not reach callers, so CI's Oldest Go job builds and vets `pkg/` with the Go of the `go` line.

The progress contract below is go-clikit's `progress` package, a v0 module of its own: its stability is go-clikit's. The API check compares it as part of sind's API, so a go-clikit bump that removes or changes a name of it is a breaking change of sind's, which the release notes name with the go-clikit versions. The public API also carries `afero.Fs` (`github.com/spf13/afero` v1) and `*yaml.Node` (`go.yaml.in/yaml/v3`) in its signatures, both of modules at v1 or later.

Library contract of `cluster.Create`: the caller checks the daemon (`cluster.CheckDaemon`), takes the realm lock, and calls `cluster.CreateInRealm`, which sets up the mesh (`mesh.Manager.EnsureMesh`), removes a mesh it made when that fails (the step `rollback`), and then runs `Create`; `Create` alone is for a realm whose mesh is set up. `Create` applies the config's defaults (`config.Cluster.ApplyDefaults`; a node without an image gets `config.DefaultNodeImage()`, the image of the sind release the caller's module requires, or `latest` for a sind module between releases) and validates the config itself before it creates anything, and refuses a config `realm` other than its `mesh.Manager`'s realm, the realm it creates the cluster in. The CLI resolves the realm first and sets it on the config, and runs `CheckDaemon` before it takes the lock, so that an unsupported daemon fails before the command waits for another. `ExampleCreateInRealm` (`pkg/cluster/example_test.go`, in the package's Go documentation) shows the whole sequence of a library caller, with the SSH config export (`ExportSSHConfig`) after the change. Two changes of the same mesh file through a `mesh.Manager` (the Corefile, or the relay's `known_hosts`) must not run at once, while changes of different files may; the realm lock is what serializes the changes of sind processes.

Errors that a library caller branches on wrap exported sentinels, so `errors.Is` tells them apart without matching messages: `cluster.ErrClusterExists` (preflight conflicts), `ErrClusterNotFound` (a cluster or its controller is missing), `ErrNodeNotFound`, `ErrNodesConfMissing` (managed workers without `sind-nodes.conf`), `ErrNotReady` (the `--wait` limit ran out), `ErrNetworkFull` (the nodes do not fit on the realm's mesh or the cluster network, see Limits), `ErrImageUnsupported` (an image of a monitored cluster cannot serve the HTTP endpoints the monitoring stack uses) and `ErrNoMonitoring` (`GetMonitoring` in a realm without a monitoring stack). Every function that takes the name of a cluster that must exist wraps `ErrClusterNotFound` for a cluster the realm does not hold, and every one that takes node names wraps `ErrNodeNotFound` for a node its cluster does not have, `WorkerRemove` included. The exceptions: `Delete` of a cluster that does not exist is no error, and `NodeServices`, which takes one node, reports a missing cluster as a missing node. The errors for a Docker daemon, docker CLI or host that cannot run sind nodes wrap `ErrRootlessDaemon`, `ErrUsernsRemap`, `ErrCgroupV1`, `ErrDockerTooOld` or `ErrDockerCLITooOld` (`CheckDaemon`, `DaemonSupport`), or `ErrNoNsdelegate` (`CheckNsdelegate`, which `Create` and `WorkerAdd` call before they create a node container; it wraps `ErrCgroupV1` too for a host without cgroup2). `Create` returns only an error; the cluster's state and nodes are those of `GetStatus` and `GetNodes`. `WorkerAdd` returns the new workers as `[]*NodeSummary`, the type `GetNodes` lists, whose `ShortName` is the worker's name in its cluster. When `Create` or `WorkerAdd` fails and its rollback fails too, the returned error joins the rollback's failures to the original one (`errors.Join`), so the caller learns that resources were left behind. The errors of options name an option by its Go field, not by a flag: `WorkerAddOptions.Check` returns an `*OptionError` whose `Field` is the option (`WorkerAddOptions.CPUs must not be negative`), and the CLI names its flags with `CheckNamed`; the CLI adds the `--unmanaged` hint to `ErrNodesConfMissing`. Some other errors still name the CLI's remedy, such as `--pull` for an outdated cached image and `sind delete cluster` after a failed rollback. pkg/cluster reads no `SIND_*` variable: the CLI resolves `--realm`, `SIND_REALM`, `SIND_CLUSTER` and the config with `ResolveRealm` and `ResolveCluster` of internal/envvar.

The operations report their progress as go-clikit spans on the context they are given (see Progress Display): a library caller that puts a progress Bus in it (`progress.WithBus`) gets the spans the CLI draws, and without one every span is a no-op.

### Go Dependencies

sind uses a minimal set of dependencies, following [kind](https://kind.sigs.k8s.io/)'s approach of favoring simplicity and compatibility.

The library compiles only part of them: the packages under `pkg/` build with go-clikit, go-nodeset, `creack/pty`, afero, `go.yaml.in/yaml/v3` and `golang.org/x/crypto`, `sync`, `sys` and `text` (`go list -deps ./pkg/...`); cobra, ophis, the MCP SDK, lipgloss, termenv and `charmbracelet/log` are the CLI's and in no library caller's binary. The CLI and the library share one module, though, so every requirement of `go.mod`, the CLI's and the tests' (testify) included, joins the module graph of a caller and takes part in its minimal version selection: a caller that requires one of these modules too builds with at least sind's version of it. A module of its own for the CLI would end that, at the cost of a second module to tag and of `go install` paths that change; sind keeps one module.

| Dependency | Purpose |
|------------|---------|
| `github.com/spf13/cobra` | CLI framework |
| `go.yaml.in/yaml/v3` | YAML configuration parsing (YAML 1.2) |
| `log/slog` (stdlib) | Structured logging interface |
| `github.com/charmbracelet/log` | Colorized log output (slog handler) |
| `github.com/charmbracelet/lipgloss` | Style of the TRACE level in the log output, and the colour profile of stderr for the log lines, also those a progress display carries |
| `github.com/muesli/termenv` | The colour profiles lipgloss reports, for the colours of the log lines |
| `github.com/GSI-HPC/go-clikit` | Progress spans, their displays and the event log (`progress`, `progress/display`, `progress/cliprogress`, v0.11.0; see Progress Display), and TTY detection for interactive commands and the progress display (`cliprogress.IsTerminal`); reading the activity log back, for `sind ui` and the progress notifications of MCP tool calls (`progress/eventlog`, `progress/mcpprogress`); the pools of the power commands and `delete cluster --all` (`fanout`); escaping of the text sind prints from docker, containers and other clients (`termtext`): the final error line, `Warning:` lines, `get` table cells and `doctor` details; the strict command tree, the usage errors that exit 2, the flag errors among them (`cobratree.FlagError`), and the build info of `sind version` (`cobratree`); the type of the checks of `sind doctor` and their human output (`doctor`); the tables and JSON output of `get`, and the JSON of `doctor` (`cliout`); whole-file writes of editor configurations, the MCP stream's token and the configs of `sind ui` (`fsutil`); the server of `sind ui`, with its request checks and sessions, pages, live updates, scripts and static files, single instance and browser launch (`localweb` and its `page`, `session`, `sse`, `htmx`, `assets` and `launch`; see Web UI) |
| `github.com/creack/pty` | The pseudo-terminal of `docker pull`, which writes its byte counts only to a terminal (`execopt.WithTerminal`) |
| `github.com/njayp/ophis` | MCP server framework, and the flag filter of the MCP tools (`ophis.ExcludeFlags`) |
| `github.com/tailscale/hujson` | `sind mcp <editor> enable` and `disable`: edits an editor's MCP configuration (JSON with comments and trailing commas) in place, keeping its other settings, comments and formatting |
| `github.com/modelcontextprotocol/go-sdk` | MCP request and result types for the ophis tool middleware; the bearer-token check and HTTP server of `sind mcp stream` |
| `github.com/spf13/afero` | Filesystem abstraction for testability |
| `golang.org/x/crypto` | The OpenSSH encoding of the SSH relay's ed25519 keypair (`ssh`) |
| `golang.org/x/sync` | Errgroup for concurrent operations |
| `golang.org/x/sys` | Advisory file locking (flock) of the realm lock and of the activity log's rotation, and the check whether a lock holder still runs (kill) |
| `github.com/GSI-HPC/go-nodeset` | Node arguments: ClusterShell node set expressions (ranges, steps, set operators) |

**Node sets** in node arguments (e.g., `worker-[0-2,5]!worker-1`) are parsed by go-nodeset, an implementation of the ClusterShell syntax with set operators; see [Node Arguments](#node-arguments).

### Docker Interaction

sind interacts with Docker by **shelling out to the `docker` CLI** rather than using the Docker SDK for Go. This approach, proven by kind, provides:

- Simpler maintenance and fewer dependencies
- Wider compatibility across Docker versions
- Avoids tight coupling to Docker daemon internals

sind wraps command execution in a thin abstraction layer (`pkg/cmdexec`) using Go's `os/exec` package, with proper output handling and error reporting. The executor interface is shared across `pkg/docker`, `pkg/mesh`, and `pkg/cluster`.

A `docker.Client` runs at most 16 docker commands at once (`docker.MaxConcurrentCalls`); the others wait for a free slot. Creating a cluster probes every node in its own goroutine, and the bound keeps a large cluster from forking hundreds of docker processes that compete with the booting nodes for the daemon. It limits the commands, not the per-node goroutines, so every node still boots at once. Long-lived streams (`docker events`, `busctl monitor`) take no slot.

Each docker command of a `docker.Client` is also a hidden progress call (see Progress Display), named after its subcommand, with the verb of a management command (`docker exec`, `docker network create`) and never its arguments: queued while it waits for a slot, running once it has one, and ended with docker's exit code when it failed. `cmdexec.OSExecutor` tees what a command writes through `progress.Tee`, so that a span that shows lines, a target of `pull images` or a part of the mesh, shows the newest line docker wrote: its standard error, and its standard output only for `docker pull`, which writes its status there; every other command writes data there, an ID, a name or the JSON of `inspect`, which `docker.Client` marks as such (`execopt.WithStdoutAsData`), so that the row of the relay shows the pull its `docker create` makes and not the container's ID. `docker pull` runs without `--quiet` for that, and with its standard output on a pseudo-terminal (`execopt.WithTerminal`: `OSExecutor` opens one of `execopt.TerminalWidth`, 100, columns with `github.com/creack/pty`, falls back to a pipe where it cannot, and turns what the command draws there into plain lines with `execopt.TerminalLines`, which drops the escape sequences and ends a line at a carriage return, a line feed and a move of the cursor up or down), as docker writes the bytes each layer has downloaded only to a terminal (the CLI drops the progress of `Downloading` and `Extracting` elsewhere). Its output is still not kept, apart from what the pull count reads: `docker.Client.PullImage` installs a line parser in the context (`execopt.WithLineParser`, which `OSExecutor` hands to the `progress.Tee` of both streams) that follows the status lines of the layers (`<12 hex digits>: Pulling fs layer`, `Downloading  1.05MB/45.6MB 3s`, `Pull complete`, `Already exists`, and the others; a line or status it does not know is ignored) and reports the pull on the target of the image as work, `progress.Update(Work(unit, size))` and `SetAmount(amount)`, so that the event log has `amount`, `size` and `unit` and never a line. A span keeps the unit it is given first, so the count reports nothing until it knows the unit: `bytes` once a line carries the bytes of a layer, the bytes downloaded out of the size of the layers to download, with those the daemon has left out, and with the size of the layers still waiting guessed as the mean of those known, docker telling a layer's size only once it downloads it; and so that the share done never goes back when a guess was short, the size is held down to what keeps the share where it was until the bytes catch up. `items` when a layer is complete before any line carried bytes, as without a terminal: the layers done out of those docker has told of. A pull that writes no layer, as one of an image the daemon has, ends as one item of one; a pull that succeeds ends with every layer done.

**Runtime support:** Docker only. Support for alternative runtimes (Podman, nerdctl) may be added later via a provider abstraction pattern.

## Security Model

sind is a tool for development, tests and teaching, not a security sandbox. Its defaults are defensive: a mistake in a cluster stays in the cluster. Code that attacks the host from a node on purpose is out of scope, as nodes share the host's kernel. A default that only hostile code can use is still a defect, which sind fixes where the fix is cheap and does not hurt the use of the tool. `docs/content/security.md` tells users the same.

**Main rule:** with the default settings, nothing that runs in a node can damage the host, the user's files or the user's accounts. Each exception needs an explicit choice, a flag, a variable or a config key, and sind says what it opens. A default, the working directory or a sentence in the docs is no choice. sind asks no questions: a choice works the same in a script.

| | Rule | How |
|---|---|---|
| 1 | Without a choice, a node writes no file of the host | the data volume (Data Mount) |
| 2 | What the user's jobs write in a shared directory belongs to the user | the host's user in the cluster (Users) |
| 3 | A node gets no capability, device or weaker protection that it does not need | `MKNOD` and `NET_RAW` dropped; `writable-cgroups` and `label=disable` for systemd |
| 4 | One node does not use up the host | CPU and memory limits. Docker has none for inotify instances, and none for the disk on most storage drivers |
| 5 | sind opens nothing to other machines | no published ports; `sind ui` and `sind mcp stream` listen on loopback |
| 6 | sind changes only the host settings that it names | host DNS through systemd-resolved, `ssh_config` in its own state directory |
| 7 | Only the user can read secrets | key and token files of mode 0600; no secret in a command line, log, page or tool result |
| 8 | No web page and no other account acts through sind | tokens, origin checks (Web UI, MCP) |
| 9 | What a node prints is data | escaped in messages and pages |
| 10 | sind says what an option opens, when it is used | `Note:` and `Warning:` lines |
| 11 | The user can verify what sind runs | attestations of binaries and images |
| 12 | One realm does not change or read another | networks, keys and names of each realm |

The border is the realm: clusters of one realm share its mesh and trust each other. An AI client over MCP gets root in the nodes, as a job can have, and no new opening without `--host-access` (MCP Server). An account with Docker access is root on the host, so nothing in sind protects from it.

For reviews: that a behaviour is documented, or that the user could do the same with another option, does not refute a finding about security or data loss. Only this model does.

## License

This project is licensed under the GNU Lesser General Public License v3.0 or later (LGPL-3.0-or-later).

## Commit Guidelines

The git history follows [Conventional Commits](https://www.conventionalcommits.org/) style.

### Principles

- **Fine-grained commits** - Each commit should represent a single logical change, sized for easy comprehension when reading history
- **Context-free messages** - Commit messages state facts about the change, not the development story; they are written for future readers of the history, not as a journal of the development process
- **No narrative** - Avoid "I tried X, then Y, finally Z worked"; instead state what the commit does

### Format

```
<type>(<scope>): <description>

[optional body]

[optional footer]
```

Types: `feat`, `fix`, `docs`, `style`, `refactor`, `test`, `chore`, `build`, `ci`

Footer: commits written with substantial help from an AI coding tool carry a `Co-Authored-By:` trailer naming the tool (e.g. `Co-Authored-By: Claude <noreply@anthropic.com>`); see the AI disclosure in the README.

## CLI Design Guidelines

Rules for maintaining consistency when adding new commands, flags, and output.

### Command Structure

Commands follow **verb-noun** ordering with a two-level hierarchy:

```
sind <verb> <noun> [ARGS] [FLAGS]
```

- Multi-resource verbs (`create`, `delete`, `get`, `power`, `connect`, `disconnect`) group noun subcommands
- `mcp` groups the MCP server commands (`start`, `stream`, `tools`) and one command per editor (`sind mcp claude enable`)
- Single-purpose verbs (`ssh`, `enter`, `exec`, `logs`, `doctor`) stand alone
- Standalone verbs are reserved for frequently-used operations that justify a short path
- Groups print their help when invoked bare and fail on an unknown subcommand (`sind get bogus` exits 2), naming the closest subcommand or, for the removed `sind status`, the command that replaced it (`cobratree.Strict` in `NewRootCommand`, once the tree is built, so it covers every group). They fail with `--help` too (`sind get bogus --help`): a group's help flag (`groupHelp`, which `groupHelpFlags` gives every group after `cobratree.Strict`) reads as unset to cobra, which would print the help before it checks the arguments, and the group's `RunE` prints it once the check has passed
- cobra's built-in `help` and `completion` commands follow the same rule, as `cobratree.Strict` adds them before it makes the tree strict: `sind completion fish-typo` fails like any group, and `sind help TOPIC` fails unless TOPIC names a command in full (`sind help bogus`, `sind help get bogus`) or a topic of `sind help topics`

### Argument Conventions

| Pattern | Positional | Default | Examples |
|---------|-----------|---------|---------|
| Cluster name | `[NAME]` or `[CLUSTER]` | `SIND_CLUSTER`, else `"default"` | `get cluster`, `enter`, `get auth-key` |
| Node targets | `NODES` (required) | — | `power shutdown`, `delete worker` |
| Node format | `shortname.cluster` | cluster defaults to `SIND_CLUSTER`, else `"default"` | `worker-0.dev`, `controller` |
| Node sets | ranges and set operators | — | `worker-[0-2].dev`, `worker-[0-3]!worker-2` |
| Pass-through | after `--` separator | — | `ssh NODE -- cmd`, `exec -- cmd` |

Rules:
- Cluster names are **always positional**, never flags
- Node targets are node set expressions; a command joins its node arguments with a space, which is a union
- Use `optionalCluster` (`cobra.MaximumNArgs(1)` plus the name check) for optional cluster, read with `clusterArg` (without one, `SIND_CLUSTER`, else the default cluster: `envvar.ResolveCluster`), `cobra.MinimumNArgs(1)` for required nodes, and `noArgs` for none: it says `accepts no arguments, received N` in the words of cobra's other arity checks, where `cobra.NoArgs` calls the argument an unknown command

### Flag Conventions

- **Long-form only** by default; add short flags (`-f`) only for frequently-typed flags
- **Kebab-case** for multi-word flags: `--tmp-size`, `--cap-add`
- **Boolean flags** for mode switches: `--all`, `--pull`, `--unmanaged`
- **Three persistent root flags**: `--realm`, `--progress` and `--progress-log` (inherited by every subcommand). `PersistentPreRunE` checks `--realm` and `--progress` for every command before it acts (`checkRealmFlag`, `checkProgressFlag`), so a value that is not valid is a usage error even for a command that does not use it (cobra handles `--help` and `--version` before `PersistentPreRunE`, so these print their text without the checks); `--progress-log` is opened only by the commands that show progress, as opening it creates the file
- **One persistent root counter**: `-v` (repeatable, controls log verbosity; inherited by every subcommand). Without it, `SIND_VERBOSE` gives the count as a number
- `ssh` passes its arguments through to SSH, so the root flags and `-v` must precede it (`sind -v ssh worker-0`); only a leading `-h` or `--help` is sind's, and an argument that begins with `--` before the `--` separator is a usage error, as SSH has no long options. `exec` parses its own flags up to its `--`. Their usage lines put `[flags]` where the flags go (`DisableFlagsInUseLine`): `sind exec [flags] [CLUSTER] -- COMMAND [ARGS...]`, and none for `ssh`, whose help says that sind's flags go before it

### Environment Variables

A `SIND_*` variable stands in for a flag, or for an argument, that the command line does not give, so that a value that stays the same for a shell or a CI job is set once. `internal/envvar` names every variable that sind reads and lists those that stand in for the command line (`envvar.CommandLine`); the CLI, `pkg/cluster` and sind ui name a variable only by its constant there.

- **Name**: `SIND_` and the long name of the flag in capitals, with `_` for `-`: `--progress-log` is `SIND_PROGRESS_LOG`. The cluster argument, `NAME` or `CLUSTER`, and the cluster of a node argument are `SIND_CLUSTER`.
- **Precedence**, the same for every variable: the command line, then the variable, then the config file, which only `create cluster` reads, then the default. A flag given empty is given: `--progress-log ""` wins over `SIND_PROGRESS_LOG`. `SIND_DATA` is the exception, as `--data` is: a config that sets where the data is wins over both (see Data Mount).
- **Empty is not set**: a variable set to the empty string counts as not set (`envvar.Lookup`), except `SIND_PROGRESS_LOG`, whose empty value writes no event log.
- **Bad values**: a variable is not the command line, so a value that sind cannot use is no usage error. A variable that changes where or how a command acts fails the command with exit status `1`, and the error names it: `SIND_REALM: invalid realm name "ci_42": ...` for a name, and for a value outside those the flag takes, the form of the flag's error (`invalidEnvValue`): `invalid SIND_OUTPUT value "yaml": want human or json`. sind checks it only when it is in effect, not when the command line wins over it or the command does not use it: `create worker` without `--image` has no image to pull and reads no `SIND_PULL`. A variable that changes only what sind shows on stderr fails no command and says why in one line (`SIND_PROGRESS`, `SIND_PROGRESS_LOG`, `SIND_VERBOSE`).
- **Help**: the usage of each flag that a variable stands in for names the variable, in one form: `(default: SIND_PROGRESS, else auto, ...)`. `TestEnvVarsInHelp` checks it for every flag whose name a variable of `envvar.CommandLine` takes, and that the help of every command whose arguments name a cluster or nodes names `SIND_CLUSTER`: `CLUSTER defaults to SIND_CLUSTER, else "default".`
- sind ui hands its children none of its own values of the variables of `envvar.CommandLine`, and sets one of them itself, `SIND_PROGRESS=none`, so that its children write the default activity log (see Web UI). It also sets `NO_COLOR=1` and drops `CLICOLOR_FORCE`, as it reads the log lines of a child's standard error to say why it failed; the MCP server hands its tool calls its own environment, with the changes `asMCPServer` makes (see MCP Server).

| Variable | Stands in for | Default |
|----------|---------------|---------|
| `SIND_REALM` | `--realm` | the config's `realm`, else `sind` |
| `SIND_CLUSTER` | the cluster argument, and the cluster of a node argument that names none | `default`; for `create cluster` the config's `name`, else `default` |
| `SIND_OUTPUT` | `-o` of `get` and `doctor`; MCP tools always pass `-o json` | `human` |
| `SIND_VERBOSE` | `-v`, as a number: `2` is `-vv` | `0`: errors only |
| `SIND_WAIT` | `--wait` of `create cluster` and `create worker`, and of `power on`, `reboot`, `cycle` and `unfreeze` | `5m` for `create`; no wait for `power` |
| `SIND_PULL` | `--pull` of `create cluster`, and of `create worker` with `--image` | `false` |
| `SIND_DATA` | `--data` of `create cluster` | `volume` |
| `SIND_PROGRESS` | `--progress` | `auto` |
| `SIND_PROGRESS_LOG` | `--progress-log` | the activity log |
| `SIND_LOG_TIMESTAMPS` | nothing: `false` leaves the time stamp off log lines, which the MCP server sets for its tool calls | time stamps on |
| `SIND_MCP_HOST_ACCESS` | `--host-access` of `sind mcp start` and `sind mcp stream`, which set it for their tool calls | `false` |
| `SIND_MCP_TOKEN` | nothing: the bearer token of `sind mcp stream`, which a command line would show to the other users of the host | a new random token |

`docs/content/usage/environment.md` lists them for users, with the other variables that sind reads, such as `DOCKER_HOST` and `XDG_STATE_HOME`.

### Output Conventions

| Command type | Output | Target |
|-------------|--------|--------|
| List resources (`get`) | table by display width (`cliout.Table`), uppercase headers, 2-space padding | stdout |
| Single value (`get auth-key`) | raw value, one line | stdout |
| Checks (`doctor`) | one ✓/✗/! line per check (`!` for a warning, a check that did not pass but does not fail doctor), the fix instructions, each once, after the list of checks | stdout |
| Mutations (`create`, `delete`, `power`, `connect`, `disconnect`) | nothing on success where stderr is not a terminal; on a terminal, the progress display of the commands that have one (see Progress Display) | stderr |
| Errors | structured slog at error level (always visible) | stderr |
| Warnings | `Warning: ...` prefix | stderr |
| Notes | `No <things> found in <where>.` below a table that lists nothing; `Note: ...` for any other remark on the output (`get ssh-config`) | stderr |
| Logs (`-v`) | structured key=value, colorized on TTYs | stderr |
| Progress (`--progress`) | live tree, counter or plain lines; a summary line for a command that failed or was interrupted | stderr |

Rules:
- Mutations are silent where stderr is not a terminal, unless `--progress plain` asks for lines — `exit 0` is the confirmation; use `-v` for logs. On a terminal they draw their progress, which leaves one line for each step they finished and, when they fail, a summary line (see Progress Display); without a display, stderr carries byte for byte what it would without progress
- Errors are always visible (slog error level is always enabled, even without `-v`), except that `ssh`, `exec`, `enter` and `logs` add none when the program they run fails: it writes its own
- A docker CLI that is missing or cannot reach the daemon fails every command that needs Docker with the same line, which names no step and no exit status: `Docker is not reachable: ` and the line of docker's error that says so (`docker CLI not found in PATH` for a missing CLI), then ``; run `sind doctor` for the fix`` (`docker.UnreachableError`, matched by `errors.Is(err, docker.ErrUnreachable)`; every `docker.Client` call classifies its error)
- The final error line, and the `Warning:` line printed when the SSH config export fails, are escaped: it can quote what docker or a container wrote, so control characters, bidirectional controls and invalid UTF-8 in it are shown as `\x1b`, `\u202e` or `\xff` instead of reaching the terminal; newline and tab are kept. The cells of `get` tables (`cell`), whose text comes from labels, containers and docker, and the details of `doctor` checks are escaped the same way; a table cell also shows tab and newline as `\t` and `\n`, which would otherwise start a column or a row. JSON output, the `sind logs` stream and key or `known_hosts` output are written unchanged
- Listings are in natural order of their names, digits by value (`dev2` before `dev10`, `worker-2` before `worker-10`, `internal/natsort`), in tables and JSON alike: clusters, realms, networks, volumes, the clusters of `get monitoring` and of `delete cluster --all`, shell completion, and `get dns` by host name; `get nodes` orders by cluster, then role, then name
- An empty table cell is `-`, such as the IP of a stopped node or the `HA` of a worker, so that every row has all its columns for `awk` and `cut`; JSON output keeps `""`
- A table that lists nothing still prints its header on stdout, and a note on stderr says so and where sind looked, so that a lone header is not taken for a failure (`noteNone`): `No clusters found in realm "sind".`, and the same for `get nodes`, which names the cluster it was given (`No nodes found in cluster "dev" in realm "sind".`), `get networks`, `get volumes`, `get dns`, `get realms` (`No realms found.`), the `CLUSTERS` table of `get monitoring` (`No monitored clusters found ...`) and `mcp <editor> list`, which names the file it read (`No MCP servers found in "<path>".`), as a mistyped `--config-path` reads as an empty file. JSON output has an empty list and no note
- Command output (tables, status, doctor) is monochrome — no ANSI escapes
- Log output (`-v`) is colorized on interactive terminals, plain when piped
- Unicode checkmarks (✓/✗; `!` for the warnings of `doctor`) only in `get cluster`, `get node` and `doctor` output, and in the progress display, which draws ASCII marks unless the locale is UTF-8
- All `get` subcommands and `doctor` accept `--output|-o {human,json}`; the default is `SIND_OUTPUT`, else `human`
- The commands with their arguments and flags, the `SIND_*` variables, and the JSON output of each `get` subcommand, `doctor` and `version --json` are stated in golden files (`cmd/sind/testdata/cli.txt`, `cmd/sind/testdata/json/`), which the tests of `cmd/sind` compare: a change to the surface that scripts depend on changes its file in the same commit (`go test ./cmd/sind -update`). A new `get` subcommand without a golden file of its JSON output fails `TestJSONGoldens_CoverTheCommands`

Exit status and signals:
- `0` on success, `1` on failure, `2` for a usage error, `130` when SIGINT, SIGTERM or SIGHUP interrupted the command (`cmd/sind/exitcode.go`). Scripts branch on them, so a status may be added but never renumbered
- A usage error is a command line that sind rejects before it acts: an unknown command or flag, a flag value or argument that is not valid, or the wrong number of arguments (the removed `sind status` points to `get cluster`). An error in the arguments of a command, the wrong number of them or one that is not valid, ends with the command's usage line, `(usage: sind power on NODES)`: `cobratree.Strict` adds it to every `Args` check, and `usageLines`, through `withUsageLine`, to the errors a command's `RunE` marks with `argsError` (node arguments, the arguments `ssh` and `exec` parse themselves, `delete cluster --all NAME`). An error in a flag value does not get it, as the usage line does not show the flags. That is every pflag parse error, wherever it happens (cobra parses the flags of the parents it traverses without its `FlagErrorFunc`, and `exec` parses its own), every `Args` check (`cobratree.Strict` wraps them all, those of the groups and of `help` among them), and the checks a command makes of its arguments and flags before it acts, which return `cobratree.Usage(err)`: node arguments, `-o`, `--realm`, `--progress`, `--progress-log`, and the arguments `ssh` and `exec` parse themselves. A flag value outside the words a flag takes reads `invalid --output value "yaml": want human or json` (`invalidFlagValue`, for `-o`, `--type`, `--progress` and `--log-level`), and one pflag cannot parse as the flag's type reads the same, with what it wants instead of Go's parser error (`invalid --wait value "5": want a duration with a unit, such as 90s, 5m or 1h30m`; `cobratree.FlagError`, for int, count, bool and duration flags: the root's `FlagErrorFunc`, and in `run` for the flags of the parents cobra traverses, which cobra parses without it). A value the CLI checks like a config setting names the flag (`device "dev/fuse" in --device: host path must be absolute`). A `SIND_*` variable and the config file are not the command line, so an invalid one exits `1`, but for `SIND_PROGRESS`, `SIND_PROGRESS_LOG` and `SIND_VERBOSE`, which fail no command (see Environment Variables and Progress Display)
- `ssh`, `exec`, `enter` and `logs` exit with the status of the docker command they run, which `docker exec` takes from the command it ran (for `ssh`, from `ssh` and the remote command), and print no error line. A docker killed by signal N exits 128 + N, as a shell reports it, except SIGINT, SIGTERM and SIGHUP, which exit `130` like an interrupted sind: they reach docker when sent to sind's process group, and the status must not depend on which process ends first. They end the docker CLI only: Docker cannot signal a process that `docker exec` started, and the daemon only closes its standard input when the CLI ends, so the command in the node, and for `ssh` the `ssh` in the relay, run on until they end, or for a command that reads its standard input, until it reads the end. sind cannot tie the command of `ssh`, `exec` or `enter` to the CLI as it ties its own follows (`docker.TiedExecArgs`), since the user's standard input goes to the command; the docs say to bound a long command with `timeout` in the node. `logs SERVICE --follow` is tied: its `journalctl` reads no standard input, so docker gets a pipe that sind keeps open, without data, until docker ends, and the shell in the node kills `journalctl` when the daemon closes the exec's standard input. A follow of a container log (`docker logs --follow`) runs in the daemon and ends with the CLI
- SIGTERM exits `130`, not `143`, so that callers check one status for "interrupted", as in clusterctl
- SIGHUP, which a terminal or an SSH session that goes away sends, interrupts the command as SIGTERM does and exits `130`, not `129`, so that a `create cluster` whose session drops rolls back instead of dying at once. A sind that started with SIGHUP ignored, as `nohup` starts it, keeps ignoring it: a handler would end the ignoring
- A `--wait` limit that runs out is a failure, not an interrupt: `create cluster`, `create worker` and the power commands that start nodes exit `1`
- The first SIGINT, SIGTERM or SIGHUP cancels the command's context; deferred cleanup (e.g. the rollback of a failed `create cluster`) still runs under `context.WithoutCancel`, bounded at 5 minutes (`cluster.RollbackTimeout`), and a cleanup step that fails is added to the command's error. The bound covers the writes of the mesh DNS, `known_hosts` and `sind-nodes.conf` too, which otherwise ignore the interrupt and the `--wait` deadline, and outside a rollback have a 5-minute bound of their own (`internal/detach`), so that a hung Docker daemon cannot hold them, and the library call that makes them, without end
- The signal handler is removed a second after the first signal (`repeatedSignalTime`), so a later signal gets the default action and ends sind at once, even during a hung cleanup. Until then a signal is ignored: GNU `timeout` signals sind and then its whole process group, and the second signal must not end the cleanup
- A docker command that creates a network, a volume or a container still runs for up to 5 s after the interrupt (`detach.Linger`): a docker CLI killed halfway leaves the daemon to finish alone, maybe after the rollback has looked for what to remove
- `ssh`, `exec`, `enter` and `logs` stop docker with SIGTERM, and kill it 3 s later, as `docker exec -t` has to take the terminal out of raw mode
- A command that changes state (those that report progress: `create`, `delete`, `connect`, `disconnect`, `power`) handles SIGPIPE for the rest of its run (`surviveBrokenPipe`): Ctrl-C ends `tee` in `sind create cluster 2>&1 | tee log` as it interrupts sind, and Go would end sind with SIGPIPE at the first log line of its rollback. A write to the closed pipe then fails, the loggers drop the error, and the rollback runs to its end. A command that only reads keeps the default, so `sind get clusters | head` ends quietly
- On a terminal, the progress display says `interrupting` once the first signal has arrived, and the summary line says the command was `canceled`

### Logging Conventions

Logging uses `pkg/log` with context-based injection. Silent by default. All log lines include millisecond timestamps (`HH:MM:SS.mmm`) for timing analysis.

Logs and progress are separate channels: the logger writes the records `-v` asks for, and a progress display shows the spans the work reports (see Progress Display). Under a display the logger is rebuilt on the display's terminal (`Terminal.Lines`), so every record, from whatever goroutine, is written whole above the display and never into it, in the colours of the real stderr; without one it writes to stderr as before. The logger takes its colours from the colour profile of stderr, which lipgloss reads from the environment, and never asks the terminal for its colours: charmbracelet/log would have termenv query a terminal it writes to, and a pseudo-terminal that answers nothing, as under `script`, `expect` or `docker run -t`, would hold every command for 10 seconds and keep the queries in its output.

| Level | Flag | What to log |
|-------|------|------------|
| Error | — | Always visible; command failures |
| Info | `-v` | Phase transitions: "creating cluster", "nodes ready", "slurm services enabled" |
| Debug | `-vv` | Individual operations: "waiting for node", "starting readiness probes", "enabling slurm service" |
| Trace | `-vvv` | Docker commands, probe retry attempts with error details |

`SIND_VERBOSE=N` logs as N times `-v` does when the command line has no `-v` (`verbosity`, which `applyVerbosity` and the logger of a display read). A value that is no such number is ignored: `PersistentPreRunE` writes one line on stderr (`exec`, which parses its own flags, `-v` among them, writes it once it has), `sind: SIND_VERBOSE is "lots"; it takes a number, such as 2 for -vv; it is ignored`, and the command goes on.

Rules:
- Use `sindlog.From(ctx)` to extract the logger — never `slog.Default()`
- In errgroup goroutines, log with `gctx` not the outer `ctx`
- Log messages use lowercase, present tense: "creating network", not "Created network"
- Include identifying attrs: `"node", shortName`, `"name", netName`, `"service", svcName`
- What a user watches while a command runs is a progress span, not a log line: a display shows spans, and `-v` shows logs
- What a user must know although the command went on, such as a skipped step or a seccomp profile a new worker does not inherit, is a warning, not a log record: `pkg/` reports it with `sindlog.Warn(ctx, msg)` (or `mesh.Manager.Warn`, `state.LockOptions.OnWarning`), which the CLI prints as a `Warning:` line on stderr at every verbosity (`withStderr`); a library caller without that sink gets it at slog's warn level. Level Warn is for operator detail only

### Progress Display

`create cluster`, `create worker`, `delete cluster` (also `--all`), `delete realm`, `delete worker`, `connect container`, `disconnect container` and the `power` commands show their progress on stderr while they run, with the `progress`, `progress/display` and `progress/cliprogress` packages of [go-clikit](https://github.com/GSI-HPC/go-clikit) v0.11.0, as clusterctl does. `withProgress` (`cmd/sind/progress.go`) decorates their `RunE`: the command runs in a progress span of its own, named by its path below the root (`create cluster`), and the code it calls in `pkg/` reports its work under that span as steps, targets, waits and calls (`progress.Start` on the command's context; without a Bus in the context, as for a library caller, every span is a no-op). `ssh`, `enter`, `exec`, `logs`, `mcp`, `get`, `doctor`, `version`, `ui`, `help` and `completion` never show progress.

`--progress MODE`, else `SIND_PROGRESS`, else `auto`, says how stderr shows it:

| Mode | Shows |
|------|-------|
| `auto` | `tty` where stderr is a terminal, `TERM` is not `dumb` and stdout goes into no pipe or socket, whose reader (`less`, `grep`) writes to the same terminal; nothing elsewhere |
| `tty` | The live tree: a few rows at the bottom of the terminal, redrawn as the work goes on, and a line above them for each step once it has finished; the counter's line on a terminal smaller than 40 columns or 8 rows |
| `counter` | One line, redrawn as the work goes on, with how far each counted step under way has got and how long the command has run: `stopping · 9/24 · 8 running · 7 queued · 0:07.3` |
| `plain` | A line for each step that starts or ends, each wait with a limit as it starts, each target that fails, and every ten seconds for each counted step under way, after the time since the command started, with no escape codes off a terminal; it needs no terminal |
| `none` | Nothing |

- `--progress tty` or `counter` where neither can be drawn, as stderr is not a terminal or `TERM` is `dumb`, is a usage error, so that whoever asked learns why nothing shows, and so is a mode `--progress` does not take; `checkProgressFlag` refuses both in `PersistentPreRunE`, before any command acts, also one that shows no progress.
- `SIND_PROGRESS` is set once, in a profile or for a CI job, and inherited by commands that never asked, so it fails no command: `tty` or `counter` where neither can be drawn shows nothing, and a value sind does not take shows nothing and says so in one line on stderr (`sind: SIND_PROGRESS is "plian"; it takes one of auto, tty, counter, plain, none; no progress is shown`). Only a command that shows progress reads it.
- Without a display (`none`, and `auto` where stderr is not a terminal: a pipe, a file, a CI log, sind-action, an MCP tool call), sind makes a progress Bus only for the event log, which a command writes by default (the activity log), and stderr carries byte for byte what it would without progress.
- The tree and the counter draw nothing in their first second: a command done by then leaves nothing on the terminal. A hidden span, such as a docker command (a call named after its subcommand, `docker exec`), is drawn only once it has run for a second. Only steps leave a line, with their targets that failed below it: a hidden step only when it failed or took a second or longer, and no step that ends well within a tenth of a second with nothing drawn below it.
- On success the tree leaves only the lines of its finished steps, the counter nothing and `plain` its lines, and `exit 0` says the rest. A command that failed or was interrupted after a second or longer also gets, under any display, a summary line (`display.Summary`) below the display and above the final error line: `sind: create cluster: failed in 38s: 7 ok, 1 failed, 2 canceled, 1.2 GiB at 32.3 MiB/s`. The Bus, the display, the event log and the summary live inside the decorated `RunE`, which takes them down before it returns, and so before `run` prints the error line: cobra does not run `PersistentPostRunE` for a command that failed.
- Under a display, everything the command writes goes through the display's `Terminal`, which takes the tree or the counter off first: cobra's stderr (`Warning:` lines, help), stdout when it is the same terminal, the context's stderr (`withStderr`: the warnings `pkg/` reports, the realm lock's and the mesh's among them) and the logger (see Logging Conventions). Nothing in `pkg/` writes to a stream itself.
- On a terminal the displays and the summary draw go-clikit's Classic theme: its marks in green, red, amber and blue, `⋅` and `⋯` as separators, and a mark in front of the summary (`sind: ✗ create cluster: failed in 38s: ...`). It draws in 256 colours where `COLORTERM` is set or `TERM` names 256 colours, else in the terminal's own 16, and in its marks alone under `NO_COLOR` (`progressTheme`, through go-clikit's `cliprogress.ThemeFor`). Off a terminal, and on one whose `TERM` is `dumb`, the displays draw plain text, as the lines then go to a log.
- The tree draws ASCII marks, and plain lines join the parts of a path with `>` instead of `›`, unless `LC_ALL`, `LC_CTYPE` or `LANG` names UTF-8 (`cliprogress.UTF8Locale`). It draws its clocks in tenths of a second, `0:41.3` for the command and `4.2s` for a running step, so that every frame differs while anything runs; the summary and the durations of finished steps keep their formats. go-clikit asks the terminal for its size at each frame and draws nothing in the background of a terminal (`cliprogress.TerminalSize`, `cliprogress.InForeground`); sind passes both the stream and decides nothing about them.
- Once the first SIGINT, SIGTERM or SIGHUP has arrived, the command's row says `interrupting`, with how many running targets will stop and how many queued ones will not start, and every span that fails from then on ends canceled (`progressClass`), as a docker command the interrupt killed fails with `signal: killed` alone. Otherwise a usage error is of the class `usage`, `cluster.ErrNotReady` (`--wait`) a `timeout`, and any other failure the target's.
- `create cluster --config -` takes the display off the terminal while it reads stdin, which may be the terminal (`progress.Suspend`). On a terminal it first prints a line that says Ctrl-D ends the input, and the first Ctrl-C ends the read and the command, as an interrupt ends any other step.
- `--progress-log FILE`, else `SIND_PROGRESS_LOG`, appends the command's events to FILE as JSON lines, go-clikit's [event log](https://github.com/GSI-HPC/go-clikit/blob/v0.11.0/doc/event-log.md) version 1 (`progress.NewLog`, with sind's version), with any mode, `none` included, and writes nothing on stderr. `cliprogress` opens it privately: it creates the file with mode `0600` and appends to it (`O_APPEND`), so that the commands of a CI job can share one log, each a `run` of its own, and refuses a file that is not the user's, that others can read or write (`run chmod 600 <path>`), that has other names (`<path> has other names than this one (N hard links)`), or that a link or a named pipe of another user leads to; it writes `/dev/stdout`, `/dev/stderr`, `/dev/fd/N` and `/proc/self/fd/N` through a duplicate of that descriptor. A log on the file the display draws on, such as `/dev/stderr` on the terminal, goes through the display's `Terminal`, so that its lines, written from the log's goroutine, land above the display and never in it. A log the flag names that cannot be used is a usage error before the command acts; one the variable names is a note on stderr, and no log. `--progress-log ""` writes no log even when the variable names one, and `SIND_PROGRESS_LOG=` with an empty value writes none either.
- Without `--progress-log` and `SIND_PROGRESS_LOG` (neither given nor set, even to empty), the command writes the activity log, `$XDG_STATE_HOME/sind/activity.jsonl` (`~/.local/state/sind/activity.jsonl`; `state.ActivityLogPath`), so that a tool that watches the state directory sees every command, whichever way it was started. `withActivityLog` (`cmd/sind/progress.go`) makes the state directory with mode `0700`, through `state.PrepareActivityDir`, and hands `cliprogress` the log as `Options.DefaultLog` with `RotateAt` of 8 MiB. `cliprogress` moves a log larger than that to `activity.jsonl.1` under an `flock` of `activity.jsonl.lock`, so that commands that run at once rotate it once, and opens it with mode `0600`, refusing one that is not the user's, has other names or can be read or written by others, without a note. It changes nothing on stdout or stderr: a log that cannot be prepared or opened is left out, at most with a debug log line, and never fails a command. `TRACEPARENT` and `TRACESTATE` are continued as for any log. A log that cannot be written once the command runs fails nothing and says nothing.
- `TRACEPARENT` and `TRACESTATE` name the W3C trace the event log continues (`progress.ParseTraceContext`). A command that makes a Bus, as it shows progress or writes an event log, takes both out of its environment (`takeTraceContext`, from `cliprogress.Options.Trace`), so docker and the other programs it runs inherit neither: sind sends its spans nowhere else, and a child that ran under one would hang what it traces under a parent no tracing system holds. Without a Bus sind has no spans, and the programs it runs inherit both, so that their spans belong under the caller's.
- The command span, named after the command (`create cluster`), carries in its `node` field what the command works on, for a reader of the event log such as sind ui (`withProgressOn`): the cluster of `create cluster` (its NAME, else `SIND_CLUSTER`, else the name in its `--config` file, else `default`; a config read from stdin, or from a path that is no regular file and so may be read only once, such as the pipe of `<(...)`, names it when the span ends), `create worker` and `delete cluster` (none with `--all`), the clusters of the nodes of `power` and `delete worker`, joined with `,`, and the containers of `connect container` and `disconnect container`. No display draws it.
- `create cluster` reports, under its command span: the hidden step `mesh` (`mesh.Manager.EnsureMesh`), with a target for each part, `network`, `dns`, `volume` and `relay`, announced queued before the first runs, skipped as `exists` or `running` when it had nothing to do, so that a mesh in place leaves nothing, and showing in the row of the DNS container and of the relay the lines and the bytes of the pull of its image, which comes before its `docker create` when the daemon does not have the image or with `--pull`; `pull images`, only when sind pulls, with a target for each image that shows the lines of `docker pull` and its bytes downloaded out of the image's size, as work in bytes from the start, of a size not known until docker writes the bytes of a layer (in items, its layers done, where no terminal can be opened); the hidden step `preflight` beside it (the checks, `createResources`, `resolveInfra`, `detectCVMFS`, `CheckNsdelegate`), with the wait `images` from the start of the pull, its inspection of the images included, to its end, as the steps that run an image wait for it, canceled when the pull failed, and failed when the inspection of the images that comes before any pull did, as no step shows that one; `nodes`, with a target for each node (its short name and role) and under it the node's docker calls, its wait `ready` and its call `setup` (`setupNode`); then `mesh registration`, `slurm` (a target for each managed node with a Slurm daemon, the db node's announced with the others), `accounts` (with `accounts`), `home directories` (with `users`) and `monitoring` (with `monitoring`: the realm's monitoring stack and the sync of Alloy). `create worker` reports `pull images`, `nodes`, `mesh registration` and `slurm` the same way, and on a monitored cluster `monitoring` before `nodes`.
- The wait `ready` (`probe.UntilReady`) is bounded by what is left until the context's deadline, the `--wait` limit, in whole seconds, and its message names the check that fails now, updated when that changes. Plain lines say when it starts, with its bound, and when it fails or is interrupted.
- The `nodes` and `slurm` pools stay fail-fast errgroups with the same errors: a node stopped by a sibling's failure or an interrupt ends canceled with its own error as text (`endSpan`), not failed with `signal: killed`; when a db node fails, the nodes not started end canceled with the step.
- The rollback of a failed `create cluster` or `create worker` is the step `rollback` (`startRollback`, also for the removal of a mesh `EnsureMesh` made in `CreateInRealm`), ended ok or with what it could not undo, which is a failure also after an interrupt (`rollbackFailure` classes it by its own error, not by `progressClass`), as the rollback runs on; the command's error and what it logs are the same as without it. Both remove the node containers that exist, by a listing of the cluster's containers, in parallel, as the step `nodes` below it (`deleteContainers`), after logging the state and last log lines of each that does not run, at most 8 at a time.
- The power commands report the step their pool is named by, and `delete cluster --all` the step `clusters`, with a target for each node or cluster (see Power Control and Cluster Management). With `--wait`, the power commands that start nodes then report the step `readiness` (`cluster.WaitNodes`), with a target for each node and its wait `ready`, and after the targets the wait `ready` for the workers' registration.
- `create cluster` and `create worker` end the step `slurm` with the wait `ready` for the workers' registration (see Readiness Checks), after the targets of the nodes.
- `delete cluster` reports, each step only when it has something to do: `mesh deregistration` (`deregisterClusters`, when other clusters keep the mesh; failures are warnings and the step ends ok), `nodes` (`deleteContainers`, a target for each container named by its node's short name, with its role), `network` (`removeClusterNetwork`: detach, then remove), `volumes` (`deleteVolumes`, a target for each volume), `monitoring` (`forgetMonitoredNodes`, hidden without a cluster) and, with the realm's last cluster, the steps `monitoring stack` and `monitoring volumes`, both hidden, before `mesh` (`cleanupRealm`). `delete worker` reports `slurm` (`removeNodesConf`), then `mesh deregistration`, `nodes` and `monitoring`. The targets of a removal are announced queued before the first runs, and end failed, or canceled when the end of the context stopped them, each by its own outcome. Below a target of `clusters` (`delete cluster --all`) these steps announce no targets: a target counts in every counting step above it, so they would break the counts of the pool (`progresstest.Check`). The same steps run under `rollback` when a create undoes its work.
- `connect container` and `disconnect container` report the step `connecting` or `disconnecting` (`eachExternal`), with a target for each container, named by it and announced queued before the first runs; a container named twice, by name or by ID, gets one target, as the power commands do. The containers are done one after another; one that was on every network of the realm already (`connect`) or on none (`disconnect`) is skipped, as `connected` or `not connected`, and the first failure ends the step, the targets after it canceled with it.
- The wait for the realm lock is the wait `realm lock`, whose message names the holder of the daemon lock; the `Warning:` line stays (see Realm Advisory Locking).
- MCP tool calls draw no progress. They write the activity log like any command, and a call that comes with a progress token gets its progress as MCP progress notifications (see MCP Server).

### Shell Completion

All commands that accept cluster names or node names must set `ValidArgsFunction`:

- **Cluster name commands** → `completeClusterNames`
- **Node name commands** → `completeNodeNames`; `completeNodeName` for a command that takes one node (`get node`), which completes nothing after it, and `completeWorkerNames` for `delete worker`, which removes workers only
- **Commands with DisableFlagParsing** (ssh, exec) → `ValidArgsFunction` with heuristics (best-effort despite cobra limitations)
- **External containers** → `completeContainers`: `connect container` offers the containers outside sind that are not on the mesh yet (`cluster.ConnectableContainers`), `disconnect container` those that are (`cluster.ExternalContainers`), each but the ones already named
- **Commands without arguments** complete nothing: `NewRootCommand` gives every leaf without a `ValidArgsFunction` `cobra.NoFileCompletions` (`noFileCompletions`), where the shell would offer file names
- **Aliases**: cobra completes none, so the `power` group completes `off` once a prefix of it is typed (`completeAliases`)

When adding a `get` subcommand with positional arg completion for a second argument
(like `logs NODE SERVICE`), write a dedicated completion function that switches on `len(args)`. `logs NODE SERVICE` offers the services of the node's role, those `get node` checks (`cluster.NodeServices`).

### New Command Checklist

When introducing a new command:

1. **Structure**: verb-noun ordering, consistent with existing hierarchy
2. **Args**: cluster as optional positional (default "default"), nodes as required positional
3. **Flags**: long-form, kebab-case, minimal short flags
4. **Completion**: add `ValidArgsFunction` for cluster/node args
5. **Output**: table for lists, nothing on success for mutations but their progress display, silence for passthrough
6. **Logging**: info for phases, debug for operations, trace for raw commands
7. **Errors**: wrap with `fmt.Errorf("context: %w", err)`, no error prefixes; a flag value that is not valid returns `cobratree.Usage(err)` or `cobratree.Usagef(...)`, or `invalidFlagValue(...)` when it is not one of the words the flag takes, and an argument that is not valid `argsError(err)` or `argsErrorf(...)`, which ends it with the command's usage line, so that it exits 2 (`Args` checks are wrapped already)
8. **Tests**: unit test with mock executor, integration test in lifecycle test
9. **MCP**: classify the command in `mcpEffects`, or list it in `mcpExcluded` (`cmd/sind/mcp.go`)
10. **Progress**: a command that changes clusters and asks nothing wraps its `RunE` with `withProgress`, and the work it calls reports its steps, targets and waits as progress spans, every target of a counted step announced queued before the first of them runs (see Progress Display)
11. **Docs**: update DESIGN.md CLI Commands section, update docs/content/

## Testing

Development follows Test-Driven Development (TDD) style:

1. Write failing test
2. Implement minimal code to pass
3. Refactor

### Requirements

- High unit test coverage for all packages
- Integration tests for CLI commands and cluster operations
- Tests run in CI for every pull request and every push to `main` and `next`

## CLI Commands

### Cluster Management

```bash
sind create cluster [NAME] [--config FILE] [--data PATH] [--pull] [--monitoring] [--wait DURATION]
sind delete cluster [NAME]
sind delete cluster --all
sind delete realm
sind connect container CONTAINER...
sind disconnect container CONTAINER...
sind get cluster [NAME]
sind get clusters
sind get node NODE
sind get nodes [CLUSTER]
sind get networks
sind get realms
sind get volumes
sind get mesh
sind get coredns-config
sind get monitoring
sind get dns
sind get ssh-config
sind get ssh-private-key
sind get ssh-public-key
sind get ssh-known-hosts
sind get auth-key [CLUSTER] [--type munge|slurm|jwt]
```

All `get` subcommands accept `--output|-o {human,json}`. The default is `SIND_OUTPUT`, else `human` (tabular text); `json` emits a machine-readable document.

NAME/CLUSTER defaults to `SIND_CLUSTER`, else `default`, if omitted, except for `get nodes`, which then lists the nodes of every cluster, whatever `SIND_CLUSTER` names. The NAME of `create cluster` defaults to `SIND_CLUSTER`, else the config's `name`, else `default`: as `SIND_REALM` does, `SIND_CLUSTER` wins over the config, so that the commands that follow act on the cluster that `create cluster` made.

`sind create cluster` reads its configuration from `--config FILE`, or from stdin with `--config -`, where empty input is an error. An empty `--config ""` is a usage error, as is an empty `--data`: an unset variable in `--config "$CFG"` would otherwise create the default cluster, or read a piped stdin. Without `--config` it creates the default cluster (1 controller + 1 worker). Reading a stdin that is not a terminal without `--config -` is deprecated in v0.11.0 and will be removed: until then sind still reads it, but first writes a deprecation `Warning:` to stderr, since it waits for the end of that input, and takes empty input for the default cluster. A wrapper that hands sind a pipe it does not mean as the configuration (e.g. `ssh HOST sind create cluster`, or a `while read` loop) redirects stdin from `/dev/null`.

`--monitoring` collects the cluster's metrics and logs in the realm's monitoring stack (see Monitoring). It is ORed into the config's `monitoring` key before validation: either turns monitoring on, and `--monitoring=false` does not turn off a config's `monitoring: true`. With an unmanaged config it fails like the key does, with exit status 1, as the conflict is with the config file.

`sind create cluster` validates the environment before creating, failing if conflicting resources (containers, networks, volumes with matching names) already exist, or if the nodes would not fit on the realm's mesh or the cluster network, Docker bridge networks of at most 1,023 containers (see Limits under Networking). The conflicts are what the rollback of a failed create would remove, so that a create neither adopts nor removes what it did not make: every container with the cluster's `sind.realm` and `sind.cluster` labels, whatever its name, such as a worker that `sind create worker` added or a helper container, the network, and a volume of each type, also of a type the config does not use when its labels name the cluster or are missing.

`sind delete cluster` is idempotent and robust:
- Deleting a non-existent cluster is not an error
- Handles partial/broken clusters (e.g., failed creation)
- Removes all matching Docker resources regardless of state
- Updates `~/.local/state/sind/<realm>/known_hosts` (or `$XDG_STATE_HOME/sind/<realm>/known_hosts`) to remove deleted nodes
- Order: stops/removes containers → disconnects/removes networks → removes volumes
- Before it removes a network, it disconnects every container still attached, running or stopped (`docker ps -a --filter network=`): the SSH relay, and containers outside sind that were attached with `docker network connect`, such as kind nodes. Those are detached, not removed, as Docker does not remove a network with active endpoints, and a stopped container that still names a removed network fails to start
- The last cluster of a realm takes the mesh with it; its nodes are then not removed from the mesh DNS and `known_hosts` first
- In a realm that keeps its mesh, a delete that reports success, without a warning, leaves nothing of the cluster, also when an earlier delete of it failed or was killed. That delete may have removed the containers, network and volumes but not the nodes' `known_hosts` entries and DNS records, the monitoring targets or the journal directory. The delete removes the nodes from the mesh by the cluster's DNS domain (`<cluster>.<realm>.sind`), not by the names of the containers it finds, the `known_hosts` entries first and the DNS records only once those are gone. On a monitored cluster it removes the journal directory last. For a cluster without node containers (a create that was killed can leave its config or munge helper, which is no node and mounts no journal volume), the DNS records of its domain thus tell that its nodes are still registered, and its journal directory that the stack still has it: the delete looks for both (one `docker cp` of the Corefile from the DNS container, which need not run; a `docker exec` in Alloy, if the realm has a stack) and finishes what it finds. It starts a stopped stack for this, as Alloy cannot look while it is stopped. Without either, it starts nothing and changes nothing. `spec/tla/DeleteRetry.tla` is the model of this rule (`make check-models`)
- It updates the exported SSH configuration (see User SSH Client Integration) also when it fails partway, as `--all` does

`sind delete cluster --all` deletes every cluster of the realm in parallel, then the mesh, the monitoring stack and the exported SSH configuration, as `sind delete realm` does. It finds the clusters by the `sind.cluster` labels of their containers, networks and volumes, and removes the mesh even when no cluster is left, as after a killed create. A cluster that fails to delete does not stop the others: the rest are deleted (and removed from the mesh DNS and `known_hosts`), the mesh stays, and the command exits non-zero with every failure. The nodes of a cluster that failed after it was listed leave the mesh DNS and `known_hosts` too, as a single `delete cluster` takes them out before it removes any. It deletes at most 4 clusters at a time, on go-clikit's `fanout.Map`, which a display shows as the step `clusters` with a target for each. Once the command is interrupted it starts no further cluster, and each one left out fails as one tried then would, `deleting cluster <name>: listing containers: context canceled`. The clusters it listed still leave the mesh DNS and `known_hosts`, as cleanup that ignores the interrupt within its 5-minute bound; the monitoring stack and the exported SSH configuration are not updated, as their docker calls would fail at once, and the next delete brings them up to date. A panic while deleting a cluster becomes that cluster's error, `sind panicked; this is a bug, please report it: ...`, with a line that names the cluster and the stack on stderr, and the other clusters finish: the command exits 1, where the panic used to end sind with Go's report and status 2.

`sind delete realm` deletes everything sind made for the realm: every cluster, the mesh, the monitoring stack and the exported SSH configuration, as `sind delete cluster --all` does, and fails the same way. It takes the realm from `--realm`, `SIND_REALM` or the default, as every command does, and no arguments: `sind delete realm ci-42` is a usage error that points to `sind --realm ci-42 delete realm`. Containers outside sind attached to the realm's networks are detached, not removed.

`sind connect container` and `sind disconnect container` manage external containers, see External Containers.

Example output:

```
$ sind get clusters
NAME     NODES (S/C/D/A/W)  SLURM     STATUS
default  5 (1/1/0/1/2)      26.11.2   running
dev      4 (0/1/1/0/2)      25.11.10  running
```

NODES column shows total count and breakdown: **S**ubmitter / **C**ontroller / **D**b / **A**pi / **W**orker; the JSON output has `submitters`, `controllers`, `dbs`, `apis` and `workers`. SLURM shows `-` when sind does not know the version, as for unmanaged clusters; `sind get cluster` does the same.

```
$ sind get nodes dev
CONTAINER            ROLE        FQDN                      IP          STATUS
sind-dev-controller  controller  controller.dev.sind.sind  172.19.0.2  running
sind-dev-db          db          db.dev.sind.sind          172.19.0.5  running
sind-dev-worker-0    worker      worker-0.dev.sind.sind    172.19.0.3  running
sind-dev-worker-1    worker      worker-1.dev.sind.sind    172.19.0.4  running
```

Without a cluster argument, `sind get nodes` lists every node in the realm and adds a `CLUSTER` column. Rows are sorted by `(cluster, role, natural-name)` so `worker-2` precedes `worker-10`:

```
$ sind get nodes
CONTAINER                CLUSTER  ROLE        FQDN                          IP          STATUS
sind-default-controller  default  controller  controller.default.sind.sind  172.19.0.2  running
sind-default-worker-0    default  worker      worker-0.default.sind.sind    172.19.0.3  running
sind-dev-controller      dev      controller  controller.dev.sind.sind      172.20.0.2  running
sind-dev-worker-2        dev      worker      worker-2.dev.sind.sind        172.20.0.3  running
sind-dev-worker-10       dev      worker      worker-10.dev.sind.sind       172.20.0.4  running
```

### Cluster Diagnostics

`sind get cluster [NAME]` displays detailed health information for a cluster:

```
$ sind get cluster dev
CLUSTER  SLURM     STATUS (R/S/P/T)
dev      25.11.10  running (4/0/0/4)

NETWORKS
NAME          DRIVER  SUBNET         GATEWAY     STATUS
sind-mesh     bridge  172.18.0.0/16  172.18.0.1  ✓
sind-dev-net  bridge  172.19.0.0/16  172.19.0.1  ✓

MESH SERVICES
NAME  CONTAINER  STATUS
dns   sind-dns   ✓
ssh   sind-ssh   ✓

MOUNTS
MOUNT       SOURCE              TYPE      STATUS
/etc/slurm  sind-dev-config     volume    ✓
/etc/munge  sind-dev-munge      volume    ✓
/data       /home/user/project  hostPath  ✓

NODES
NAME            ROLE        IP          STATUS   SLURM  SERVICES
controller.dev  controller  172.19.0.2  running  -      munge ✓ slurmctld ✓ sshd ✓
db.dev          db          172.19.0.5  running  -      mariadb ✓ munge ✓ slurmdbd ✓ sshd ✓
worker-0.dev    worker      172.19.0.3  running  idle   munge ✓ slurmd ✓ sshd ✓
worker-1.dev    worker      172.19.0.4  running  down*  munge ✓ slurmd ✗ sshd ✓
```

`MESH SERVICES` shows ✓ for the realm's DNS container and SSH relay while they run (`dns_ok`, `ssh_ok` in the JSON output); after a host reboot they exist but are stopped (see Host Reboot and Docker Daemon Restart). When the realm has a monitoring stack, `MESH SERVICES` adds a row for each of its four containers, with ✓ while the service is ready (its readiness endpoint, see Monitoring), or while its container runs when Grafana, which runs the checks, does not, and the JSON output adds `grafana_ok`, `prometheus_ok`, `loki_ok` and `alloy_ok` next to `dns_ok` and `ssh_ok`; without a stack the rows and the fields are left out. The JSON output has `"monitoring": true|false` at the top: whether a node of the cluster mounts the realm's journal volume.

```
MESH SERVICES
NAME        CONTAINER        STATUS
dns         sind-dns         ✓
ssh         sind-ssh         ✓
grafana     sind-grafana     ✓
prometheus  sind-prometheus  ✓
loki        sind-loki        ✓
alloy       sind-alloy       ✓

MOUNTS
MOUNT             SOURCE                   TYPE      STATUS
/etc/slurm        sind-dev-config          volume    ✓
/etc/munge        sind-dev-munge           volume    ✓
/data             /home/user/project       hostPath  ✓
/var/log/journal  sind-journal:dev/<node>  volume    ✓
```

A monitored cluster lists the journal mount under `MOUNTS`: the realm's journal volume, and the cluster's directory in it, where each node mounts its own (`subpath` in the JSON output, `dev`). `docker inspect`'s top-level `Mounts` hide a volume's subpath, so sind reads it from the nodes' `HostConfig.Mounts`.

The data row (`/data`, or the configured mount point) shows what Docker mounts there on the nodes, as `docker inspect` reports it: the bind-mounted host directory or the volume. Clusters with a backup controller add `/var/spool/slurmctld`, the state volume `<realm>-<cluster>-state`, to `MOUNTS`. Clusters with `users` add `/home`, the home volume `<realm>-<cluster>-home`, to `MOUNTS`. With `storage.cvmfs`, `MOUNTS` adds `/cvmfs`: source `cvmfs` of type `volume` for the volume plugin, whose status tells whether Docker finds the plugin volume, or source `/cvmfs` of type `hostPath`.

`SLURM` shows what slurmctld says about each managed worker: sinfo's long state, such as `idle`, `allocated`, `drained`, or `down*`, whose `*` means that the node does not answer (`cluster.AddSlurmStates`: one `sinfo --nodes=<workers>` on the controller in control, the primary while it runs, else the backup, within 10 seconds). Other nodes, and workers whose state sind could not read, as while no controller runs or slurmctld does not answer, show `-`. The column is there when the cluster has a managed worker. The JSON output adds `"slurm": {"state": "drained", "reason": "maintenance", "registered": true}` to each managed worker's `health`, where `registered` says whether slurmctld has the registration of the node's slurmd and gets answers from it (the check workers registered, see Readiness Checks), and leaves it out where the column shows `-`. `cluster.GetStatus` leaves the states out, so that a slurmctld that is slow to answer does not hold up the status that sind ui reads every few seconds; sind ui reads sinfo on its own (`cluster.GetSlurmInfo`). The JSON output names the cluster's realm in `realm` (`cluster.Status.Realm`, which `AddSlurmStates` reads).

`SERVICES` lists munge and sshd for every node, plus slurmctld, slurmd, mariadb and slurmdbd on a db node, or slurmrestd on an api node, where sind manages Slurm. Unmanaged nodes (unmanaged workers, db and api nodes, and every node of an unmanaged cluster) list only munge and sshd. With identity `clientIds` no node lists munge, and the submitter lists sackd. The JSON output marks each node with `"managed": true|false`; `sind get node -o json` has the same field.

Clusters with a backup controller add an `HA` column to the `NODES` table: each controller's position (`primary` or `backup`), with `*` on the controller in control. Other nodes show `-`. The JSON output adds `"ha": {"position": "backup", "in_control": true}` to each controller's `health`; `sind get node -o json` adds the same `ha` object. Single-controller clusters show neither, and neither do unmanaged clusters: sind cannot tell which of their controllers is in control.

```
NODES
NAME                   ROLE        HA       IP          STATUS   SLURM  SERVICES
controller.dev         controller  primary  172.19.0.2  running  -      munge ✓ slurmctld ✗ sshd ✓
controller-backup.dev  controller  backup*  172.19.0.3  running  -      munge ✓ slurmctld ✓ sshd ✓
worker-0.dev           worker      -        172.19.0.4  running  idle   munge ✓ slurmd ✓ sshd ✓
```

The `STATUS` of a node, in `sind get cluster`, `sind get node` and `sind get nodes`, and its JSON `status`, map its container's state (`containerStateToState`): `running`, `stopped` (exited, dead or created), `paused`, or `unknown` for another state, such as `restarting`, which the header counts under `S`. The cluster's state in the header and in `sind get clusters` uses the same words, plus `mixed` and `empty`.

`sind get node NODE[.CLUSTER]` shows detailed health for a single node. NODE uses the format `shortName` or `shortName.cluster` (the cluster defaults to `SIND_CLUSTER`, else "default"). Passing a full DNS FQDN (`NODE.CLUSTER.REALM.sind`) is rejected — use the bare short name or the `NODE.CLUSTER` form:

```
$ sind get node controller.dev
CONTAINER            ROLE        FQDN                      IP          STATUS
sind-dev-controller  controller  controller.dev.sind.sind  172.19.0.2  running

SERVICES
NAME       STATUS
munge      ✓
slurmctld  ✓
sshd       ✓
```

A controller of a backup pair gets an `HA` column between `ROLE` and `FQDN` (`primary` or `backup`, with `*` on the controller in control), as in `sind get cluster`. A managed worker gets a `SLURM` column after `STATUS`, and its JSON output a `slurm` object, as in `sind get cluster`:

```
$ sind get node worker-0.dev
CONTAINER          ROLE    FQDN                    IP          STATUS   SLURM
sind-dev-worker-0  worker  worker-0.dev.sind.sind  172.19.0.3  running  idle

SERVICES
NAME    STATUS
munge   ✓
slurmd  ✓
sshd    ✓
```

### Monitoring Stack

`sind get monitoring` shows the realm's monitoring stack (see Monitoring): each service's container, address and state, and the clusters it collects.

```
$ sind get monitoring
SERVICE     CONTAINER        ADDRESS                           TYPE          STATUS
grafana     sind-grafana     http://grafana.sind.sind:3000     web UI        running
prometheus  sind-prometheus  http://prometheus.sind.sind:9090  web UI + API  running
loki        sind-loki        http://loki.sind.sind:3100        API           running
alloy       sind-alloy       http://172.18.0.9:12345           web UI        running

loki serves an API only, no web UI. To see its data, open Grafana and use Explore.

CLUSTERS
NAME     NODES  SLURM
default  3      26.11.2
dev      5      26.11.2
```

`TYPE` says what the port serves: `web UI` (Grafana, Alloy), `web UI + API` (Prometheus) or `API` (Loki). A browser that opens an API-only address gets an error page, so the hint below the table points to Grafana's Explore for the data. The JSON output has it as `interface`. `ADDRESS` is the service's URL by its mesh DNS name, and Alloy's by its address, as Alloy has no DNS name; `-` for a stopped Alloy. sind keeps no record of whether host DNS works, so the JSON output has both the URL and the address. `STATUS` uses words, as the CLI guidelines keep ✓/✗ to `get cluster`, `get node` and `doctor`: the container's state, `not ready` for a running container whose readiness check fails, `unchecked` for a running container while Grafana, which runs the checks, does not, and `missing` for a container that does not exist, also as the JSON `status`. `CLUSTERS` lists the clusters whose nodes mount the realm's journal volume, with the number of those nodes and the Slurm version of the controller. The JSON output adds each cluster's key numbers under `slurm`, as slurmctld reports them to Prometheus: its nodes, those down and those draining (a node can be both), and its running and pending jobs (`cluster.SlurmCounts`). sind reads them with one instant query through Grafana's `curl` (`observability.Manager.Query`), the highest value of each cluster, as only the controller in control answers the scrape; `slurm` is left out while Grafana or Prometheus does not run, the query fails, or Prometheus has no numbers of the cluster yet. A realm without a stack fails with `no monitoring stack in realm "sind"` and exit status 1 (`cluster.ErrNoMonitoring`).

```json
{
  "realm": "sind",
  "services": [
    {"name": "grafana", "container": "sind-grafana", "image": "grafana/grafana:13.4.1", "interface": "web UI",
     "ip": "172.18.255.253", "url": "http://grafana.sind.sind:3000", "status": "running", "ready": true, "checked": true}
  ],
  "clusters": [{"name": "default", "nodes": 3, "slurm_version": "26.11.2",
                "slurm": {"nodes": 1, "nodes_down": 0, "nodes_drain": 0, "jobs_running": 2, "jobs_pending": 5}}]
}
```

### Host Diagnostics

`sind doctor` validates host prerequisites for running sind:

```bash
sind doctor [-o json]                    # check Docker version, mode and host, cgroupv2, inotify, DNS policy
```

Checks the Docker Engine version (from `docker info`) and that of the docker CLI (its `ClientInfo.Version`; a CLI older than 28.0 fails the Docker Engine check, with the detail `docker CLI <version> (requires >= 28.0)`, and so does a CLI before 24.0, whose `ClientInfo` has no version, with `docker CLI before 24.0 (requires >= 28.0)`; an Engine older than 29.5.1 is a `warning`, as `docker cp`, which sind uses to copy files into nodes, can be made to overwrite host files there, CVE-2026-42306, and not a failure, as a distribution can have the fix in an older package), that the daemon is rootful and has no `userns-remap` (`docker info`'s `SecurityOptions`; skipped when Docker is not reachable), where the daemon runs (`doctor.LocateDaemon`; skipped when Docker is not reachable), that Docker runs containers on cgroup v2 (`docker info`'s `CgroupVersion`) and the Docker host mounts cgroup2 at `/sys/fs/cgroup` with `nsdelegate` (a hybrid host, whose cgroup2 is at `/sys/fs/cgroup/unified`, fails), that `fs.inotify.max_user_instances` is at least 1024 (advisory; left out when it cannot be read, or when the daemon runs elsewhere or sind cannot tell where it runs), and that polkit allows host DNS resolution via systemd-resolved (a `warning` without asking polkit when the daemon runs elsewhere, as the mesh bridge is on the daemon's host, or sind cannot tell where it runs). The results go to stdout, one `✓`, `✗` or `!` line per check (`!` marks a `warning`, a check that did not pass but does not fail doctor), then the commands that fix the checks that did not pass, each once. Exits non-zero if any required prerequisite fails, in either output format; the error line names the failed checks as the output prints them (`checks failed: Docker Engine, cgroupv2`) and goes to stderr. When Docker is not reachable, the Docker Engine detail is `not reachable: ` and the first line of docker's error (`doctor.DockerUnreachable`), with a remediation for a missing `docker` CLI, a user outside the docker group and a daemon that is not running. Details are escaped in the human output like the final error line, since they can quote docker.

The `Docker host` check tells whether the daemon runs on the machine sind runs on. It takes the endpoint the docker CLI takes: `DOCKER_HOST`, else the context that `DOCKER_CONTEXT` names, else the current context of the CLI's configuration (`docker context use`), else the default socket; without `DOCKER_HOST`, `docker context inspect` resolves the context, without contacting the daemon (`docker.Client.Endpoint`). The daemon runs elsewhere when that endpoint is not a `unix://` socket (`tcp://`, `ssh://`), when `docker info` reports Docker Desktop (`OperatingSystem` `Docker Desktop` or `Name` `docker-desktop`), whose daemon runs in a VM, or when `docker info`'s `KernelVersion` is not this machine's `/proc/sys/kernel/osrelease`. A container shares its host's kernel, so a CI job in a container that reaches the host's daemon through a mounted socket counts as local, and a socket forwarded from a host with another kernel does not. The check is `ok`, with the endpoint, for a local daemon, and a `warning` that says why, with the way back to a local daemon, for a daemon elsewhere.

A daemon elsewhere is a warning, not a failure. The detection is a heuristic from the client's side: a unix socket can be forwarded from a host that runs the same kernel release, and a `tcp://` endpoint can be this machine's own daemon, so a failure would block setups that work. And the required checks hold for a daemon elsewhere too, as they ask the daemon or read its kernel; what does not hold is what sind does on this machine: `--data` paths, which the daemon resolves on its own host, host DNS and the inotify limit. The trade-off is that doctor passes a setup that sind does not support; the warning says so, and `sind create cluster` and `sind create worker` check `nsdelegate` on the daemon's kernel either way.

For a local daemon, `nsdelegate` comes from this machine's `/proc/mounts`, which shows the same kernel, so doctor needs no image and starts no container. For a daemon elsewhere it is read in a throwaway container of the default node image (`doctor.ProbeCgroupInfo`, as `cluster.CheckNsdelegate` does), the only container doctor starts, and only when the daemon has that image: doctor pulls none. Without the image the check is a `warning`, `nsdelegate not checked`, with the `docker pull` that lets doctor check; a probe that fails fails the check. A daemon elsewhere that is not reachable leaves the check a `warning`, next to the failed Docker Engine check.

sind cannot tell where the daemon runs when `doctor.LocateDaemon` fails, as it does without a `docker` CLI and `DOCKER_HOST`. If Docker is reachable, the Docker host check is a `warning`, `unknown`, with the error. The cgroupv2 check takes the daemon for one elsewhere, the inotify check is left out, and the DNS policy check is a `warning` of its own, `not checked`.

`-o json` prints the checks as a JSON array in clusterctl's check model: each entry has `name` (`Docker Engine`, `Docker daemon`, `Docker host`, `cgroupv2`, `inotify`, `DNS policy`), `status` (`ok`, `failed`, or `warning` for a Docker Engine without the `docker cp` fix, for the advisory Docker host, inotify and DNS policy checks, and for a cgroupv2 check that would read `nsdelegate` in a throwaway container when Docker is not reachable or lacks the default node image, none of which fails doctor: sind-action runs it as a gate on GitHub's runners, whose daemon is local), `detail`, and, for a check that did not pass and has a fix, `remediation` with the commands.

### Node Access

```bash
sind ssh [SSH_OPTIONS] [USER@]NODE [-- COMMAND]  # SSH into a specific node (passthrough)
sind enter [CLUSTER] [--user USER]               # Interactive shell on submitter/controller
sind exec [CLUSTER] [--user USER] -- <cmd>       # Command on submitter/controller
```

NODE uses DNS-style naming (see Node Arguments). CLUSTER defaults to `SIND_CLUSTER`, else `default`.

`USER@` and `--user|-u USER` log in as a cluster user (see Users) instead of root. `sind ssh USER@NODE` is `ssh -l USER`; `enter` and `exec` run as USER in its home directory, `/home/USER`, and `--user root` as root. Without `--user` they run as root, or as the host's user on a cluster that shares a host directory (see Enter and Exec). A USER that is not a valid user name is a usage error.

`sind ssh` passes the SSH options, before or after NODE, and the command after `--` through to the underlying SSH command. Any other argument before the `--` is a usage error. See the SSH section for details.

### Worker Lifecycle

```bash
sind create worker [CLUSTER] [FLAGS]    # add worker nodes
sind delete worker NODES               # remove worker nodes from cluster
```

**create worker flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `--count N` | 1 | Number of nodes to add |
| `--image IMAGE` | the newest worker's image, else the controller's | Container image |
| `--cpus N` | the newest worker's, else 1 | CPU limit per node |
| `--memory SIZE` | the newest worker's, else 512m | Memory limit |
| `--tmp-size SIZE` | the newest worker's, else 256m | /tmp tmpfs size |
| `--unmanaged` | false | Don't start slurmd, don't add to slurm.conf (implied on unmanaged clusters) |
| `--pull` | `SIND_PULL`, else false | Pull the `--image` once before creating containers; needs `--image`, and without one `SIND_PULL` is not read |
| `--wait DURATION` | `SIND_WAIT`, else 5m | How long to wait for the new workers to become ready, counted from when their containers have started; `0` for no limit (see Readiness Checks) |
| `--cap-add CAP` | the newest worker's, else none | Add Linux capability (repeatable; e.g. `SYS_ADMIN`); `--cap-add=` for none |
| `--cap-drop CAP` | the newest worker's, else none | Drop Linux capability (repeatable), besides `MKNOD` and `NET_RAW`; `--cap-drop=` for none |
| `--device PATH` | the newest worker's, else none | Expose host device (repeatable; e.g. `/dev/fuse`); `--device=` for none |
| `--security-opt OPT` | the newest worker's, else none | Security option (repeatable); `--security-opt=` for none |

New workers take the indices after the highest one in the cluster, managed or not (`nextWorkerIndexFromContainers`): with `worker-0` to `worker-5`, `--count 3` adds `worker-6` to `worker-8`. A gap left by a deleted worker is not filled.

New workers take the shape of the cluster's newest worker, the one with the highest index among those managed like the new ones (or among all workers if none is): sind reads its image ID, CPU and memory limits, `/tmp` size, capabilities, devices and security options from `docker inspect`, so a bare `sind create worker` adds nodes like the ones the cluster has, whatever its `defaults` were. Three things are left out because sind decides them for each new worker: the security options every node gets, the dropped `MKNOD` and `NET_RAW` where `capAdd` does not list them, and the `SYS_NICE` capability where sind added it by itself, on a managed worker of a cluster whose `slurm.conf` enables `task/affinity` (unless the worker's `capDrop` lists `SYS_NICE` or `ALL`; see slurm.conf under Generated Configuration). A `SYS_NICE` from `capAdd` or `--cap-add` is inherited elsewhere, e.g. with the default `TaskPlugin=task/cgroup` or from an unmanaged worker; an unmanaged new worker modelled on a managed one keeps that worker's `SYS_NICE` either way, as sind reads `slurm.conf` for managed workers only. A seccomp profile is not inherited either, as docker reports its content rather than its file (pass it again with `--security-opt`); sind says so in a `Warning:` line. `systempaths=unconfined` is not among the security options docker reports, as the docker CLI turns it into empty masked and read-only paths: sind reads it back from those (`MaskedPaths` and `ReadonlyPaths` of `[]`, `docker.HostConfig.SystemPathsUnconfined`). A cluster without workers gets the controller's image and 1 CPU, 512m and 256m. Each flag that is given replaces the inherited value; a repeatable flag replaces the whole inherited list, and given only empty (`--device=`, or `--device ""`) it replaces the list with none. The library tells the two apart by nil: in `cluster.WorkerAddOptions`, a nil `CapAdd`, `CapDrop`, `Devices` or `SecurityOpt` inherits the newest worker's list, and an empty one asks for none. What sind decides for each new worker itself stays either way: its security options, the dropped `MKNOD` and `NET_RAW`, and `SYS_NICE` for `task/affinity`. The cluster-wide settings, the data and CVMFS mounts, the users and the identity mode, come from the controller's labels as `docker inspect` reports them, a map (`docker ps` joins all labels with commas, which cuts a path with a comma short); a `sind.data.hostpath` that is not an absolute path is refused rather than bind-mounted, and so is any of these labels that is not empty and has the value that the controller's image gives it, as it can be the image's (see Container Labels).

Without `--image`, the workers run the newest worker's (or controller's) image by its ID, not by the tag it was created from, which may have moved to another image since; `--pull` therefore needs `--image`. With `--image`, sind pulls the image once when the daemon does not have it, or with `--pull`, then asks the slurmd in it for its version (the image probe, `slurm.ProbeImage` with slurmd, as a worker runs slurmd and needs no slurmctld) and refuses an image without slurmd, or one whose Slurm version is not the cluster's (`sind.slurm.version`), as slurmd must not be newer than slurmctld; unmanaged workers and clusters without a recorded version skip this check. On a monitored cluster the same probe checks the image for monitoring, so the image runs once. There sind also pulls the monitoring stack's images that the daemon does not have, in the same step: an upgrade of the stack removes its containers before it creates them again (see Monitoring), so a pull that fails has to fail the command first.

Before it creates a worker container, sind checks that the Docker host mounts cgroup2 with `nsdelegate`, as `sind create cluster` does (`cluster.CheckNsdelegate`; see Container Startup): a host that has lost it since the cluster was created, as by a reboot after a temporary remount, fails here with the commands that enable it. The check runs the controller's image by its ID, which the daemon has, and runs while sind reads the cluster's configuration and checks an explicit `--image`.

`--count` must be at least 1 and `--cpus` must not be negative; `--image`, `--memory` and `--tmp-size` must not be given empty, which would quietly stand for the default. These, `--pull` without `--image`, and `--cap-add`, `--cap-drop`, `--device`, `--security-opt`, `--memory` and `--tmp-size`, which are checked like the config's `capAdd`, `capDrop`, `devices`, `securityOpt`, `memory` and `tmpSize`, are usage errors that sind reports before it takes the realm lock or creates any container. Once it has found the cluster's controller, and before it starts a stopped mesh or creates a worker, sind refuses workers that would not fit on the realm's mesh or the cluster network (see Limits under Networking), with exit status 1.

`sind create cluster` prints one `Note:` line on stderr for each way in which the config gives the nodes more access to the host than by default (`cluster.HostAccessNotes`): the shared host directory, with the user that jobs write there as, and the `capAdd`, `devices` and `securityOpt` of each entry of `nodes`. `sind create worker` prints one for the `--cap-add`, `--device` and `--security-opt` that it is given, and none for what the new workers inherit. A note is information, not a question: it changes neither the exit status nor stdout. There is none for a directory that has a `Warning:` (see Data Mount), for the read-only `/cvmfs` and for `no-new-privileges`.

With `-v`, `sind create cluster` and `sind create worker` log an info-level `extra privileges` notice for each node that gets extra capabilities, devices or security options, or bind-mounts host directories (the data directory, the host's `/cvmfs`). Its capabilities include the `SYS_NICE` that sind adds to a managed worker for `task/affinity`. It is not a warning: a mutation writes nothing on success but its `Note:` lines and, on a terminal, what its progress display leaves.

Examples:

```bash
sind create worker                           # 1 managed node like the newest worker
sind create worker --count 3                 # 3 managed nodes
sind create worker --count 2 --unmanaged     # 2 unmanaged nodes (slurmd not started)
sind create worker --cpus 2 --memory 1g      # 1 managed node with resource limits
sind create worker dev --count 2             # 2 managed nodes in dev cluster
```

**Managed node workflow:**

By default (without `--unmanaged`), sind:
1. Reads `sind-nodes.conf` from `/etc/slurm` through the controller (fails if the controller does not run or the file is not present)
2. Creates the worker container(s)
3. Adds node definition(s) to `sind-nodes.conf`, replacing a definition of the same name
4. Reconfigures slurmctld (`scontrol reconfigure`)
5. Starts slurmd on the new node(s)

Steps 3 to 5 run while the new workers are registered with the mesh DNS and known_hosts. If any step fails or the command is interrupted after the first container exists, sind removes the new containers and their mesh entries again and writes back the `sind-nodes.conf` it read in step 1 (and reconfigures slurmctld), so a retry starts from a clean state. A rollback step that fails, such as that write or the reconfigure, is added to the error after the original one.

Managed nodes require the sind-generated Slurm configuration (see Generated Configuration). If `sind-nodes.conf` is missing (e.g., user replaced the config), the command fails with an error. Use `--unmanaged` to add nodes without modifying Slurm configuration. On an unmanaged cluster (see Unmanaged Cluster) every new worker is unmanaged, with or without `--unmanaged`. A controller that is stopped or frozen fails the command with an error that says so: start it with `sind power on` or `sind power unfreeze` first.

**delete worker** deletes containers entirely. Works with both managed and unmanaged nodes. For managed nodes, sind first removes them from `sind-nodes.conf` and reconfigures slurmctld; then it removes the workers' mesh DNS and known_hosts entries and deletes the containers. sind needs a running controller for this: with the controller stopped or frozen, deleting a managed worker fails and removes nothing, as the node would otherwise stay in the Slurm configuration without a container. Unmanaged workers need no controller. When none of the managed workers is in `sind-nodes.conf`, sind leaves the file alone and does not reconfigure. When the update fails, e.g. as `scontrol reconfigure` does, sind writes the file back as it was and keeps the containers and their mesh entries, so that the workers stay reachable and running the command again reconfigures slurmctld. On an unmanaged cluster, or one without `sind-nodes.conf`, it never edits the Slurm configuration or runs `scontrol`. A worker that `sind-nodes.conf` of a managed cluster still defines but whose container is gone (left by a `create worker` rollback that could not restore the file, or by a container removed outside sind) is removed from the file and the mesh, with a warning. Any other name without a container fails with `ErrNodeNotFound` before anything changes, and so does one that sind cannot look up in `sind-nodes.conf`, as with a stopped controller: the error then says why.

With workers of several clusters, `delete worker` handles the clusters one after another, as the power commands do, and a cluster that fails does not stop the others: the command returns every failure, joined, and exits non-zero. It then updates the exported SSH configuration (see User SSH Client Integration) for the workers that are gone, also when a cluster failed.

### Power Control

```bash
sind power shutdown NODES               # graceful shutdown (alias: off)
sind power cut NODES                    # hard power off
sind power on NODES [--wait DURATION]   # power on
sind power reboot NODES [--wait DURATION]  # graceful cycle (shutdown + on)
sind power cycle NODES [--wait DURATION]   # hard cycle (cut + on)
sind power freeze NODES                 # simulate unresponsive node
sind power unfreeze NODES [--wait DURATION]  # resume frozen node
```

| Command | Implementation |
|---------|----------------|
| shutdown | `docker stop` (the image's stop signal, `SIGRTMIN+3` for sind-node, then SIGKILL after 10 s) |
| cut | `docker kill` (immediate SIGKILL) |
| on | `docker start`, for the primary of a controller pair with the backup's `slurmctld` stopped (see Backup Controller) |
| reboot | `docker stop`, then as `on` |
| cycle | `docker kill`, then as `on` |
| freeze | `docker pause` (cgroup freezer) |
| unfreeze | `docker unpause` |

A docker verb in place of the power command, such as `sind power stop`, is an unknown command whose error suggests the power command that runs it (`shutdown`); `restart` suggests `reboot`, and `resume` `unfreeze`. Shell completion offers `off` once a prefix of it is typed.

`docker stop` sends the image's `STOPSIGNAL`. The sind-node images set `SIGRTMIN+3`, which makes systemd (PID 1) shut the node down cleanly. A custom image without it gets SIGTERM, which systemd does not treat as a shutdown request, so the node is killed after Docker's 10-second timeout (see Custom Images).

A power command runs its Docker calls for the nodes of a cluster in parallel (at most 8 at a time), and handles the clusters of its nodes one after another; `reboot` and `cycle` take every node of a cluster down before they start any of them. A node that does not run counts as down: `shutdown` and `cut` succeed on it, and `reboot` and `cycle` start it (`docker kill` fails on a container that does not run, so `cut` and `cycle` take that error as success, `docker.IsNotRunning`). A failing node does not stop the others: the command returns every failure, joined, and exits non-zero.

The Docker calls of a cluster's nodes run on go-clikit's `fanout.Map` (`forEachContainer`), which a display shows as a step named by what the calls do, `stopping` (shutdown, reboot), `killing` (cut, cycle), `starting` (on, reboot, cycle), `pausing` (freeze) or `unpausing` (unfreeze), with a target for each node, named as a node argument names it (`worker-0` in the default cluster, `worker-0.dev` in another, so that a command that spans clusters tells their nodes apart, in its rows as in its summary), and with its role. Its `Summarize` (`joinFailures`) words each failure as before, `<verb> <container>: <error>`, joined in the order of the nodes, so that the error text and `errors.Is` stay as they were. Once the command is interrupted it starts no further node, and those left out fail with `context canceled`. A panic in the work for one node fails that node, `sind panicked; this is a bug, please report it: ...`, with a line that names the node and the stack on stderr, above a display (the Bus's panic log, or the writer `cluster.WithPanicLog` puts in the context, the command's stderr), and the other nodes finish: the command exits 1, where the panic used to end sind with Go's report and status 2.

`on`, `reboot` and `cycle` start the realm's mesh DNS and SSH relay first if they are stopped, start the nodes, and then point the started nodes' mesh DNS records at their current cluster network addresses: Docker releases a container's address when it stops and can give it another one on start, for example after `sind create worker` took the address of a node that was powered off. `slurmctld` keeps the address of a node once it has used it, and would send the jobs of a started worker to the node that has its old address, so when managed workers started they also run `scontrol reconfigure` on a controller that ran before, and prepare a failover as `create worker` does (see Backup Controller); a controller that started with the workers resolves them anew. A failed reconfigure is a warning. They warn about nodes created with a mesh DNS address the DNS container no longer has. They add the host key of a started node that the relay's `known_hosts` lacks, as a write of sind v0.8 to v0.12 cut short could leave it, read from the node's `/etc/ssh/ssh_host_ed25519_key.pub`, which needs no running sshd; a key that cannot be read or added is a warning. Last, they start the realm's monitoring stack if it is stopped and wait until it is ready (see Host Reboot and Docker Daemon Restart); a stack that does not get ready fails the command of a monitored cluster, although the nodes are up, and is a warning for a cluster that the stack does not collect. When sind cannot tell whether the cluster is monitored, the failure stays an error. Since they rewrite the realm's Corefile, they take the realm lock.

`on`, `reboot`, `cycle` and `unfreeze` return once Docker has started or resumed the containers. With `--wait DURATION`, else `SIND_WAIT` (`0`: no limit), they then wait, within that limit, for the nodes they started as `sind create cluster` waits for its nodes (`cluster.WaitNodes`): each node's container, systemd, sshd, munge and its Slurm daemon (see Readiness Checks), and then, with one `sinfo` on the controller in control in each round, until slurmctld has the registration of each managed worker among them. The wait is the step `readiness`, whose targets are named as those of the power step (`worker-0.dev` outside the default cluster). A worker that needs to register while no controller runs fails the wait at once. A failed unit, an exited container or a rejected registration ends the wait at once; a limit that runs out fails the command with exit status `1` and an error that wraps `cluster.ErrNotReady` (`nodes of cluster "dev" not ready within 1m0s: …`). Every error of the wait names the cluster, a node by the name of its target (`node worker-0.dev: …`), and a rejected registration with `cluster "dev": …`, so that the errors of several clusters, which the command joins, tell them apart. The wait runs after the power action of each cluster, and not for a cluster whose action failed. slurmctld learns that a worker went away only from failed pings (see below), so after a stop shorter than `SlurmdTimeout` it can still list the worker as registered from before: the wait then passes once the worker's slurmd runs again. The MCP tools of these commands have no default for `--wait`, as for `create` (see MCP Server).

Freeze/unfreeze uses Docker's cgroup freezer to suspend all processes. The container remains "running" but is completely unresponsive, simulating a hung or unreachable node.

slurmctld learns that a frozen, cut or shut down worker is gone only from failed pings, as slurmd does not sign off, and marks it `DOWN` after `SlurmdTimeout`. sind keeps Slurm's default of 300 seconds: unlike `SlurmctldTimeout`, which sind lowers only for a backup controller pair, no feature asks for a shorter one, and a short timeout marks slow but healthy nodes `DOWN` on a loaded host. Failure tests set it in `slurm.main`, e.g. `SlurmdTimeout=30`.

### Logs

```bash
sind logs NODE [--follow|-f] [--tail|-n N]          # container logs (stdout/stderr)
sind logs NODE SERVICE [--follow|-f] [--tail|-n N]  # journalctl for specific service
```

Examples:
```bash
sind logs controller --follow          # tail container logs
sind logs controller slurmctld         # slurmctld journal logs
sind logs worker-0 slurmd --follow    # follow slurmd logs
sind logs db slurmdbd                  # slurmdbd journal logs on the db node
sind logs db mariadb                   # MariaDB's own messages: the image logs them to the journal
sind logs api slurmrestd               # slurmrestd journal logs on the api node
```

### Web UI

```bash
sind ui [--port PORT] [--open] [--monitoring-interval DURATION] [--demo]   # serve the web UI on 127.0.0.1 and print its URL
```

`sind ui` serves the web UI of the realm on `127.0.0.1` and prints its URL, with a token that is new each run. `--port` names the port (default: a free one; one outside 0 to 65535 is a usage error, and a port in use is an error that names the flag), and `--open` also opens the URL in a browser; without it sind ui only prints the URL, which the user opens in the browser they want (the hidden `--no-open`, the old way to keep the browser closed, is still accepted and does nothing). The URL is the only way in: a second `sind ui` of the same user prints the URL of the running one, opens it with `--open`, and exits 0. It runs until Ctrl-C, SIGTERM or SIGHUP, which stops the server, interrupts the commands it started (see Web UI) and exits 0. To use it from another machine, forward the port with `ssh -L`. `--monitoring-interval` is how often it reads the monitoring stacks (default `30s`, from `5s` to `1h`; another value is a usage error); the Monitoring page changes it while sind ui runs. `--demo` serves made-up clusters and plays the commands of the dialogs in memory: it uses no Docker, starts no child process, writes nothing and records no running instance, so it can run next to a real `sind ui`. The hidden `--still` (only with `--demo`, else a usage error) stops the demo's clock at a fixed time and plays nothing, so that its pages are the same on every run; `tools/screenshots` uses it.

### Utilities

```bash
sind version [--json]                  # print version information (sind --version prints the same line)
sind doctor [-o json]                  # check host prerequisites
sind get realms                        # list active realms
sind get auth-key [CLUSTER] [--type T] # output a Slurm authentication key (base64)
sind get ssh-config                    # show SSH config path for Include
sind get mesh                          # show mesh infrastructure info
sind get coredns-config                # output a CoreDNS server block for the realm's zone
sind get dns                           # list mesh DNS records
sind get ssh-private-key               # output SSH private key
sind get ssh-public-key                # output SSH public key
sind get ssh-known-hosts               # output SSH known_hosts
sind help [COMMAND | TOPIC]            # help for a command, or for a word, how-to or action of sind ui
sind help topics                       # list the topics of sind help
```

`sind help TOPIC` prints the text of a topic from `internal/help` (the YAML that sind ui shows too): a word (`sind help realm`), a how-to (`sind help first-cluster`) or an action of sind ui (`sind help create-cluster`). `sind help topics` lists those that name no command, as a name that is a command prints that command's help (`sind help power` that of `sind power`, not the action of sind ui); an unknown name is a usage error, as in the rule above. A topic links to its docs page; in sind ui the link carries `?via=ui`, so that the page shows its steps for the web UI (see `docs/content/contributing/conventions.md`).

`sind version` prints the version and commit; `--json` adds the Go version and platform (`version`, `commit`, `goVersion`, `platform`). For release builds the output is `sind <version> (<commit>)`. For dev builds `git describe --tags --always --dirty` is used as the version, embedding tag distance and commit hash directly: `sind 0.5.0-3-gabc1234-dirty`. A binary built without a version, such as one from `go install github.com/GSI-HPC/sind/cmd/sind@vX.Y.Z` (releases after v0.9.0), reports the module version the Go toolchain recorded (`sind X.Y.Z`, read with `cobratree.ReadBuildInfo`); a plain `go build` from a checkout reports `sind dev` with its commit. The `--json` flag outputs all fields as JSON.

`sind get auth-key` outputs a key that authenticates the cluster's Slurm traffic, encoded as base64, suitable for injection into external management tooling. `--type` names the Slurm authentication plugin whose key it prints: `munge` (the munge key), `slurm` (`slurm.key`, identity `clientIds`) or `jwt` (`jwt_hs256.key`, which signs the REST API tokens of a cluster with a managed api node; see API Node). Without `--type` it prints the key of the cluster's `AuthType`: `slurm.key` with identity `clientIds`, the munge key otherwise. A type the cluster does not use fails with an error that says why, e.g. `cluster "dev" has no JWT key: sind sets up JWT only for a cluster with a managed api node`; any other value is a usage error. `-o json` returns `{"type": "munge"|"slurm"|"jwt", "key": "<base64>"}`. It replaces `sind get munge-key`, which v0.11.0 removed: `sind get auth-key --type munge` prints the same key. The library takes the type as `cluster.GetAuthKey`'s last argument, empty for the `AuthType`'s key.

`sind get ssh-config` outputs the path to the SSH config file for the current realm. Add it as an `Include` in `~/.ssh/config` to enable direct SSH access to nodes. The path is printed before the file exists (the first `sind create cluster` of the realm writes it), with a `Note:` on stderr; `-o json` is `{"path": "...", "exists": true|false}`.

`sind get mesh` shows mesh infrastructure info: network name, DNS container/IP/zone/image, SSH container/volume/image. The DNS IP is the DNS container's address while it runs, which stays the same for the life of a mesh that pins it (see Host Reboot and Docker Daemon Restart). The images are the ones the mesh containers run, which can be older than the ones a new mesh gets. Useful for external consumers that need to connect to sind networks.

`sind get coredns-config` outputs a CoreDNS server block that forwards the realm's zone (`<realm>.sind`) to the mesh DNS server, for a DNS server outside sind such as a kind cluster's CoreDNS:

```
sind.sind:53 {
    errors
    cache 30
    forward . 172.18.255.254
}
```

`-o json` returns `{"zone": ..., "server": ..., "corefile": ...}`. It fails while the DNS container is stopped, which then has no address.

`sind get ssh-private-key`, `sind get ssh-public-key`, and `sind get ssh-known-hosts` dump SSH credentials to stdout. This replaces the need to extract files from Docker volumes. They read the files from the SSH relay with `docker cp`, which works while the relay is stopped, as after a host reboot until a command starts the mesh.

### MCP Server

```bash
sind mcp start                          # MCP server on stdio
sind mcp stream [--host H] [--port P]   # MCP server over HTTP (default 127.0.0.1:8080), bearer token required
sind mcp tools                          # export the tool definitions to mcp-tools.json
sind mcp {claude,vscode,cursor} {enable,disable,list}  # register sind with an editor
```

The MCP server is built with ophis and configured in `cmd/sind/mcp.go`. Each tool runs the sind binary with the command's arguments and flags, in a process group of its own (`mcpExecute`, which a middleware puts in place of ophis's run function, and `execopt.WithProcessGroup`).

The editor commands are sind's own (`cmd/sind/mcpeditor.go`, `internal/mcpconfig`), not ophis's, which rewrite the whole file from the fields they know (dropping the editor's other settings and the other servers' fields) and fail on a JSONC file:

- They edit the editor's configuration in place, as JSON with comments and trailing commas (`github.com/tailscale/hujson`): only the entry of sind's server changes, and the editor's other settings, the other servers, comments and indentation stay. The servers are the members of `mcpServers` (Claude Desktop, Cursor) or `servers` (VS Code). A file that does not exist is created, readable by its owner alone, as an entry's `env` can hold secrets; one that exists keeps its permissions, and a symbolic link is followed to the file it points to, as the system follows it (a relative link behind a linked directory is read against the directory the link is really in). A link that neither the user nor root owns is refused when sind reads the file (`fsutil.ErrUntrusted`), by `list` too, and so before `enable` or `disable` makes a directory or a backup where it leads, as whoever made it would choose the file sind writes; sind writes through the link with `fsutil.WriteAtomic`, which checks the links again. A file that names a server twice, or has the server list twice, is an error that names it, and is left alone: an editor reads the last of them, while sind would change the first. The lines sind adds have the file's line breaks, CRLF or LF. A file that holds only whitespace, or only comments, which sind keeps before the object it adds, is an empty configuration, and a UTF-8 byte order mark at its start, as VS Code's "UTF-8 with BOM" writes it, stays.
- `enable` adds or replaces the entry `--server-name` (default `sind`): `command` is the absolute path of the running sind binary (`os.Executable`), `args` is `["mcp", "start"]` plus `--log-level`, `env` is `--env`, and VS Code and Cursor get `"type": "stdio"`. A replaced entry keeps its `env`, with each variable `--env` or the realm names set to the new value, so a re-run after sind moved keeps the realm the server serves; sind reads an entry field by field, so a field of another type (`"args": ["mcp", 1]`) does not hide the others, and a variable whose value is no string (`"PORT": 8080`) is kept as a string of its JSON text (`"8080"`); it also keeps the members sind does not write (`disabled`, `autoApprove`, `cwd` …) in their place. `type`, `command`, `args` and `url` are sind's: they are written from the flags alone. An editor starts the server with its own environment, so the realm in effect, of the root `--realm` or else an exported `SIND_REALM`, becomes `SIND_REALM` in `env`, as every other command takes the realm; an `--env SIND_REALM` names the realm itself, and one that names another realm than `--realm` is a usage error. The values `enable` writes are checked as the commands that read them check them (`checkMCPEnv`), as a value they refuse would fail every tool call that reads it: `--env SIND_REALM` is a realm name, as `--realm` is, `--env SIND_CLUSTER` a cluster name, `SIND_PULL` a boolean, `SIND_WAIT` a duration that is not negative, `SIND_OUTPUT` `human` or `json`, `SIND_VERBOSE` a number that is not negative, and `--log-level` one that `mcp start` takes; `SIND_PROGRESS` and `SIND_PROGRESS_LOG` are not checked, as `mcp start` sets them for its tools, nor is an empty value, which the tools take as unset (`envvar.Lookup`): `--env SIND_WAIT=` clears a `SIND_WAIT` the entry keeps, and an empty `--env SIND_REALM` names the default realm; an empty `--server-name` (`enable`, `disable`) or `--config-path` (all three) is a usage error too, since an unset variable in `--config-path "$FILE"` would otherwise edit the editor's own file. `disable` removes the entry and fails (exit 1) when there is none. `list` prints a `NAME`/`COMMAND` table (the command and its arguments, or the URL of an HTTP server), without the servers' environment.
- Before it changes a file that exists, `enable` or `disable` copies it to `<file>.<YYYYMMDD-HHMMSS>.bak` next to it (`-1`, `-2` … appended if that exists), so no backup is ever overwritten; `-v` logs its path. An unchanged file is not written and gets no backup, and a write that fails leaves the file as it was and removes the backup. The new file replaces the old one through a temporary file and a rename.
- The default files are `claude_desktop_config.json` in `Claude/` of the user configuration directory (`os.UserConfigDir`: `$XDG_CONFIG_HOME` or `~/.config` on Linux), `Code/User/mcp.json` there for VS Code, and `~/.cursor/mcp.json`; `--workspace` (VS Code, Cursor) selects `.vscode/mcp.json` or `.cursor/mcp.json` in the working directory, and `--config-path` any file.
- VS Code calls the `servers` format of its `mcp.json` deprecated, and forwards the servers in it to Copilot. Copilot's own files, `~/.copilot/mcp-config.json` and a workspace's `.mcp.json`, take `mcpServers` with `"type": "stdio"` and `"tools": ["*"]` in each entry; no editor command writes them.

- The server reports itself as `sind` with the version `sind version` prints.
- `--realm` on `sind mcp start` or `sind mcp stream` applies to every tool call: the server sets `SIND_REALM` for the sind processes it runs, which take the call's flags and the server's environment; on `sind mcp <editor> enable` it is written to the entry's `env`, as is an exported `SIND_REALM`. The `mcp` commands take no arguments: an extra one is a usage error.
- ophis passes no flag for an empty array, so a middleware turns it into `[""]`, which ophis passes as the flag given empty (`--device ""`): for `sind_create_worker`, `"device": []` gives the new workers no devices, as `--device=` does, while leaving the flag out inherits the newest worker's.

- `sind mcp stream` listens on `127.0.0.1` by default; `--host 0.0.0.0` opts in to all interfaces. An empty `--host`, which `net.Listen` reads as all interfaces, is a usage error, so an unset variable in `--host "$HOST"` cannot open the stream to the network; so is a `--port` outside 0 to 65535. On a wildcard address the listen line gives the `localhost` URL a client uses and adds `(all interfaces)`. `--log-level` of `sind mcp start` and `sind mcp stream` takes `debug`, `info`, `warn` or `error` (any case, as ophis reads it); another value is a usage error, where ophis would use `info`. Every request needs `Authorization: Bearer <token>` (go-sdk's `auth.RequireBearerToken`, constant-time comparison), else `401`: loopback keeps out other hosts but not the other users of this one, and every tool runs sind with the Docker access of the user who started the stream. go-sdk's localhost protection stays on: a request on a loopback connection whose `Host` is not a loopback name gets `403`, so a proxy on the same host must set `Host: localhost`. The token is `SIND_MCP_TOKEN` (printable ASCII without spaces, at least 16 characters) or, when that is unset, a new `crypto/rand` token written at every start to `$XDG_STATE_HOME/sind/mcp-token` (`~/.local/state/sind/mcp-token`), mode `0600`, through a temporary file and a rename. The stream holds a `flock(2)` on `mcp-token.lock` while it runs, so a second stream without `SIND_MCP_TOKEN` (for another realm or port) fails, naming the variable, rather than replace the token that the first one requires. The stream prints the listen URL, where the token is (never the token) and a client configuration to stderr. ophis's own stream has no hook for authentication, so `runMCPStream` (`cmd/sind/mcpstream.go`) replaces its run function and keeps its flags: it runs `sind mcp start`'s ophis server on an in-memory transport, lists its tools through an MCP client session, and serves them from a second MCP server whose handlers forward each call through that session, so ophis still builds every tool and runs every call with sind's selectors and middlewares. The HTTP server closes a connection that sends no headers within 10 seconds, or no new request within 2 minutes, and go-sdk closes an MCP session that sends no new request within 30 minutes, so that idle connections, with or without the token, and forgotten sessions do not pile up; neither limit applies while a request runs, so the event stream of a long tool call stays open. Stopped by SIGINT, SIGTERM or SIGHUP, it shuts down and exits 0. `sind mcp start` (stdio) is unchanged and needs no token.
- Every runnable leaf command is a tool, except `enter` and `ssh` (interactive), `ui` (it serves a web UI until interrupted) and `get ssh-private-key` and `get auth-key` (secrets). Command groups, the root among them, are not tools: they only print help. Neither are `help`, `completion` and the `mcp` commands, which ophis leaves out.
- Every tool carries MCP hints from `mcpEffects`: read-only (`readOnlyHint`: `get`, `logs`, `doctor`, `version`), additive (`destructiveHint: false`: `power on`, `power unfreeze`, `connect container`) or destructive (`destructiveHint: true`: `create`, `delete`, `disconnect container`, `exec`, and the other `power` actions). `create cluster` and `create worker` count as destructive because their flags choose the image a node runs as root, capabilities, devices, security options, a config file and a host directory mounted read-write: with `--host-access`, one call can run code with host-root power. A new command has to be classified there; a unit test fails otherwise.
- A tool call cannot open the host to nodes unless the server runs with `--host-access`, or `SIND_MCP_HOST_ACCESS=true` (`cmd/sind/mcphostaccess.go`): an AI client reads what jobs write, and so can be talked into a call, and `exec` makes it root in a node. The server sets `SIND_MCP_HOST_ACCESS` to `true` or `false` for the sind processes of its calls, and these refuse, before any Docker call, a host directory from `--data`, `SIND_DATA` or the config, `capAdd`, `devices` and `securityOpt` of a config or the flags of `create worker`, and `connect container`. The process checks it, not the server, so that the config that is checked is the config that is used. The settings that a new worker takes from the newest worker are no new opening. The editor commands write the variable with `--env`.
- Tools for commands with `-o` (every `get` subcommand and `doctor`) always run with `-o json`, set by an ophis middleware; `-o` is not in their input schema.
- Tool input schemas leave out `-v` (a count flag, which ophis would pass as `--verbose 2`, a stray positional argument), `logs --follow` (it never ends, and a tool returns its output only when the command exits), and `--progress` and `--progress-log` (a tool's output is no terminal, and holds no progress and no events; the events of a call that reports progress go to the activity log). ophis takes a flag's schema `default` from its default value; the flags of `mcpNoDefault`, `logs --tail`, the `--wait` and `--pull` of `create cluster` and `create worker`, and the `--wait` of `power on`, `reboot`, `cycle` and `unfreeze`, have none, since leaving them out means something else than that value (`--tail 0` shows no line, no `--tail` every line; `--wait 0` waits without a limit, and no `--wait` or `--pull` takes `SIND_WAIT` or `SIND_PULL` of the server's environment, which for a power command without `SIND_WAIT` means no wait), which a client that fills in schema defaults would send. The flags of `mcpFlagUsage` get a description without the forms a tool call cannot use: a tool's sind process reads no stdin, so `create cluster`'s `config` describes a file path, without `-` for stdin. `sind mcp start` and `sind mcp tools` change these flags in their own process before ophis builds the tools (`withMCPFlagSchemas`), so the commands' help keeps them. ophis copies a command's usage line into the description of `args`, so a usage line names arguments only (`create cluster [NAME]`), never flags.
- `sind mcp start` and `sind mcp stream` set `SIND_PROGRESS=none` and unset `SIND_PROGRESS_LOG` for the sind processes they run (`asMCPServer`), which inherit the server's environment: a `SIND_PROGRESS=plain` set for the user's shell would add its lines to every tool's output, a `SIND_PROGRESS_LOG` of `/dev/stderr` its events, and one that cannot be opened a note. With the variable unset, a tool call writes the activity log like any command. They also set `SIND_LOG_TIMESTAMPS=false`, which leaves the time stamp off log lines: a tool's stderr reads `ERRO <message>`, as the time a line was written means nothing to the client.
- A tool call whose positional `args` hold a flag (an argument starting with `-`) is refused, because ophis appends the arguments after the flags and they would otherwise bring back `-v`, `--follow` or a `-o` that overrides `-o json`. For `exec` only the arguments before its `--` are checked. The refusal reads as a usage error of the command: `exitCode` 2, `isError: true` and the `ERRO` line in `stderr`. A flag that is not in the tool's input schema fails go-sdk's validation of the call's input before sind sees the call, with an error result that has no `exitCode`.
- A call that comes with a progress token gets the progress of its process as progress notifications (`withToolProgress`, `cmd/sind/mcpprogress.go`). The server hands the process a `TRACEPARENT` of its own and reads the default activity log back every 100 ms with `eventlog.Tail`, leaving out what the log held before and every line of another trace; `eventlog.Forwarder` gives the events of the process to an `mcpprogress.Notifier`, which sends at most one notification every 500 ms, and at once as a step ends. The Notifier is closed, and so sends what is left, before the call answers. `sind mcp stream` forwards the token to the MCP server it runs, under a token of its own, and sends what that server reports back to the stream's client under the client's token, on the event stream that answers the call, as a client need not open one of its own (`toolProgressRelay`). A host with no state directory sends none.
- A cancelled call (`notifications/cancelled`), or of `sind mcp start` a client that closes stdin, ends the call's context, and the server then kills the tool's process group with SIGKILL: the sind process and the `docker exec` or `docker logs` it runs, so the call answers at once. ophis's own run function kills only the sind process, and the docker command would go on, holding the call's output open until it ended. The kill would skip the rollback of a failed `create` and leave partial resources and the realm lock behind, so the tools that change state (`create`, `delete`, `connect`, `disconnect` and `power`) are stopped as an interrupt stops sind (`mcpChangesState`, `execopt.WithStopGrace`): the server sends SIGTERM to the sind process alone, which stops waiting for the realm lock or a pull at once, stops its docker commands, rolls back a create that has begun and exits `130`, and the call answers when it ends. Only if the process has not ended after `cluster.RollbackTimeout` and a minute does the server kill its process group. A call cancelled while it waits for the realm lock thus never makes its change later. Read-only tools and `exec` are killed at once. The command `exec` started in the node runs on until it ends: Docker has no way to signal a process that `docker exec` started, and killing the docker CLI does not stop it. In `sind mcp stream`, a lost HTTP connection does not end a call, as the MCP specification asks of streamable HTTP, where the client can resume the stream: the call runs on until it ends, the client cancels it or the stream stops. A server that stops (SIGINT, SIGTERM or SIGHUP) ends its running calls in the same way (`inProcessGroup`, and in `sind mcp stream` the forwarding handlers): go-sdk ends a call when its client cancels it or closes stdin, but not when the server stops, whose close then waits for the call. The server exits once its calls have ended, which for a tool that changes state can take up to that grace: an exit before would close the pipes of the tool's output, and its next write would end it with SIGPIPE in the middle of its rollback.
- A tool's result holds the command's stdout, stderr and exit status (`exitCode`): a usage error reads `2`, and `sind_exec` returns the status of the command it ran. A call whose command exits non-zero is also marked as an error (`isError: true`). Of a stream longer than 2 MiB, the result holds the first and the last MiB, with a line `[N bytes truncated]` between them (`mcpOutputLimit`, `execopt.WithOutputLimit`): go-sdk sends the output twice, as structured content and as its JSON text, and nothing else bounds the output of `sind_exec` or of `sind_logs` without `tail`, which the schema of `tail` says.

## Web UI

`sind ui` (`cmd/sind/ui.go` for the flags, `internal/ui` for the logic) is a local web UI for sind. Its pages show the realms, clusters and nodes, the networks and the runs of the realm, and it offers the actions that change something (new cluster, add workers, delete, power, drain and resume, connect and disconnect, delete realm). It has no terminal: the Connect tab of a cluster shows the commands to run in a terminal. The Slurm tab of a cluster shows what `sinfo` reports and the Slurm config files that sind wrote; of the actions, only drain and resume change Slurm.

### Architecture

- Pages are server-rendered with `html/template`. [htmx](https://htmx.org/) and Server-Sent Events update them live, one stream per open tab: `localweb/sse` of go-clikit sends every fragment when the stream opens, then each fragment that depends on a topic that changed and whose HTML differs from what the stream sent last; a tab that falls behind loses no topic. A browser opens at most six HTTP/1.1 connections to sind ui, for all its tabs together, and each stream holds one (the Logs tab holds a second), so a seventh stream, and every request after it, would wait. So a tab that is hidden for 10 s lets its streams go and opens them again when it is shown (`LiveSource` in `app.js`, the EventSource that the SSE extension gets), and the Logs tab starts anew with its last lines; a paused Logs tab keeps its lines and opens its stream again only on Follow, as the new stream sends its last lines again. The page of a run that goes on (`data-keep-live`) keeps its stream, so that the tab's title follows the run. The JavaScript and CSS are embedded in the binary, with no build step, and nothing loads from the network. htmx, its SSE extension and idiomorph are the files of go-clikit's `localweb/htmx`, served under `/htmx/`; a newer htmx comes with a newer go-clikit.
- The styles are `web/static/app.css`, with the tokens and the blocks that every page shares, and a file per group of pages in `web/static/css/`. Every colour is a token, with a light and a dark value; text has a contrast of 4.5:1 or more on its background in both themes, and `--deco` is for marks that are not text. The icons of the rail are the symbols of `web/static/icons.svg`, one per entry, named by the key of the entry. Every font size is one of the seven of the type scale, `--t-xs` to `--t-2xl` (11, 12, 13, 14, 16, 20 and 26 px), except the clock of a run (30 px, 24 px below 760 px) and the mark of its outcome (15 px); `.mono` is .92em of the text around it, rounded to whole pixels. Monospace is for what the user types or copies: commands, names of nodes and clusters, addresses, images and IDs; titles, labels and sentences use Inter.
- The shell is `layout.tmpl`, `rail.tmpl` and `app.js`. A skip link is the first stop of Tab. The rail is labelled lists, one per group, and no headings. On a phone, and in a window less than 500 px high, the rail is a bar at the bottom of the screen with the entries that `NavItem.Main` marks (Overview, Clusters, Nodes, Doctor) and More, which opens a sheet with the others and stays open across live updates; More shows the most urgent count of the sheet, a failure before work that goes on. On a touch screen (`pointer: coarse`) every control is at least 44 px high: buttons, chips, the heads that sort, fields, segments, summaries, the node tiles of a cluster and the rows of a dialog, where the label of a checkbox fills its row of 44 px and the box itself is 24 px. Links inside text keep the height of the text. The tab strip of a cluster stays at the top of a phone's screen, and a strip that scrolls sideways shows its current tab. The page scrolls in `.main`, which ends above the strip of the task dock and, on a phone, above the bottom bar, so that neither covers it; its `scroll-padding` keeps a control that takes the focus clear of the tab strip that sticks at the top. `app.js` keeps the height of the strip in `--dock-h`, which the toasts keep above. The theme button is a toggle of the dark theme (`aria-pressed`). A cluster page names its tab in its title.
- When the event stream fails for more than 1.5 s, the banner `#conn` says since when the page is not live, the page dims, and its requests and forms wait. On each failed reconnect it asks for the page with `HEAD`: a 403 means that sind ui started again, so the banner offers to sign in again. `#say`, the polite live region of the page, tells screen readers when the page is live again.
- A live update notes the focus and the sentences of the elements with `data-say` (but not `data-say-state`, which are `run.js`'s) before its morph. A changed sentence goes to `#say`, and a focused control that the morph removed or turned into another one gives the focus to the page's `h1`, so that a key press cannot hit a control the user never chose. A control is known by its tag, `id`, `name`, `href`, `type`, `value`, form and htmx targets and the names of its `data-*` attributes, and only by its text when it has none of these, so that a link whose count or state changes keeps the focus. The morph keeps the `tabindex` of the focused element.
- Reads run in the process. Collectors read Docker labels and `docker` output through `cmdexec.Executor` into immutable snapshots, and a page renders from the snapshot. One `docker events` stream of containers and networks, for the actions that change what a page shows, tells them when to read a realm again. It has no label filter, as the daemon matches labels against the attributes of an event and a network event has only the network's name and type: `collect.parseEvent` finds the realm from a container's label `sind.realm` or Compose project `<realm>-mesh`, and from a network's name (`<realm>-lock`, `<realm>-mesh`, `<realm>-<cluster>-net` of a realm that sind ui knows). So the lock banner follows the realm lock as it is taken and released. A stream opens with every fragment of its page, as the page may predate a change, and then sends a fragment again only when its HTML changes, 30 ms after the first change it gathers. The page morphs a fragment into its element (idiomorph's htmx extension) instead of replacing it, so the elements that stay keep their animations, focus and the open state of their details, and a bar that changes eases to its new size. The rule of the morph is one: `app.js` adds its own (the More sheet, the tabindex of the focus) to the one a page's script set before it, `run.js`'s for the widths of its bars. The summary and the timeline of the run page are no fragments: the fragment `run-summary` carries the run as one block of JSON (`runGantt`: its spans, their times in milliseconds since the run began, the samples of their work, and the usual duration of each step, the median of up to five earlier runs of the same command that ended ok and pulled images as this one does), and `gantt.js` draws both into elements that the page draws once, outside any morph, in one loop of animation frames, which draws a run that ended again only when its data, the shown range, the open steps or the size of the axis change. It computes in the browser what depends on the time it draws at: how long each span has run, which hidden spans to show (the rule of `activity.Reveal`), the scale of the axis, which grows with the clock to a round horizon and eases to it over 0.45 s, the rate of a pull over the last second of its samples, the time left from the usual durations, and a note that names what the run waits for once no event has come for four seconds. So nothing waits for the next event, and no update of the page cuts the motion of the timeline. A step with eight targets or fewer opens when the page sees it run and stays open, a step that failed opens, and a step that the user opened or closed stays as the user left it; a click on a bar zooms the axis to its step, and Whole run or Escape goes back. `gantt.js` places the bars through their style, which the Content-Security-Policy allows a script. A step's row has its bar with the share of its targets done and, for a pull, the bytes per second as a line under the bar, and its result at the end of the row: the count, the duration, the size and the rate of a pull, how long a wait took. A target's row has one bar for each of its phases, its waits hatched and the extraction of an image dotted, and what it waits for. A stream that falls behind the store's notices gets one notice for all topics in their place and renders every fragment.
- Changes run in a child process. An action builds an argv from the form fields, validates it against the current snapshot and shows it in its dialog as the exact command. Running the action rebuilds the argv and refuses to start when it differs from the one the dialog showed. The child is the sind binary that runs sind ui; once an upgrade has replaced its file (another inode at the path of `os.Executable`), a task does not start and its dialog says to restart sind ui, since the new release would run a command that the old one built and checked. The child runs in a process group of its own. As it is sind, it takes the realm lock, rolls back on failure and stops on SIGINT as it does in a terminal. Stop sends SIGINT to that group. The child writes no pipe of sind ui (`execopt.WithOrphanSafe`): its standard output goes to the null device and its standard error to an unlinked temporary file that the task reads when the child ends. On Linux the child gets SIGINT when sind ui dies (`Pdeathsig`), also after the SIGINT of Stop or of the shutdown, and at times twice within a millisecond, as the kernel sends it again each time a dying thread of sind ui hands the child on. So a child of sind ui, which its tracestate marks (`store.UITraceState`), keeps its handler after the first interrupt and ignores the later ones, where sind in a terminal ends at the second; sind ui kills its group after the grace instead. So a sind ui that a second Ctrl-C, SIGKILL or the OOM killer ends leaves children that roll back, instead of children that die of SIGPIPE at their next line of standard error, or of a second SIGINT. When sind ui stops while commands run, it says so on its standard error (`Waiting up to 1m0s for 2 commands to roll back.`), so that the user does not press Ctrl-C again. The child gets the environment of sind ui without the variables of `envvar.CommandLine`, which stand in for its command line, such as `SIND_REALM` and `SIND_CLUSTER`, and with `SIND_PROGRESS=none` (`run.childEnv`), so that it does what its argv says. `SIND_PROGRESS_LOG` is one of these variables, so the child writes the default activity log, which sind ui reads, and moves it aside at 8 MiB as a command in a terminal does.
- The list pages, Clusters and Nodes, read their filters from the query, so that a link or a reload shows the same rows: `q`, a text filter that a row matches when its text holds every word; `state`, a chip (Needs a look, Running, With monitoring or Not running, each with its count, and Creating and Deleting while a command creates or deletes a cluster or a node); and `sort`, a column, with a leading `-` for the reverse order. Sort by state puts the worst first. The default is by name for clusters, and by cluster, then as `get nodes` orders them, for nodes. A chip leaves its rows out; a row that `q` does not match is rendered hidden, so the page script filters as the user types, writes `q` into the address and into the links of the chips, and the column heads, and filters a table again after a live update. The filter field is a form outside the live fragments (`pg-clusters-head`, `-chips`, `-table`), which works without script and never changes while the user types. An unknown chip or column is a 400.
- On a phone (640 px and less), a table of class `cards` shows each row as a card: the name and the state on the first line, the other cells after it with their labels (`data-label`), the buttons last. The heads that sort stay as a row of links.
- The Nodes tab of a cluster has buttons in each row: the first fix of a node that needs a look (`pgNode.RowFix`, the first rung of `pgLadder`: `Restart slurmd…`, `Start…`, `Unfreeze…`, `Resume…`), but not while a command creates or deletes the node, Logs, which opens the Logs tab of the node page on the log that tells the most about it, and Copy ssh, which copies the `sind ssh` command of the node and says so in a toast. The rows of the Slurm tab have the same first fix beside the Logs of a node that needs a look (no Logs for a drained worker whose services run, as its journal does not say why: `pgNode.RowLogs`), and Drain… for a worker that takes jobs (`pgNode.SlurmActions`). Its selection bar sticks at the bottom of the page while the table is in view, above the strip of the task dock and the bar of a phone (`.pg-seldock`, its offset taking back the bottom padding of the page, `--main-pb`). It says how many nodes are selected and their node set, as the CLI takes it (`nodeset.js`, which the node picker of the dialogs shares), and shows only the verbs that fit a selected node: each row carries the ops that fit it (`pgNode.Ops`, from `pgOpOff`, the rule of the Power dialog and of the node menus, and `delete` for a worker), and each verb names its op (`data-pg-fit`). A verb passes the dialog only the nodes that it fits and names them in its label (`Reboot worker-4…`, `Drain 3 workers…`, `Reboot 4 nodes…`), and a line names the nodes that a verb skips (`Drain skips controller, db and worker-5.`). A verb names its nodes as one folded node set in its link (`nodes=worker-[1-30]`), which the dialog expands to at most 32768 names (`action.NodeNames`, `nodefold.Expand`); a dialog that does not open says why in a toast (`The dialog did not open: …`). Start, Reboot, Drain, Resume and Delete are buttons; Shut down, Freeze and Unfreeze wait under More, a menu like those of the node page, which hides while none of them fits. On a phone and a touch screen its buttons are 44 px. The table is one stop of Tab (`data-pg-grid`, a roving `tabindex` that `pg.js` keeps through live updates, and that the marked words of `help.js` leave to it): the arrow keys move between the rows and the controls of a row, Home and End to the first and the last of a row, with Control to the first and the last row, Space ticks the node from any cell of its row, and a moves to the bar; a live region says the count and the node set when the user changes the selection, and Clear gives the focus back to the table.
- The selections of the Clusters list and of a cluster's Nodes tab live in `sessionStorage`, by path, so a reload keeps them; a row that the text filter hides leaves the selection, as an action acts only on rows that the user sees. A delete of clusters that starts clears the selection of the Clusters list, so that its bar does not offer them again while their tasks run.
- Progress comes from the activity log, which `internal/ui/activity` reads with go-clikit's `eventlog` package (`Tail` and `Reducer`) and converts to `store.Run` values. The child writes the go-clikit event log (`--progress-log`, `SIND_PROGRESS_LOG`, or the default `activity.jsonl` in the state directory). sind ui tails the log, every 50 ms while a run goes on and every 250 ms otherwise, and reduces its events to runs, steps, targets and the wait limit, and draws them on the run page and in the task dock. A log that sind ui cannot read, such as one that it may not open, is logged once with its path; the foot of the Commands list names the error (`store.Snapshot.RunsErr`), and a task without a run says `no progress to show`, until a read works again. sind writes each line of the log within 25 ms, and the advances of a step at most four times a second. The reducer also keeps the newest amounts of each span that works in bytes, by the times of their events, and gives the span its rate (`store.Span.Rate`): the bytes it moved over the last 5 s, 0 once its newest amount is older than that at the run's newest event; the task dock shows it after the amount, `38 MB / 101 MB · 14 MB/s`. It keeps the samples of each span that works in a unit too (`store.Span.Samples`), at least 250 ms apart, the newest replaced until it is, and at most 1200, of which it drops every other one when there are more; the run page draws the rate of a pull from them. The run page and the task dock show a hidden step or target, as the terminal's tree does, once it failed or has run for a second (`activity.Reveal`), such as `mesh` while it pulls the relay's image; a hidden call stays hidden. A command started from a terminal shows the same way when it writes that log, which is the default; it is marked as started from a terminal, and sind ui cannot stop it. sind ui hands its children `TRACESTATE=sind=ui` with their `TRACEPARENT`, and the log keeps it on the run's first line, so a run of a sind ui says "from sind ui" also when its task is gone, as after a restart. A run that continues another caller's trace without that tracestate, such as a CI job's or an MCP client's, says "from another program". The page of a cluster has one banner for all the runs that work on it, with how many wait for the realm lock. sind ui follows the rotated copy `activity.jsonl.1` too, as a command that had the log open when another rotated it goes on writing there. A run whose end the log lacks, as its process was killed, ends with the task that started it, with the task's outcome, or, after an hour without an event, at its last event as "no end recorded".
- The task dock (`dock.go`) has two parts, which load the same `dockData` (`dockLoad`): the strip (fragment `tasks`, in `#tasks`, the last row of the grid of the shell, below the main column), and the button of the top bar with the list it opens (fragment `tasks-menu`, in `#cmds`). It takes a command for each task that the user has not cleared and for each run without a task that goes on. The list, Commands, has Running, the one that started last first, and Ended today (Ended when one ended before today), the one that ended last first, at most `dockMax`, with "N more in Activity" for the rest; a command that ended says when and what came of it (`runResult`, the words of the Result column of Activity, else the first line of the error or how it ended). Clear ended (`POST /tasks/clear`) clears every task that has ended, × one (`POST /tasks/{id}/dismiss`); a cleared task stays in the store (`store.Task.Hidden`), for its run page. The button counts what the list shows: the commands that run and those that failed (`1 running | 1 failed`), else those that ended, and its name starts with the same words and adds the other counts (`Commands: 1 running, 1 failed, 2 done`, `Commands: 3 ended: 1 stopped, 2 done`); on a phone it shows the numbers only, beside the jump box, and gives way to the strip. The strip shows the command that started last of those that run, so that a command a dialog started shows at once, but one that works before one that waits for the lock of its realm, else for `dockStripFor` (15 s) the one that ended last (`run.js` takes it off at `data-hide-at`), with its steps, its current step or result, its clock, Stop and Show progress (Details, Show what failed, Open the new cluster for one that ended), and a count of what else the list holds (`1 more running · 2 ended`), which opens the list. On a phone the strip is two lines above the bottom bar, the title without its flags, then the realm, the current step and the clock, with the count of the commands that failed and Show, and the list is a sheet above the bar, whose footer with Clear ended stays in view; the rows that ended leave out their flags. On the desktop the title keeps its width (at most 45 %) and the current step gives way; from 761 to 800 px the step line is gone and the title may take 60 %. `run.js` opens and closes the list (`#cmds.open`, which the live updates leave alone, and `aria-expanded` on each button that opens it): Escape gives the focus back to the button, and a click outside or the focus leaving it closes it. When × or Clear ended takes away the control with the focus, the focus goes to the list, or with no list left to its button or the jump box (`app.js` leaves the focus of `#cmds`, `data-own-focus`, to `run.js`), and the page says what went (`Cleared.`, `Cleared the commands that ended.`). The question of Stop… stays open across live updates (the morph keeps `open` of `details.stopc`) until the button stops another task (`data-stop-task`), and it opens over the selection bar. The page of a run or a task leaves its command out of the strip; the list keeps it. A command's title is the run's title with the flags of the task's command line but `--realm` and `--config`, its realm a chip, and its tip the whole command; the run page and the page of a task name the command the same way.
- Stop (template `run-stop`, from `runStop`) asks in the page, not in a browser dialog: a `<details>` whose question names the command and says what stays (`runStopText`, by the action: a create rolls back what it made, a delete or power keeps what it did, a command that waits for the realm lock has done nothing), with Keep running and Stop it, which posts `/tasks/{id}/cancel`. `run.js` closes it on Keep running, Escape or a click elsewhere.
- A task keeps the form that built its command (`store.Task.Form`, without the CSRF token, the fingerprint and the typed confirmation) and the config it saved. The store keeps the newest 25 tasks that have ended (`store.MaxEndedTasks`) and drops an older one when another ends; its run then shows without them. The run page of a task shows its command with Copy, the config under Config used, and a link back to its cluster, to Clusters once the cluster is gone, or to the mesh (`runBack`). A task that failed or was stopped gets Try again (`POST /tasks/{id}/retry`), which builds the command from the form again and starts it when the command line and the config are the ones that ran, once per task (`actState.retries`: a second Try again, as from a double click or another tab, follows the task that the first started; the form also disables its button while it posts), and shows why a command could not start beside the button; otherwise, and for an action with a typed confirmation, it opens the dialog filled in with the form (`/dialogs/{action}?task=ID`, the page `/clusters/new?task=ID` for New cluster), which is also Edit and try again. The buttons of a run that ended without ok come in the order Back, the dialog, Try again; after nodes of a `create cluster` of a task ran out of the wait, the dialog is the button to press, `Try again with a 10m wait…` (`?task=ID&wait=…`, the next choice of the dialog above the wait the nodes ran out of, or twice it as `wait_other`: `runRetryWait`). A run without a task, from a terminal or after its task went, shows the command that the log names (`runHeadNoTask`, with `--realm` when only one realm has its cluster) under "What the event log names": a power command and `delete worker` with the nodes of its title, a `create worker` with `--count` for the workers it made (`runLogWords`). It says that the log keeps no flags and no config, and has Copy with a note alone, which copies the command below a comment that says so. Once a `create cluster` of it failed or was stopped, `Try bench again…` (`Try again with a 10m wait…` after a timeout) opens the New cluster page with `from=<run>` (`actRetry`): the page is titled `Try bench again`, shows the run in place of the starts, takes the roles and the count of workers from the targets of the step `nodes` when it has any (`HasNodes`), the image from the step `pull images` when it has one target, and the wait from `runRetryWait`, tags Image and Nodes "from the run", says what the log does not keep (CPUs, memory, `/data`, users, Slurm lines) with Start from YAML and Show the failed run, opens Run options with the old wait (`was 5m`) and the reason, sets Pull the image from the image rather than letting it follow a config from YAML, and its button reads Try again (`actPendingOK`), which the footer status and the wait in its totals repeat; `from` travels as a hidden field and the form that a task keeps leaves it out (`actKeptForm`). A `create worker` of it gets `Add a worker again…` or `Add workers again…` (with `count`). It links to its cluster, or to Clusters when no realm has it. The head of the run page names the realm of the run as a chip. A run that waits for the realm lock says so in its head and links the run that holds it, the oldest run of the same realm that goes on, does not wait, and can be the command line that the log of the wait names (`runLockHolder`, `runNamedBy`), as a run from a terminal that was killed never ends in the log; else it names what the log of the wait names.
- The run page opens with the outcome of the run (`runOutcomeOf`, the fragment `run-outcome`, which also follows the topics of the clusters, their nodes and status, and the Doctor report). A `create cluster` that ended ok says that the cluster is ready for jobs, with how long the create took, its nodes and its realm, the checks and the numbered first commands of the cluster's "Ready for jobs" card (`pgReadyOf`), All connect commands and Add workers; a cluster whose checks fail "was created, but it cannot run jobs", and one not probed yet, or an unmanaged one, "was created". The command then folds into one line under it, and Back is the primary button, as it is whenever no Try again is; in the task dock such a task has `Open <cluster>`, which opens the cluster. A run that failed says what did not happen (`bench was not created`, else `<title> failed`), with the nodes that ran out of the wait and what became of the rollback beside it, the errors grouped by text, a sentence for each service that nodes waited for (`runTimeoutSays`: `munge on worker-1 did not start in time. Without munge, the node cannot talk to slurmctld.`), the usual causes of a timeout, the host checks of the last Doctor report that did not pass, Fix the host in Doctor (Check the host in Doctor when none failed) and Copy the error. A run that was stopped says where from (the terminal, sind ui, another program), who stopped it and after how long or that nothing changed while it waited for the lock, what each node did then, in the phase that had started and not ended ok (`runStoppedDoing`: `worker-2 was waiting for systemd at that time.`) and what the rollback removed (`runStoppedUndo`). A canceled run reads as stopped wherever sind ui names its state. The summary counts in the units of the command (`3 of 3 nodes ready`, `5 of 5 steps ok`, `1 timed out`, `1 stopped`) and leaves out a count of none, and a target that goes on says what it does (`waits for munge`, `starts its container`, `runs setup`).
- The title of a run is the name of its command span and its target (`activity.title`); a power command, `create worker` and `delete worker` name their nodes as sind takes them once the log names them (`power reboot worker-[0-1].dev`, `power on worker-0.dev,worker-0.prod`; `activity.NodeNames` gives the short names of create worker and delete worker the cluster of the command, as a power command and the readiness of `--wait` name them), and before that their clusters, of which the run page shows no command (`runLogWords`), and the run keeps the command as the log names it (`store.Run.Command`), by which `runUsual` and the failures of Needs you find the runs of the same command (`runCommandOf`).
- Activity (`run_activity.go`) filters the runs by status (the tabs), by text (`q`, every word in the title, the command line of the task, the run ID or the names of its nodes) and by realm and cluster (`realm`, `cluster`), and every link keeps the other filters. A run of sind ui takes the title, the realm and the cluster of its task; another run takes its cluster from the target of its command span, and its realm when only one realm has a cluster of that name, which also makes it match each realm that has one; a `create cluster` that did not end ok and a `delete cluster` that did take no realm so (`runOutlived`), as that cluster is another one. Chips list the realms (when there is more than one) and the clusters of the runs that pass the status and the text, with their counts. The banner of a cluster with several runs links to Activity with `status=running`, the realm and the cluster. Its Result column says what came of each run (`runResult`): `3 nodes ready for jobs`, `2 nodes rebooted`, `worker-1 timed out · rolled back` (bad), `stopped in container of worker-2 · nothing left` (warn, the phase of `runStoppedNodes` as container, services or setup), and for a run that goes on its line. A time of today reads `today 09:14` (`runWhen`); the lists of what happened to a node keep the second (`runClock`).
- Every page has one live region, `#say`. The list of the dock, the run page and the page of a task mark each command with `data-say-key` (the task, or the run without one), its state and one sentence; `run.js` puts the sentence in the region once (through `app.js`, which tells the sentences of one moment together), when the state of a key changes: started, stopping, done, failed with the first error, or stopped. It keeps the states it has seen for the tab in `sessionStorage`, so the next page announces a command that ended meanwhile, and a page that opens announces only a command that started in the last 10 s. The clocks, the progress lines and the dock are outside any live region. The bar of a run's steps has the `progressbar` role, with the part done as its value and "2 of 4 steps done" as its text.
- Every page counts the nodes that need a look by one rule (`pgNode.Problem`), and says it in the same words (`pgLookText`: `3 nodes need a look`): the container does not run, the last probe of the cluster's status found a service down, or Slurm sends a worker whose container and services run no jobs (`pgNode.SlurmIssue`: a state that `slurm.NodeStateTakesJobs` refuses, such as `drained`, `draining`, `down*` or `fail`). A service that is down, or such a Slurm state, does not count while a run that has not ended names the cluster or a node of it (`pgRunsOn`, such as `create worker dev` or `power reboot worker-1.dev`), as the command may be starting it. A cluster or a node that a run creates or deletes needs no look at all, as it is not up yet, or no longer (`pgWork`, from `pgLifeRuns`): `create cluster` and `delete cluster` own every node of their cluster, `create worker` and `delete worker` the nodes they name as targets. Such a cluster and its nodes say so instead of their faults: the state pill of the cluster says `creating · nodes 1/3`, `deleting · 8 of 11 left` (the phases of the delete that have not ended), or `create queued` while its run waits for the realm lock; a node's pill says where it stands in the run (`ready`, `starting`, `queued`, `failed`, `deleting`), its tile is dashed until it is ready, its services are `starting` or `stopping` rather than down, its Slurm state shows `–` until the run ends, and the Nodes list, the Nodes tab and the Slurm tab show what it does now (`waits for munge · 19s of 5m`, the bound of the wait in its own unit, `pgBound`). The lists of clusters and nodes add the chips Creating and Deleting while a run does that, and Running leaves such a cluster or node out (`pgClusterIn`, `pgNodeIn`). The cluster page shows the run in place of the line about the runs (`pgLife`): its steps, a card for each node it names, Show progress, and Stop the create for a run of sind ui; Add workers and Delete cluster are off, with why, and so are the power buttons and the checkboxes of the nodes and of the cluster in the lists, which offer Stop… for a create of sind ui, else Show progress, instead of Delete. The cluster page and its node pages re-render on a change of the runs (`store.TopicRuns` in `pgClusterTopics`), so that a run that starts or ends shows at once. Ready for jobs waits for the create (each check `○`), and shows the first commands once it has ended ok. The realm rows of the fleet table of the Overview name such clusters (`creating nightly`), and the row of such a cluster says `being created` with how far the create got. The Overview, its fleet table, the lists and the rail use it. The status collector reads the status of every cluster that the store lists, so that the rule counts the same on every page: at start, when the store first lists a cluster, every 30 seconds while a page is open, and a second after an event of the cluster; a cluster whose page is open also every 10 seconds and at once when its page opens. The store drops the status of a cluster that it no longer lists and no page watches. The head of the Overview counts every item of a node as one node that needs a look (`2 nodes need a look · 1 run failed`), and the state pill of a cluster with such nodes adds their count to any state (`running · 2 need a look`, `stopped · 1 needs a look`, `pgCluster.Pill`), so that green means that nothing needs the user. The count has one severity everywhere (`pgLook`, from `pgNode.Sev`): red (`bad`) when a node does not run or a service is down, amber (`warn`) when only Slurm sends a worker no jobs; the realm rows of the fleet table, the rail and the Nodes tab of a cluster (`2 need a look`) use it too. A node page's pill says what is wrong (`pgNode.HeadPill`: `running · takes no jobs`, `running · drained`, `running · slurmctld down`). The Health matrix of a cluster with Slurm has a Slurm column, and a tile of a worker that takes no jobs has an amber ring and is hatched (`pg-nm-slurm`, legend `takes no jobs`), where a service down is a red ring, so that the two differ in more than their colour. The Nodes list adds the reason that Slurm gives (`pgNode.SlurmReason`), and the check of the workers of Ready for jobs lists up to six workers that take no jobs (`pgReadyRows`), each in a row with its first fix (`pgNode.RowFix`), Resume for one that Slurm drained, and its logs (`pgNode.RowLogs`), except for a worker that Slurm drained while its services run; one line names the rest (`and 2 more: ...`). A badge of the rail (`NavCount`) has a count with its unit (`3 need a look`, `1 warning`, `1 failed`, `1 running`), a green dot when all is well, or nothing, and a `Label` that says it in words for screen readers; the bar of a phone shows the number of Nodes without its unit (`NavCount.Unit`). Clusters shows the plain number of clusters. The badges of the Realm group (Clusters, Nodes, Monitoring) count the realm of the scope, or every realm without one (`NavCountFunc` takes the realm), and with more than one realm their label says which (`1 cluster in realm ci`, `5 clusters in all realms`, `every node in all realms runs`). The badges of the Overview group, Overview and Activity, always count every realm, and with more than one realm the label of that group shows `all realms`; a phone, which has no group labels, leaves it out.
- "Needs you", on the Overview (`pg_needs.go`), has a row for each problem, in this order: Docker that does not answer, nodes that need a look (a service down, stopped, not taking jobs in Slurm, paused, unknown), runs that failed in the last 6 hours, host checks that failed or warn, and a realm lock that no command that runs explains (a stale one, as of a command that was killed). A run that waits for the lock does not explain it; the row of the lock names those that wait (`create cluster pr waits for it.`). A row names its kind (`Node`, `Slurm`, `Run`, `Host`, `Docker`, `Lock`), its subject and what is wrong, what that means for the jobs (`Takes no jobs. dev runs jobs on 3 of 4 workers.`, `Jobs run, but sacct does not record them.`), the links that help to find out more, such as the journal of the service that is down, and the action that most likely fixes it in a column of its own: for a node the first rung of its ladder (`pgLadder`: `Restart slurmd…`, `Start…`, `Unfreeze…`, `Resume…`), for a run `Try again…`, which opens the dialog of the command with its form. Work that goes on is no problem: the strip Running now at the end of the panel lists the commands that run in the realm, with their step, how they stand with the realm lock (`holds the lock of realm ci`, `waits for the lock of realm ci`), how long they run and Show progress, and with more than one a link to Activity; a phone shows one compact line for each. Its elapsed times count from the server's clock (`<body data-now>`, which `run.js` corrects the browser's clock by; `window.sindClock.now()` gives it to the timeline of `gantt.js` too; with `data-still` on the body, the clock of a still demo, it stays at `data-now`, so that every page shows the same durations). A failed run leaves the list when the user dismisses it (×, `POST /needs/runs/{id}/dismiss`, which sind ui keeps in memory in `Snapshot.Dismissed`), or when a newer run of the same command in the same realm ends ok (`pgSameRealm`, where a run without a known realm matches any); the rail counts the failures by the same rule (`pgFailures`). A row whose problem went away turns green, `Fixed`, for 30 seconds (`fixedFor`, `data-hide-at`): a failed run that a newer run of its command fixed, and a node that a power command of sind ui that brings nodes back (start, reboot, power-cycle, unfreeze, resume) fixed. Such a task records the nodes it names that needed a look when it started (`store.Task.Fixes`, from `pgFixes`), so only those turn green, once each. The head of the panel counts them, as `4 open · 1 fixed`, and `run.js` recounts it as the green rows hide. The × of a failed run sits in a column of its own before its fix.
- The Overview shows every cluster in one fleet table (`overview_fleet.go`, `pg-overview-cards`), grouped by realm: one `tbody` for each realm that the page shows, headed by a realm row with what the realm holds (`2 clusters · 6 nodes`), its health (the clusters that a command creates or deletes, the count of the nodes that need a look in the class of `pgLook`, `all running`, or `a command runs` for a lock), `mesh needs a look` when sind ui could not read its mesh (`store.Mesh.Err`, which the pill names for screen readers and as a tooltip), a link to Mesh and DNS, and its ⋯ menu; the realm's name links to the Overview of that realm. A row of a cluster says whether it is ready for jobs (`pgFleetReadyOf`, from the checks of Ready for jobs, `pgReadyOf`): `a command runs` while a command works on it and no node needs a look by the one rule (`pgCluster.NeedsLook`), as the command may be starting what is down; else `unmanaged` with `sind does not manage Slurm` for an unmanaged cluster (or `needs a look` when a node of it does, or the check of its files fails), as sind checks no Slurm on it; `not ready` when its controller does not answer, it has no worker (`no worker`), no managed one (`no managed worker`) or no worker takes jobs, `needs a look` while it runs jobs on fewer workers than it has, a check besides the workers fails or a node needs a look (red when `pgLook` says so, a node does not run or a service is down, else amber, so that the row and the count of its realm show one severity), `ready`, and `not checked yet` before the first probe of a cluster that looks fine. Under it is why, as `4 of 6 workers take jobs`, or the title of the check that fails when no node is to blame, as `The controller does not answer` or `The data volume is missing`, whose detail then fills the issues cell (`Docker has no volume sind-c-data, so /data is empty.`). Then its nodes as tiles, what is wrong in words, a line for each node that needs a look with the reason that Slurm gives (`worker-5 drained: memory errors`; three, then `and 2 more`), and the commands that run on it, its Slurm version and monitoring, and its ⋯ menu. While a command creates or deletes the cluster, its row says `being created` with `nodes 1 of 3 ready`, or `being deleted` with `8 of 11 nodes left`, the bar of the command and the node it works on (`worker-0 waits for munge · 19s of 5m`, `pgLifeNow`), and Show progress takes the place of the menu, as the task dock has Stop. The chips All, Needs a look, and Creating or Deleting while a command does that (`pgFleetChips`, `?state=`, a filter of the page only, which the links leave out when it is off) keep those clusters and the realms that have one; Needs a look keeps the rows whose pill says `needs a look` or `not ready` (`pgFleetRow.In`), so it holds every cluster that needs a look by the one rule. The column heads, and the legend of the tiles below the table, show only while a cluster row does; the legend is below the Clusters list too, with the dashed tile while a command creates or deletes a node of it. The width of the panel, not of the window, sets the layout (a container query, so that the rail does not push the actions into a sideways scroll): below 1000px the Slurm column goes, and below 760px the realm rows are headings and each cluster a card: its name, its pill and its menu, why, its tiles and its issues, so that nothing scrolls sideways.
- With the status of each cluster, the status collector reads, at the same time, what Slurm says (`cluster.GetSlurmInfo`), as every page counts a worker that Slurm sends no jobs: `sinfo` on the controller in control (the primary while it runs, else the backup), for each node's state, reason, CPUs, memory and partitions and for the partitions, and `slurm.conf` and `sind-nodes.conf` of the config volume (never `slurmdbd.conf`, which holds a password). It stores each as soon as it has it, so a slurmctld that is slow to answer does not hold up the status, and gives `sinfo` 10 seconds. The reads run in the background, one at a time for each cluster, so such a slurmctld holds up the reads of its own cluster alone, not those of other clusters or pages; a read asked for while one of the same cluster goes on follows it. When the controller does not run or slurmctld does not answer, the store keeps the first line of the error and the config files that could be read (`store.Slurm`), which the pages show. Both are part of the cluster's status topic, and what Slurm says goes with the status.
- The monitoring stacks are read only while a page is open, as every page shows their state in the rail: every `--monitoring-interval`, and at once when the first page opens. The picker on the Monitoring page is a submit button for each of 10s, 30s, 1m and 5m, plus the interval in use when it is none of them (`aria-pressed` on the current one), so that a press saves one interval and the arrow keys of a select do not post each one they pass; the answer says "Saved" in a status that stays on the page (`hx-swap-oob`), and the buttons have ids, so that htmx gives the focus back to the one pressed. A new interval resets the timer and reads at once. It lasts until sind ui stops.
- The Monitoring page shows each monitored cluster's node containers that run and its `cluster.SlurmCounts` from `GetMonitoring` (as Take jobs, the nodes that are neither down nor in drain, as Ready for jobs counts them, which may be too few when a node is both, as the counts do not tell; beside it, those down and those in drain, drained or draining), so the read of a stack includes one Prometheus query. The Open links use the services' names under `.sind`; the page shows each service's address with its port too, and says whether the names resolve by the doctor's `DNS policy` check: passed, failed or warned (Open fails), or absent, as without systemd-resolved (unknown).
- The realm a page shows is in its address, `?realm=`, on the pages that show one realm or all of them (Overview, Clusters, Nodes, Mesh and DNS, Monitoring, Topology, Activity). These pages are routes (`pgRealmRoute`), as a Page cannot see cookies: on a page of the Realm group of the rail, an explicit `?realm=` of a realm that exists, or an empty one for every realm, sets or removes the cookie `sind_realm` (`HttpOnly`, `SameSite=Strict`; `sind_demo_realm` in `sind ui --demo`, which can run beside a real sind ui on another port, as browsers do not keep cookies apart by port; neither name has the port, which is new on each run, so that the pick outlives a restart) when a page of sind ui sent the request (`Sec-Fetch-Site: same-origin`), not a typed address nor a link of another site, and a list page without `?realm=` redirects to the address of the remembered realm, so the address always says what the page shows; the Overview shows every realm without `?realm=`. A remembered realm that Docker no longer has is forgotten. Each of these pages but Activity answers a `?realm=` that Docker has no trace of with the Not found page and the realms of a close name (`pgRealmMiss`); Activity (`pgRealmRoute` with `anyRealm`) shows such a realm, as the event log keeps the runs of a realm that is gone; while Docker is unknown or down, it shows that realm empty, and its live updates keep showing a realm whose last cluster goes. The realm is one scope of the session, `View.Scope` (`pgScopeOf`: the `?realm=` of a page of the Realm group, else the cookie; a remembered realm that Docker no longer has is none), which the event stream carries as `scope=` so that a live update renders the same rail. One switcher picks it: at the head of the Realm group of the rail (`rail-realm`, `railRealmOf`), a `pg-menu` with All realms and one entry for each realm, each with its clusters, its creates and its nodes that need a look (`2 clusters · creating x · 3 need a look`), and a dot of the worst state of the other realms on the closed button; its last entry says which pages show the realm and links to the word realm. A pick goes to the page itself when it is a page of the Realm group (`pgRealmPages`, keyed by the registered page names), to the list of nodes from a node page, and to the list of clusters from any other page (`pgRealmNext`). The links of the Realm group carry `?realm=` of the scope, so that the scope stays when the user moves between them; a cluster or node page does not change it. A phone shows the switcher at the top of the More sheet. The pages of the Realm group (Clusters, Nodes, Mesh and DNS, Monitoring, Topology) say the realm in a plain line (`2 clusters in realm ci.`, `Realm ci.`), and their title names it; the Overview and Activity, which show every realm, take `?realm=` as a filter of that page only: it neither sets the scope nor the cookie, the page says **Only realm R on this page. Show all realms**, the Overview filters its recent runs by it, and the rail says that they span all realms. A hint of a command for the terminal names the realm when it is not the default (`sind --realm ci get clusters`, `pgSind`), has a Copy button (`pg-cli`), and on a list of every realm gives one command for each realm, as `get` lists one realm.
- The Logs tab of the cluster page keeps its node, source, unit, line count, filter and level in the address (`?tab=logs&node=worker-0&source=journal&unit=slurmd&lines=1000&q=job&level=warn`; an empty `unit=` is every unit). `View.LogsTab` reads them, so the page draws the choices of the address and the command of the terminal (`LogsTabView.Command`), and `logs.js` writes them back with `history.replaceState`. The cluster page's fragments take these keys too (`logsTabParams`), so a live update keeps them. A node page has a Logs tab of its own (`/nodes/REALM/CLUSTER/NODE?tab=logs&source=journal&unit=slurmd`, `View.NodeLogsTab`), the same viewer with the node of the page and no node picker, and every Logs link of a node leads there (`pgNode.LogsLink`): to the journal of the service that failed, else of the node's Slurm service while the node runs, else to the container output, which Docker keeps for a stopped container. Its body fragment watches no topic, as a render would end the stream it holds. The stream (`GET /logs/{realm}/{cluster}`) runs `journalctl --follow` as the monitors run `busctl` (`docker.TiedExecArgs`), so that it ends with the stream instead of following the journal, and holding an inotify instance of the host's `fs.inotify.max_user_instances`, until the node stops. It takes `lines=` from `logsLineCounts` (200, 1000, 5000; another value is a bad request), passes it to `docker logs --tail` or `journalctl -n`, and sends those first lines without the rate limit, waiting for the client, so a slow client still gets the whole tail; later lines keep the limit of 1,000 a second. A log with fewer lines ends the tail early: a pause of the input (`logsTailPause`, 500 ms; 5 s for the first line) marks the lines after it as live. The filter input takes at most 256 characters, and `logs.js` leaves out of the address a filter longer than 256 bytes (`maxParamLen`), which the server would refuse. The tab keeps the last 10,000 lines (`logsKeep`). The filter and errors-and-warnings-only (`level=warn`, the lines the tab colours) only hide lines in the page; Copy lines and Download (a `Blob`, `NODE[.CLUSTER]-SOURCE[-UNIT].log`) take the lines shown.
- The node page (`pg_node.go`) is where a node that needs a look is found out and fixed. Its head has the verbs in menus, each verb that does not fit the node now off with why (`It does not run`, `It is frozen: unfreeze it first`, `sinfo does not list it`): Slurm (Drain, Resume, off while the container does not run) for a worker, Power (Start, Reboot, Shut down, Freeze, Unfreeze, and Power-cycle and Cut power under Can lose data) for every node, and ⋯ (Delete worker). A menu is a `<details>` with `role="menu"` items that the arrow keys, Home, End and Escape move through (`pg.js`); the morph keeps it open while the page updates. A node that needs a look gets a card of its problem first (`pgDiag`): what failed, since when, what that means for the jobs, what sind ui read of it, the end of the journal of the failed unit with Copy and a link to the full journal, and the fixes to try in order (`pgLadder`: restart the failed service, after munge when munge is down too, as the Slurm daemons need it, then reboot, or only reboot while sshd is down, as the restart logs in through it; Start; Unfreeze; Resume), each with what it does and the command a terminal runs, the first one the primary button of the page. The cards Services (with Restart… beside a service that is down, and each service's journal), Slurm and Container follow, then Recent changes and the commands of a terminal. The Logs tab shows the card's title and its first fix above the log, and for a node that does not run where its log ends; once the stream of a stopped container ended, Follow and Pause are off and the tab says when it stopped (`data-logs-ended`). A card says since when from what sind ui read, or from the newest change of the container or of Slurm that it saw (`since before sind ui started` for none).
- With the status of a cluster, the status collector reads why each node that needs a look does (`store.Fault`): how the container of a node that does not run stopped (`docker inspect`: its exit code, whether the kernel killed it for want of memory, the error of its last start and when it stopped), and for each service of a running node that is down its `ActiveState`, `Result`, exit status and since when (`systemctl show`) and the last 5 lines of its journal (`journalctl -n 5 -o short-unix`). The store keeps what changed on each node while sind ui ran (`store.Change`, the newest 20 of each node, by the store's clock): its container state, a service that went down or came up, and its Slurm state and reason. Recent changes on the node page merges them with the faults that sind ui read but did not see happen and the commands that named the node (the runs whose command names it, with node sets expanded, and the tasks of sind ui that write no run, such as a restart or a drain), the newest first, at most 10.
- A command of sind ui that may fix a node (`store.Task.Fixes`: a restart of a service, a resume, a start, a reboot, a power-cycle, an unfreeze) that ended ok turns the card of its node green for 30 s (`fixedFor`): what ran and how long, what sind ui checked again in the node's status (the service is active since when, the container runs, the Slurm state takes jobs), and how long nothing changed since, which `run.js` counts on (`data-since`) as it counts down the seconds the card shows (`data-until`); the page hides it at `data-hide-at`. Until the status shows each check hold, as while a service still starts, the card is blue and waits, and each check says what is not so yet; when the node still needs a look then, its red card waits in the page and shows when the blue one hides (`data-show-at`), saying that the problem is still there. When sind ui sees what the command fixed turn good and then bad again within that time (`pgCameBack`: the unit of a restart, the Slurm state of a resume, else the container and its services), the red card says that the fix ended ok and that the problem came back.
- Ready for jobs on the Summary gives each worker that takes no jobs a row of its own, at most 6, with its issue, why in a few words (`pgNode.Cause`: `since 09:41`, `exit code 137, out of memory`, the reason of Slurm), its log and its first fix; a sentence counts the others. It counts only managed workers, as only they are in slurm.conf: a cluster whose workers are all unmanaged says `No managed worker`, and an unmanaged cluster, on which sind checks no Slurm, says `not checked: sind does not manage Slurm` with each Slurm check `–`.
- An error is a page in the layout. A cluster or node page does not say that its cluster is missing while Docker does not answer or sind ui still reads the realm (`pgUnread`): it says that it cannot tell yet, and fills in once it can. The Not found page (404) names the address and offers the closest match first: a Load or route returns a `ui.Miss`, an `ErrNotFound` that says what is missing and lists the links, such as a cluster of the same name in another realm, a cluster, node or realm whose name is a few edits away (`missClosest`), the tab of the cluster page that an unknown `?tab=` most likely means, or the run of a task's ID. An address that no route serves offers what it names below `/clusters/` and `/nodes/`, such as the cluster of `/clusters/sind/dev/` or the node of `/clusters/sind/dev/nodes/controller` (`pgPathLinks`), then the rail page whose path is closest. `/clusters/NAME` opens the cluster when one realm has it, and offers the clusters of realm NAME when NAME is a realm. `/clusters/new` is the New cluster page, so a cluster named `new` opens only at its full address, `/clusters/REALM/new`. A bad request (400) that a browser navigated to (`GET`, `Accept: text/html`, no `HX-Request`) shows its message in the layout too; htmx and scripts get the message as plain text.
- The Clusters list deletes the clusters that the user ticked with one dialog, `delete-clusters` (`?clusters=REALM/NAME`, one value per cluster, at most 32), which lists them and asks to type their number. It lists, counts and posts only the clusters that sind ui sees, and names the others of the link; without any, it points to the Clusters page, where the jump box's Delete clusters goes too. `sind delete cluster` takes one cluster, so the action builds a `Command` of `Parts`, one `sind delete cluster` each, in the order of realm and name; the dialog shows them one per line, and the run starts a task for each and goes back to the list (`back`, only an address of the Clusters page). Tasks of one realm run one after the other, as each waits for the realm lock. One ticked cluster opens the dialog of that cluster instead.
- The Topology page draws each realm as an SVG of `role="group"` whose boxes are links named by their full text; `?view=table` lists the same items and links as a table, the host and the mesh first, then a `tbody` per cluster network. Below its natural width the diagram scrolls inside its panel, which a container query notices to show a line that says so; only then does `more.js` make it a stop of Tab and a region, so that the arrow keys scroll it. On a phone the table shows each row as a card (`more-cards`, as do the tables of the Mesh and DNS and Monitoring pages), with ARIA table roles, as screen readers can lose a table whose parts change their display.
- The Doctor page splits a check's remediation into steps at its blank lines: a paragraph that starts in lower case and does not end with `:` or `.` is a command, which gets its own Copy, and the sentences before it are its text. A line at the top says whether sind can create clusters: no failed check, as a failed one stops create and power on.
- The DNS records of the Mesh and DNS page filter in the browser (`more.js`), which keeps what was typed through a live update, and copy one name or the rows that match, as lines of `/etc/hosts`. The page shows the first 10 records (`moreDNSShown`) and Show all N records the rest, which a live update keeps; the filter looks in all of them.
- An action whose form lacks a value that the command needs, such as an empty container name, no node, no action of Power or no cluster of Add workers picked, returns `action.Missing`: the preview shows it as a hint in place of the command and keeps the button off, as nothing is wrong yet; a run of that form shows it as an error.
- The footer of every dialog stays in view below its body, which scrolls, and shows the status of the preview beside the button (`act-fstatus`): the problems or the warnings as a pill that goes to the first, with the first in words beside it (`actPreview.First`, which the pill names by its field, and `actPreview.FirstWarn`), or the hint of what the form still lacks, which the body then leaves out.
- A dialog is modal. While it is open, the script of the dialogs (`act.js`) makes the rest of the page `inert`, but `#layer`, which also holds the help pane and the jump box, and the live region `#say`. It puts the focus on the first field, or on a touch screen (`pointer: coarse`) on the dialog itself, so that no keyboard covers it, and gives the focus back to the element that opened the dialog when it closes. Esc, Cancel and a click on the dim edge close it. Esc in the help pane over a dialog closes the pane and gives the focus back to the dialog. Back in the browser closes it as Esc does. On a small screen the footer sticks to the bottom of the dialog, and the dialog's `scroll-padding` keeps a field with the focus above it. Enter in a field does not run the command of a dialog with more than one field; Ctrl+Enter, or Cmd+Enter on macOS, runs it in every dialog, or, while it cannot run, goes to the first problem, and the button shows that key where there is a keyboard. Once the user has changed a field, but the typed name of a delete, Esc, Cancel, Back and the dim edge first have the footer ask to keep editing or to discard the changes, a question that names the new cluster, else the cluster or the realm of the dialog; and in a dialog that keeps no draft, the browser asks before the page goes (`beforeunload`), as the jump box, the g keys and links would lose the changes.
- A command that a dialog starts closes the dialog and leaves the page as it was: `/actions/ID/run` answers 204 with the event `act-started` (`HX-Trigger`), which closes the dialog, and the strip of the task dock shows the command. New cluster follows its run instead (`HX-Redirect` to `/tasks/ID`, with `act-started` as `HX-Trigger`), as do a form posted without script, a dialog opened as a page of its own, the New cluster page, and Delete cluster or Delete realm sent from a page of what it removes (`HX-Current-URL` is the cluster page or a node page of it), which would then only say that it is gone. A dialog in the layer has an entry of its own in the history of the tab (`history.pushState`), so that Back closes it, or asks first as Escape does when it has changes; a close by other means takes the entry away. `act.js` follows an `HX-Redirect` of a dialog, and a link in it, with `location.replace`, in the place of that entry or of the page of a dialog opened as a page, and the page of a task opens its run the same way (`data-run-open`, from `run.js`), so that one Back returns to the page the dialog was opened on; a redirect to that page itself, as after a delete of clusters from their list, goes back and loads it again. An entry of a dialog that is no longer open, as after a reload or Forward past a dialog that closed, goes back at once, so that it costs no Back.
- The Power dialog groups its actions: Drain and Resume (Slurm), the container actions (on, shut down, reboot, freeze, unfreeze), and cycle and cut, which can lose data. Opened for an action and nodes that all exist, as from a node page or the selection bar, it is a short confirmation (`actDialog.Short`): its title names the action and the nodes (`Reboot worker-4.dev`, `Reboot 2 workers of dev`), its lead what the action does, the nodes show their issues and Slurm state, and what stays (`Command.Stays`: the other workers that keep running, the controller that still takes jobs) shows above the command; Change nodes opens the picker and moves the actions to its top; until then they wait in a closed section, which names those that fit the nodes. A link whose action fits none of its nodes, such as a stale page, opens the picker instead. Without both, it is the picker: the actions as a segment in groups, quick picks (Need a look, Idle, Drained, All workers), a node set field that follows the ticks and ticks the nodes it names (`act-nodes.js`; `nodeset.js` reads at most 65536 names, and a larger set ticks none), and a table of the nodes with their role, their Slurm state and reason, and their issues. An action that fits none of the ticked nodes is off (`pgOpOff`, as JSON on each row), and the preview writes the line that says why (`actPreview.PowerOffs`: `Start (each runs already)`); every action is off for a node that a command creates or deletes. The picked action that fits none of the ticked nodes is the error of the preview, which keeps the button off (`actPowerMisfit`). Freeze and Unfreeze leave out the ticked nodes in the wrong state, for which `docker pause` and `docker unpause` fail, and a warning names them. The table grows in the body of the dialog, which scrolls, and on a phone shows each node as a card. A node that a command creates or deletes shows that state in place of its Slurm state. Without an action in the link it picks none: the button stays off with Pick an action, and the note of a held lock names the actions that wait for it. The title and the lead follow the form (`actPreview.Head`, swapped out of band). Drain and Resume run `sind exec -u root CLUSTER -- scontrol update NodeName=... State=DRAIN Reason=...` (or `State=RESUME`) for workers only, in the same child process as other actions; Drain needs a reason of one line and at most 200 characters, which `sinfo -R` shows. `exec` writes no event log, so such a task has no run page. Before an action that stops nodes, the dialog warns when they include the controller in control (a backup takes over, or no job starts), the standby controller of a pair (the cluster has no failover), the db node (`sacct` fails) or every running worker of a cluster. Its button names the action and the nodes (`Command.OK`: `Shut down 3 nodes`), also while the form lacks a part, such as the reason of a drain (`actPowerOK`: `Drain worker-0`). The command shows its words whole: a line breaks between them, not inside `worker-4.dev`.
- Restart a service (`restart-service`) runs `sind ssh NODE -- systemctl restart UNIT` for one service that sind checks on one running node (`action.NodeServices`, from the cluster's status), as `sind exec` reaches only the submitter or the controller; it refuses while sshd is down on the node, as `sind ssh` logs in through it, and a frozen node, which Unfreeze brings back. The dialog lists the node's services with their state in the words of the node page (`failed`), warns when the service is active, and, opened without a node (as the jump box does), offers the nodes that run, each with the services that are down on it, and loads again with the one picked. The dock titles the task by what it restarts (`restart slurmd worker-4.dev`).
- A delete dialog lists what goes and what stays (`Command.Goes`, `Command.Stays`): the containers, network, volumes and Slurm state of a cluster go (its volumes by their exact names, as `sind delete cluster` finds them, not the volumes of cluster `dev-gpu` for `dev`), and the mesh with the realm's last cluster; the host directories it mounts and the other clusters stay. Delete realm keeps the host directories of all its clusters, and the containers that sind did not make where the mesh has any; a list says "if any" where sind ui has not read the status or the mesh it needs. Its button names what it deletes (`Command.OK`: `Delete worker-5`, `Delete cluster dev`). The name to type is the worker's when one worker goes, the number of workers when several go, so that typing `dev` does not read as deleting the cluster `dev`, nothing until a worker is picked, else the cluster's or the realm's; it sits in the footer beside the button that it guards. Delete workers picks them in the table of the Power picker, without the role column, and its Goes and Stays name the workers as node sets; sind ui trims it and compares it with its case, and a hint below the field says why the button stays off. Delete realm is also in the ⋯ menu of the realm's row on the Overview. The commands of Delete realm, Delete cluster, Delete clusters and Delete workers, and those of Power cycle and cut, always carry `--realm` (`action.NamedRealmArgv`), the default realm too, so that a copy of one does not change the realm that `SIND_REALM` names in another shell. For the same reason, Delete cluster and Delete clusters name every cluster, and Delete workers the cluster of the workers, the default one too (`sind --realm sind delete cluster default`, `sind --realm sind delete worker worker-0.default`), against `SIND_CLUSTER`; the other commands leave out the default realm and cluster, as the CLI does.
- Delete clusters and Delete realm show what goes as a table (`Command.Losses`, one `action.Loss` per row): a row for each cluster, with its nodes and state, and its realm when the clusters come from several realms, what goes of it, its data and home volumes first in red (`Loss.Data`), then the number of its containers, its network and its other volumes, and what stays (`Loss.Stays`: its host directories, or "if any" while sind ui has not read its status), then a row for each realm that goes with its last clusters (`action.GoneRealms`), with its mesh, DNS server, SSH relay, monitoring stack and exported SSH config, and the containers that sind detaches. What else stays, the other clusters and realms and the images, is one line below the table (`Command.Stays`). The title of Delete clusters names the realms that go (`Delete 3 clusters and realm sind`). A delete that takes a data or home volume, Delete cluster too, sets `Command.Ack`, a sentence that names each such volume; the preview shows it as a box below the command, the field `ack` (`data-act-hold`), and the button stays off, and a run refuses, until it is ticked (`Command.Acked`). The ack is part of the fingerprint, so a data volume that comes between the preview and the run is a command not seen. The Runs block shows each command of a delete of several on a line of its own (`actPreview.CmdLines`), which, when it wraps, goes on indented.
- The rows of clusters of the Clusters list and of the fleet table of the Overview, and the realm rows of the fleet table, keep their verbs in a ⋯ menu (`pgClusterRow.Menu`, `pgRealmRow.Menu`, the `pg-menu` of a node page): Add workers, Power, Logs (a link to the Logs tab of the cluster) and Copy shell command (`sind enter`, which its hint shows and a toast confirms), or Connect a container, and apart, under Can lose data, Delete cluster, whose hint names the data and home volumes whose files go (`pgDataKinds`), or Delete realm, whose hint does so for all its clusters (`pgRealmDeleteHint`). The menu of a table row lies over the page (`placeMenu` in `pg.js`, `.pg-fixed`), below its button or above it where the screen ends, and inside the screen, so that a table box that scrolls sideways keeps its scroll and does not clip it. A cluster that is a card on a phone has its ⋯ button in its head, beside its state.
- Add workers shows the size and the names of the new workers: the CPUs and memory of the newest worker, which sind copies, from `docker inspect` of its container (`action.Context.Worker`, kept for 3 s like the image facts), or sind's defaults for a cluster without workers. Like `sind create worker`, `action.NewestWorker` takes the newest worker managed like the controller, as the cluster's status says, and a limit that the worker has none of shows as sind's default. While a preview is on its way, the footer of a dialog shows Checking….
- Opened without a cluster (`actSpec.PickCluster`), as from the Overview while there are several clusters and from the jump box outside the page of a cluster, Add workers asks for one first: the clusters by realm, the realm of the link first, with their health, their workers and the size that new ones copy, as `sinfo` reports it; one that a command creates or deletes now is off, with why. A pick opens the dialog again for the cluster, with the fields that the user filled in, and the cluster shows as a row with Change, which goes back to the list.
- Add workers sets the memory limits of the new workers and of the nodes that run or are frozen now, in every realm, against the memory of the Docker host (`action.Budget`, from one `docker inspect` of their containers, `action.Context.Sizes`, one by one when one has gone): a bar of the nodes that run now and of the new ones, on which the memory of the host is a mark once they come to more (`Budget.NowW`, `AddW`, `HostX`, an inline SVG, as the pages allow no inline style), with a legend, the number of nodes, and a warning above `action.HostMemoryWarn`. Above all of it, How many has the problem, with the room the host has left (`Budget.Room`), until Add anyway, as Create anyway does for a new cluster; then a warning says that the limits come to more than the host. It warns of a worker with more CPUs than the host, and of each warning of the Doctor that the nodes on the host then cross (`Budget.Crossed`), as the plan of a new cluster does. A note says that the new workers join the partition `slurm.PartitionAll` and that sind reconfigures slurmctld (a note writes such names in backquotes, which the dialog sets in mono: `actPreview.NoteParts`), which running jobs survive, or, for an unmanaged cluster, that sind adds no Slurm to them. The fields How many, CPUs and Memory show their own problems.
- New cluster is a page of its own, `/clusters/new` (`actPages`), not a dialog. A link to `/dialogs/create-cluster` answers with a redirect to the page with the same query (303, or `HX-Redirect` for htmx), so the New cluster buttons, the jump box, Try again and Edit of a run open the page. The form has numbered sections at the left: Start from, Name it, Nodes, Your files and More options (image, size, Slurm, users and run options). The plan stays in view at the right (`position: sticky`); on a phone it follows the form, and its footer sticks to the bottom of the screen with a line of the containers, CPUs and memory, and Show the plan, which scrolls to the plan without an entry in the history. On the desktop the footer is one row that keeps its shape: Draft saved, Cancel and Create, whose label ends in … for a long name (`act-okl`). Start from has a card for each start (`actPresets`: Quick test, With job history, Like a site), with a square for each node, and Copy a cluster, which lists the clusters of every realm and takes their roles and workers, at least one (`start=copy:REALM/NAME`), and then names the cluster at its foot (`CopyFoot`); a card sets the nodes of the form (`data-act-set`) and shows as pressed while the form has its nodes (`actStartOn`), which the previews swap out of band. A row of Nodes leads with what the node is for and names its daemon second (`controller schedules your jobs · slurmctld`); the backup controller, the api node and the other worker groups wait under More nodes, whose summary names those that the form has. The realm is a list of the realms that sind ui sees, each with its clusters, and New realm…, which shows a field; the page opens on the realm of the scope (`View.Scope`), `sind` under All realms, unless the link names one. A realm that sind ui does not see gets a note in the plan that the cluster makes a new realm, so that a typo does not make one unnoticed (`actPreview.RealmNote`). Cancel goes back to the page the user came from, or to Clusters, and the run opens in place of the page (`location.replace`), so that one Back from the run returns there.
- The plan of New cluster shows the status, the problems, the nodes as tiles (at most six, the last `N more`), the bars of This host (memory and CPUs of the nodes that run now and of the new ones against the host, and the node limits of the Doctor: `actPreview.HostBars`, an inline SVG), the warnings, the command under Runs, with a line below it on the config that sind ui saves and the directory it creates, and then a checklist (the name is free in the realm, each image with its Slurm release and Check image, the notes), so that the command stays in view at the height of a laptop. A warning of the Doctor is one paragraph with its fix folded below it. The command has a line for `sind` and its global flags, one for its words and one for each flag (`actPreview.RunLines`), and writes a path below home as `~/` (`Tilde`). Names, paths and commands in the plan and in Your files are cut into words and the parts of paths up to a `/` (`pgText.Pieces`), each an inline block (`.tok`), so that a line breaks between them and never at a hyphen of a name; only a piece longer than the line breaks inside. Copy script, Show YAML and Preview slurm.conf follow it; the lines of `slurm.conf` that the form sets are marked (`actPreview.ConfLines`). An error of the run, such as a command that did not start, heads the plan and leaves the rest in place. A warning of the Doctor that holds from a number of nodes on the host (`action.Budget.Limits`, `action.HostWarn`; now the inotify limit, from `doctor.InotifyNodes`) shows once the nodes on the host reach that number (`Budget.Crossed`), with what the Doctor says and its fix under Show fix, whose commands keep their lines and scroll sideways.
- Your files says where the files of the jobs are (`pgFiles`, `actFilesOf`): the host directory or the Docker volume of the data storage beside its path in every node, a sentence on what that means, and a command that puts a job script there from this host: `cp job.sh DIR/` for a host directory, `docker cp job.sh CONTAINER:/data/` for a volume, through the submitter or else the controller (`pgFilesNode`). Change… opens the fields of the data storage and CVMFS; with a Docker volume, the directory and Create the directory give way to a line about the volume. The Connect tab of a cluster shows the same card from the data mount of its status (`pgDataMount`), once sind ui has probed the cluster.
- `action.Build` reports a wrong field as a `Problem`, not an error, and builds the plan with that field's default, so the plan never goes blank; a command with problems does not run. Add workers does the same for How many, CPUs and Memory, so its command stays in view. A memory field takes a size as people write it, such as `2 GB` or `512 MiB`, which the command and the config write as `2g` or `512m` (`action.memorySize`), and its messages say what to write (`write a size such as 2g or 512m`). Only no config directory is an error. The realm is a field of New cluster (`actSpec.RealmField`), filled in with the realm of the link; the dialogs keep it hidden. Connect names its realm in its title and, with more than one realm, has a button for each (`actDialog.RealmChoices`), which opens the dialog again for that realm with the container picked so far. A dialog with `actSpec.Fields` shows an error of `Build` that starts with one of them, such as `realm: …`, at that field (`actPreview.ProblemOf`, `ErrAtField`) instead of in the preview; Connect warns of a realm that the snapshot does not have, as `cluster.Connect` needs the mesh of a realm with a cluster. The plan checks the config with `config.ValidateAll`, which returns every error that `Validate` would find, in the order of its checks, where `Validate` returns only the first.
- Connect picks its container from a list (`pgOutsides`): the containers that sind did not make and that are not on the mesh of the realm yet, from `cluster.Connectable` (`docker ps -a`, without sind's containers of any realm, by the test of Connect), which the Sind collector reads with the mesh (`store.Mesh.Connectable`, each with its image, state, Docker status and networks), those that run first, with their image and state, and a chip with the realms whose mesh they are on already. Another name… (`other`) takes a name that the list lacks. `action.Build` refuses a container of sind (`action.SindContainer`: a node, the DNS or SSH container of a mesh, or a container of a monitoring stack, which the list leaves out too), as one typed under Another name…, and warns of one on the mesh already, one that does not run and one that sind ui does not see; for a container that is not on the mesh and that sind ui sees, or all while it could not read the mesh, its note says what the container then reaches (`the network of dev. It can then reach controller.dev.sind.sind and the other 2 nodes`; it counts the DNS records of nodes, not the monitoring stack's `grafana.<realm>.sind` and the like), and the button names it (`Connect kind-control-plane`). While no container outside sind is on the mesh, Other containers on the Mesh and DNS page lists these candidates, each with Connect….
- The head of the plan of New cluster shows the status of the preview: Ready, with the number of warnings (`Ready · 2 warnings`), or Not ready with the number of problems. On a phone, the footer shows it as a button (`act-pstatus`): the number of problems and the field of the first, which opens the section of that field and gives it the focus, or without a field shows the list of problems in the plan, or Ready with the warnings, which goes to the first. Above it are the containers, CPUs and memory that the nodes use together (`Command.Containers`, `CPUs`, `MemoryMB`, `actPreview.Totals`), with the memory of the Docker host. A hidden live region says the first problem, or Ready, when the number of problems or the field of the first changes, not at each key.
- The New cluster page keeps a draft of its fields in the browser's `localStorage` (`sind-ui-draft-create-cluster`) until its command starts or the user discards it. When it opens again, the script posts the draft with the link (`POST /clusters/new`, the form encoded as the field `draft`). The server fills the fields in with it, without the defaults, when the draft names the realm of the link and the link fills in nothing else (`actDraftOf`); the page then says that it shows the draft and offers Start over, which asks in place of that line.
- The New cluster page writes the data storage into the config (`storage.dataStorage`), not as `--data`, so the saved file alone makes the same cluster again. It starts with a volume, as `sind create cluster` does. The plan warns when the host directory is the home directory or `/`, which every node then mounts read-write. A host directory that does not exist is created by sind ui before the command runs (`Command.Dirs`, part of the fingerprint), as Docker's bind mount needs it; it stays if the create fails. The preview looks for it with `os.Stat`.
- On the New cluster page, `--pull` follows the image (`action.PullByDefault`) while the hidden field `pull_auto` is there: on for an image of a registry with a tag that can move (none, `latest`, or a major or major.minor version), off for a fixed tag, a digest or an image without a registry. Ticking or clearing the box removes the field. Copy gives `Command.Script`, a script that writes the config through a quoted here-document (`SIND_CONFIG_<hash>`), creates the directories and runs the command with `--realm` and the name of the cluster, as `SIND_REALM` and `SIND_CLUSTER` in the shell would else take the place of the config's. Like the command, it leaves out a `--wait` of `DefaultWait` and a `--pull` that is off, so `SIND_WAIT` and `SIND_PULL` of the shell apply to it.
- The New cluster page posts the node defaults as `size` (`s`, `m`, `l` from `action.Sizes`, or `x` with `cpus`, `memory` and `tmp`), and the fields of each node as `KEY-ATTR`, KEY a role or a worker group: `db-cpus`, `w0-count`. The worker groups are the values of `wg`, in order, named `workers` or, with more than one, `workers 1`, `workers 2` (`action.GroupLabel`, also in the names of their size, −, + and remove buttons; the script renumbers them as groups come and go); the script of the dialog makes the key of a new group (`w` and six letters or digits), and only keys of that form get ids in the page. A form has at most 16 worker groups, 1024 workers in a group and 1024 CPUs in a node, so that a preview never builds a huge plan; sind has no such limit.
- The users, groups and accounts of the New cluster page are rows too (`action.UserRows`, `GroupRows`, `AccountRows`): the keys are the values of `ur`, `gr` and `ar` (`u`, `g` or `a` and up to eight letters or digits, never a node role such as `api`), the fields `KEY-name`, `KEY-uid` and so on, and the limits of an account the pairs of `KEY-lk` and `KEY-lv`. A row without a name is left out. The dialog checks names and IDs at their fields; what needs the whole config, such as a group that no row declares, comes from `config.ValidateAll`, whose errors `action.configProblem` puts at the field of the row that causes them, in the words of the form, where it knows the error. The problems of the name say what to change, with a name that would do (`action.nameError`). Without a managed db node the plan leaves the accounts out and says why at the db checkbox. A link's `users=a,b` becomes rows, and a link may fill in the fields of nodes, worker groups and rows too, within the limit of 64 values of a link.
- The New cluster page posts the lines of each Slurm config file as `slurm-ID` (`action.SlurmFiles`), a field of text that may have 64 KiB where other fields have 1 KiB; the page makes the line ends Unix ones and writes each as the string form of its section, which `config.Section.MarshalYAML` keeps. `identity` (`local`, the default, which the config leaves out, `nssSlurm` or `clientIds`), `ctlusers` (only with `clientIds`) and `cvmfs` set the rest.
- The New cluster page knows the Slurm release of an image from its label `sind.slurm.version` (`docker.Client.InspectImage`, which sind ui keeps for 3 s, so that the previews of typing run `docker image inspect` rarely), or from a check that the user starts with Check image (`POST /actions/create-cluster/check`), which runs `slurm.DiscoverVersion` and so pulls an image that is not there; sind ui keeps the result by image ID. The check may take 10 minutes (`actCheckTimeout`), so its route moves the write deadline of its answer past that; a request of the plan that gets no answer (`htmx:sendError`) shows a callout in place of the plan. `action.Context.Image` hands these facts to `Build`, which lists the images in `Command.Images`. Monitoring needs `slurm.MonitoringMinVersion` in the controller's and the managed workers' images (`slurm.VersionAtLeast`, as sind checks): a known older release is a problem, unless `--pull` is on and the tag can move (`PullByDefault`), which makes it a warning. An api node's image older than that release, or workers newer than the controller, are warnings only, as sind checks the api image for slurmrestd, not its release.
- Edit YAML on the New cluster page is one way: the script of the page copies the config of the plan into the field `yaml` and enables it with `yaml_on`; Start from YAML enables it empty, for a paste, a file that Open a file reads in the browser, or a file dropped on it. The input and change events of the file field stop at the document (capture), so htmx does not preview it and its out-of-band `act-err-yaml` does not replace the message of a file that is too large or cannot be read; a file that loads previews as a paste does. The form is then hidden and not read, but for the run options (`pull`, `wait`), and Name and Realm, which stay visible: the script puts the `name` and `realm` of the YAML into them and a change of either into the YAML, in place of its line or as a new line after `kind` (`realm` after `name`; an empty realm adds none), so the YAML alone says what `action.Build` reads. `action.Build` parses the YAML, checks it with `config.ValidateAll` and the name as for the form, and saves the text as it is (with Unix line ends). Every problem of the YAML links to its field; those of the name and the realm go to their fields. Copy YAML copies `Command.Config.Content`. The YAML must set `storage.dataStorage` (`action.yamlData`): without `type` and `hostPath`, or with a `hostPath` that is not absolute (`~` too), `sind create cluster` would take the directory from its working directory, which is that of sind ui and not one the saved file names, so the plan has a problem at the YAML instead of writing the data storage into a file that it saves as written. A host directory of the YAML that is missing is created first; the plan warns of the home directory and of `/`, as `cluster.DataPathWarning` does. Discard YAML edits disables both fields again and puts back the Name and Realm that the form had, so the form takes over as it was.
- The Sind collector runs `docker info` once Docker answers, until it has worked once, for the memory and CPUs of the Docker host (`DockerState.MemTotal`, `NCPU`). The plan of a new cluster shows its memory and CPUs against the host's and warns above 80% of the memory (`action.HostMemoryWarn`): memory limits are not reservations, so the nodes can together ask for more than the host has. Above all of it, the plan has the problem `overcommit` (`Command.OverHost`), which says what the memory limits come to, until the checkbox Create anyway in the plan, the field `overcommit`, accepts it. The box has `data-act-hold`: the script keeps what the user chose across the previews that replace it, and sets the field of each request (`htmx:configRequest`) to it, so that a preview on its way when the user ticks the box does not undo the tick. It records a tick in the capture phase, before the listener of htmx on the form builds the preview of that change.
- The plan of a new cluster runs the config's checks, as `sind create cluster` and `cluster.Create` do, for the form and the YAML alike, and maps an error of a form field to that field. They include what would otherwise fail only during the create: image references against Docker's grammar (`config.CheckImage`, lowercase repository path, tag, `sha256:` digest of 64 lowercase hex digits, at most 255 characters before the tag), and account limits `QOS`, `DefaultQOS` and `QosLevel` that name a QOS other than `normal`, the only one of a new cluster (`config.CheckLimitQOS`). `Cluster.Warnings`, which `sind create cluster` prints as `Warning:` lines, warns, without blocking, when `slurm.main` sets one of `config.FixedSlurmParameters`, which `GenerateSlurmConf` writes itself and Slurm then takes from the main section (`SlurmctldHost` and `StateSaveLocation` with a backup controller are the config's errors), and of a line of a Slurm config section other than `plugstack` that is neither a comment, an `include` nor a `Key=Value` pair (`Cluster.SlurmWarnings`, which the plan shows also while the config has errors), and of account limits that Slurm does not enforce (`Cluster.LimitWarnings`, once the config is valid). The plan lists each QOS problem of the accounts, as `config.ValidateAll` returns one error for each. The status pill counts the warnings: `Ready · N warnings`.
- Once the config of a new cluster is valid, the plan shows what sind runs and writes besides the containers (`Command.After`, `Command.SlurmConf`): the users and groups on the nodes that get them (`cluster.UsersScript`, on the nodes of `cluster.UserNodes`), the `sacctmgr -i` commands of the accounts (`slurm.AccountCommands`), and `slurm.conf` with `sind-nodes.conf` (`cluster.SlurmConfFiles`, which `writeClusterConfig` writes too), so that the preview is the create's own.
- The config of a new cluster is saved with mode `0600` as `$XDG_STATE_HOME/sind/ui/configs/<realm>/<cluster>.yaml` (`~/.local/state/sind/ui/configs/<realm>/<cluster>.yaml`), so the command in the dialog can run again from a terminal; each realm has a folder, as two realms can have a cluster of the same name. A task keeps the path that it saved, so the configs of earlier tasks, which have no realm folder, stay where their tasks show them.
- Help comes in layers that the user opens: a hint card on a word that a page marks with `data-word` (every role and service the pages show is a word of `internal/help`), the help pane that `?` opens (a non-modal dialog that takes the focus and gives it back; on a screen of at most 600 px, where it covers the page, it is modal and makes the rest of the page `inert`, as a dialog does, and an element that both hold inert stays so until neither does (`data-help-inert`, `data-act-inert`); it stays below an action dialog that opens later, and lifts above the dialog, as the modal one, when the dialog's own `?` opens the action's entry), and `/help`, which help.js asks for with `HX-Request` and which a browser opens as a page in the layout. The pane also shows the glossary of all words (`topic=words`), every how-to (`topic=index`) and the keys (`topic=keys`, from `helpKeys` in `help.go`, which help.js's `goto` map must match). Single-key shortcuts (`/`, `?`, `g` chords) can be turned off; the setting lives in the browser's `localStorage`, and `Ctrl+K` and `Esc` always work. While they are off, the root has the class `keys-off`, which hides the key caps of class `k1-on`, and the top bar's buttons drop those keys from `title` and `aria-keyshortcuts`.
- The jump box (`GET /jump`) matches every word of the query against the label, kind and text of each entry, and orders by how the label matches (equal, prefix, contains, other), then by kind (clusters, pages, actions, help, nodes, words), with the runs last; it lists `jumpMax` entries and says how many it leaves out. The entries come in groups with a heading (`jumpData.Groups`: Actions, Clusters, Pages, Help, Nodes, Words, Runs), in the order of their first entry. A query that starts with a verb (`jumpVerbOf`) reads the rest as what it acts on, as a terminal would: the power ops and their words (`reboot`, `restart`, `stop`, `start`, `pause`, `drain`, `resume`, `undrain`), `logs`, `ssh`, `shell` or `enter`, `delete`, `add` (also `sind create worker`), with or without a leading `sind` or `sind power`, and without fillers such as `to` or `workers`. The rest is a node set (`worker-[1-3].dev`; a short name names the node of that name in every cluster) or a cluster, else the nodes and clusters whose names start with it (`jumpTargetOf`): the cluster of the page first, then in the order of the parts of the node set as typed, then the realm of the scope first. The parts share one budget of 65536 hosts (`jumpMaxHosts`), which `nodefold.Bound` checks before go-nodeset parses a part, as that parse allocates each range; a part that does not fit names nothing. A `restart` may name a service that sind checks (`restart slurmd worker-4`), and the heading then says `restart slurmd = sind ssh NODE -- systemctl restart slurmd`; a rest that names nothing gets a line above the list, `No node or cluster matches worker-99.`. The group Actions comes first, its heading says what the verb is in sind's commands (`stop = sind power shutdown`, `drain = sind exec -u root -- scontrol update State=DRAIN`), and its entries open the dialog with the verb and the nodes filled in (Power with the op and the nodes ticked, Restart service with the unit that the query names or that failed, which then comes before the reboot, Delete workers), copy a command (the shell of a cluster, ssh to a node), or open the Logs tab. An entry for one node whose op is off is an option that the box does not pick (`jumpItem.Off`, `aria-disabled`), dimmed, with why (`worker-1.legacy does not run.`), after the first fix of the node (`Start worker-1.legacy…`). Each entry shows the command at the right, as a terminal runs it: with `--realm` of the node, cluster or scope when it is not the default, and a drain or resume as the Power dialog runs it (`sind exec -u root dev -- scontrol update 'NodeName=worker-[1-2]' State=DRAIN Reason=WHY`, `jumpSlurmCLI`), and the shell quotes of the dialogs around a word with a node set (`action.Quote`: `sind power reboot 'worker-[1-2].dev'`); Tab copies it. The page that the box opens on is the path and the `realm` parameter of its address, which the box sends as `from` (`jumpContextOf`), without the filters of the page, which could make `from` longer than a parameter may be. After the group Actions come the pages and the other actions that match the whole query, as a verb may be a word of theirs (`start` finds New cluster, `log` Activity), then at most `jumpVerbHelp` entries of help, and the runs. A verb without a target offers a step that asks for the cluster (`step=power&op=reboot`) and what fits the verb: the logs of the nodes that need a look, a shell on each cluster. A query that names one node or one cluster alone adds the group **More for** it below the group of the node or cluster: the first fix of the node, its logs, its ssh command and a reboot, or Add workers, the shell and Delete cluster. A query of help alone (`?`) has no **More for**. The words of a newcomer find the actions too (`jumpSynonyms`: `shell`, `remove`, `grow`). An action entry says what it acts on (`On dev, the cluster of this page`, `Pick a cluster first`) and shows its command for that (`jumpActionCLI`); it matches by its title, its command and those words, not by its summary in help. The jump box reads nothing of Slurm but the node states of the snapshot. An action that needs a cluster (`actSpec.NeedsCluster`), or a realm when there is more than one, is a step: `GET /jump?step=ACTION&from=PATH` lists the clusters or realms, the one of the page first, as links to the dialog with `realm` and `cluster`, which help.js opens over the page. Without a query, it lists the first `jumpFirstClusters` clusters, the actions of `jumpDefaults` and the pages, without the limit of `jumpMax`. The realm and cluster of the page, or the realm of the scope, count only when the snapshot has them. It is a combobox in a modal dialog: the options are not in the tab order, `aria-activedescendant` names the active one, and a status line says how many there are; in a step, the question of the step names the field and starts the status line.
- The demo (`internal/ui/demo`) replaces the Docker collectors and the runner: its commands write real go-clikit event logs in memory, which the same reducer reads, so its run pages show what a real command shows. A drain or resume that sind ui runs (`scontrol update NodeName=… State=DRAIN|RESUME`) changes the Slurm state of the demo's workers, and a node that a command brought back stays calm for `readyCalm` (30) ticks of the demo, ten minutes, before it may fail again. The logs follow the state of the nodes: the journal of a unit that failed ends with its error and systemd's lines and gets no more, a stopped node writes nothing new, a journal keeps one process ID for each daemon, and the controller log names the one partition (`all`), starts jobs on a worker that runs and reports as not responding only the workers that are down (`Facts`, `World.FactsOf`). A worker that `create worker --cpus N --memory M` makes keeps that size in `sinfo`, `sind-nodes.conf` and `docker inspect`. `tools/screenshots`, a Go module of its own so that sind does not depend on a browser driver, starts `sind ui --demo --still`, drives Chromium through the shots of `shots.yaml`, and writes one image per shot, theme and size. The images are not committed: the docs workflow takes them into `docs/static/ui-shots/` before Hugo runs, and the shortcode `uishot` shows one by its name, with the alt text of `shots.yaml`.

### Single instance

The running instance is recorded in `$XDG_RUNTIME_DIR/sind/ui.json` (`{"url": ..., "pid": ...}`, mode `0600`), written once the server listens. A lock file next to it, `ui.lock`, serializes starts, so two starts cannot both find nothing running. The directory must be private: when it is there already, it must be a directory of the user with mode `0700`, not a symbolic link, else `sind ui` fails; the lock file is opened with `O_NOFOLLOW`. The record and the lock are those of go-clikit's `localweb/launch`. A record counts as running when its process exists and a socket of the user listens at its URL (the owner of the listener, from `/proc/net/tcp`); otherwise a new instance replaces it, and the instance that exits removes it when it still names its own process. Without `XDG_RUNTIME_DIR`, and with `--demo`, nothing is recorded, and every `sind ui` starts its own server. The browser opens a small `0600` HTML file, `open-PORT.html`, that redirects to the URL, so the token is never in a command line that other users can read: in the runtime directory, or else in a new `0700` directory below `$TMPDIR`, removed when `sind ui` stops. The opener starts in a session of its own. When that file cannot be written, no browser opens. No browser opens either in an SSH session (`SSH_CONNECTION` is set) or, on Linux, without `DISPLAY` and `WAYLAND_DISPLAY`; the URL is printed anyway.

### Security model

Only the user who started `sind ui` may use it, and it can do what that user's Docker access can do. The checks are those of go-clikit's `localweb` package (`Listen`, `PeerListener`, `Hosts`, `SameOrigin`, `Headers`, `Serve`) and `localweb/session`. A request passes them in this order:

1. **Peer user.** The kernel's table of TCP sockets (`/proc/net/tcp`) names the owner of each connection; only a row in state `ESTABLISHED` with an inode counts. A connection of a process of another user is closed before HTTP is read. This works on Linux only, as sind does. The server sets a timeout for the headers, the request, the answer and an idle connection; the event stream and the log streams lift the one for the answer.
2. **Host.** The `Host` header must be `127.0.0.1:PORT`, which stops DNS rebinding. `localhost` is refused: a browser may resolve it to `::1`, where a process of another user can listen on the same port and would get the token.
3. **Session.** The first `GET` with `?token=` must carry the token of this run (32 random bytes). It sets an `HttpOnly`, `SameSite=Strict` cookie, named for the port, and redirects to the same page without the token. A navigation that another site started (`Sec-Fetch-Site` `cross-site` or `same-site`), as the file of `sind ui --open` starts it, gets a page of sind ui with a meta refresh to that address instead of the redirect (`landOnSignIn`): a browser does not send a `Strict` cookie on the redirect of such a navigation, and the first page would ask it to sign in. A browser that already has a session of this run keeps it on such a visit: a new one would replace its cookie, and the tabs it has open would send the CSRF token of the old session. A request that the server refuses with `403` shows the banner of the page: `sind ui restarted` when the page itself gets `403`, else that the page's session ended, with Reload. Any other request without a session gets `403`: a browser that opens a page gets the page `signin`, which says why and how to get the address again (run `sind ui`), but never the token; any other request gets a line of text. The static files under `/static/` need no session, as they hold no data and the sign-in page uses them; htmx under `/htmx/` does. The token stays valid while `sind ui` runs, so the printed URL opens it in more than one browser; it ends with the process. Browsers do not keep cookies apart by port, so the browser also sends the cookie to a server of another user on another port of `127.0.0.1`; that user still cannot use it, as check 1 closes their connections. A page that a program of the same user serves on another port of `127.0.0.1` is the same site, so `SameSite` does not keep it out: a request that the browser marks `Sec-Fetch-Site` other than `same-origin` gets `403`, unless it is a `GET` or `HEAD` navigation of the whole page (`Sec-Fetch-Mode: navigate`, `Sec-Fetch-Dest: document`), as when the user types the address or follows a link. The event stream and the log streams, which start work, take only `same-origin`. A request that carries an `Origin` other than its own gets `403`, a `GET` too. No `GET` changes anything but the realm that the browser remembers for the lists (cookie `sind_realm`), and only one that a page of sind ui sent (`Sec-Fetch-Site: same-origin`) changes that.
4. **Writes.** Requests that change something (every method but `GET` and `HEAD`) need an `Origin` of `http://` followed by the `Host` header, and the session's CSRF token in the `X-Sind-CSRF` header or the `csrf` form field. Forms are capped at 4 MiB (`maxBody`). New cluster posts the largest: its YAML and the lines of its six Slurm config files may have 64 KiB each, and its draft (the field `draft`) encodes the form twice. A dialog whose form sind ui refuses as too large, or with a value too long, says why in its preview. Every path and query value is checked again on the server.
5. **Responses.** `Content-Security-Policy` allows only files of the same origin (`default-src 'none'`, `frame-ancestors 'none'`), with `X-Frame-Options: DENY`, `Cache-Control: no-store` (except the static files and htmx, whose address holds a hash of their files: they are cached for a year with `private, max-age=31536000, immutable`) and `Referrer-Policy: same-origin` (a form POST then carries its origin). Text from containers and the event log is escaped.

No secret has a page: the munge key, the JWT key and the SSH private key (`sind get auth-key`, `sind get ssh-private-key`) are not shown in the UI. Long-running commands are stopped with SIGINT only. When `sind ui` stops, it interrupts its commands so that they roll back, and kills any that have not ended after 60 seconds.

## Node Arguments

Commands accepting node arguments use DNS-style names, written as a node set expression to name several nodes.

### Format

```
<role>.<cluster>
<role>-<N>.<cluster>
```

The cluster suffix defaults to `SIND_CLUSTER`, else `default`, if omitted (`withDefaultCluster`). sind reads `SIND_CLUSTER` only for a name without a suffix, and only once every name has parsed, so an invalid one exits `1`, after the usage errors of the names. A name is split at its last `.`, and what follows it must be a valid cluster name; what precedes it must be a node's short name, a lowercase DNS label, so a name with more dots is a usage error. The FQDN that `get nodes` prints (`NODE.CLUSTER.REALM.sind`) is one of them, and every node command (`get node`, `power`, `delete worker`, `logs`, `ssh`) rejects it with the same usage error, `use NODE[.CLUSTER], not the FQDN`, since `parseNodeName` checks every node name. Its errors quote the term of the argument that named the node, as typed (`typedTerm`): `invalid node name "Worker-[0-1]": invalid short name "Worker-0": it has uppercase letters`. `ssh`, `logs` and `get node` act on one node and parse their argument the same way (`parseOneNode`): a node set that names another number of nodes is the usage error `<command> requires exactly one node, got N`.

### Node Sets

Node arguments are node set expressions in ClusterShell's syntax, which Slurm and pdsh users know too, parsed by [go-nodeset](https://github.com/GSI-HPC/go-nodeset), whose [language reference](https://github.com/GSI-HPC/go-nodeset/blob/v1.1.0/doc/language.md) has the full rules:

| Expression | Nodes |
|------------|-------|
| `worker-[0-3]` | worker-0, worker-1, worker-2, worker-3 |
| `worker-[0,2,4]` | worker-0, worker-2, worker-4 |
| `worker-[0-2,5]` | worker-0, worker-1, worker-2, worker-5 |
| `worker-[0-6/2]` | worker-0, worker-2, worker-4, worker-6 |
| `worker-[0-1].dev` | worker-0.dev, worker-1.dev |
| `worker-[0-1].dev[1-2]` | worker-0.dev1, worker-0.dev2, worker-1.dev1, worker-1.dev2 |
| `controller,worker-0` or `controller worker-0` | controller, worker-0 (union) |
| `worker-[0-5]!worker-[2-3]` | worker-0, worker-1, worker-4, worker-5 (difference) |
| `worker-[0-5]&worker-[4-9]` | worker-4, worker-5 (intersection) |
| `worker-[0-3]^worker-[2-5]` | worker-0, worker-1, worker-4, worker-5 (symmetric difference) |

Rules:
- Every run of digits in a name is a number, the cluster's included; a bracket may stand for any of them, and the padding and order rules below apply to each.
- The operators have no precedence: an expression is evaluated left to right, so `worker-[0-9]!worker-[0-4]&worker-[3-6]` is worker-5 and worker-6. `!`, `&` and `^` need an operand on each side; an empty operand of a union is nothing, so `worker-0,` is worker-0.
- A command joins its node arguments with a space, which is a union, so `sind power on 'worker-[0-3]' '!worker-2'` is one expression. Quote an expression with `[`, `!`, `&` or `^` from the shell: the shell reads `!` itself, and expands `worker-[0-3]` to the files in the working directory that match it, such as a job's output file `worker-1`.
- Zero padding is not part of a node's identity: `worker-1,worker-01` is one node, and `worker-[1-3]!worker-02` is worker-1 and worker-3. A node keeps the spelling it was first given, and sind looks it up by that spelling. sind names its workers without padding, so `worker-[00-03]` names none of them.
- A node named with and without its cluster suffix, as in `controller,controller.default`, is one node too (`withDefaultCluster`): `power` and `delete worker` act on it once, and a command that takes one node takes it.
- The padding of the cluster suffix's numbers is no part of the identity either, but clusters `dev1` and `dev01` are two: an expression whose names differ only in the padding of their cluster (`worker-0.dev1,worker-0.dev01`), which would act on one of the two nodes, is a usage error (`paddingClash` expands each term on its own to see every spelling).
- The operators compare names as written, cluster suffix included, so `worker-[0-3]!worker-2.default` would remove nothing. An expression with `!`, `&` or `^` that names a node of the default cluster both without and with its suffix is therefore a usage error (`suffixClash`), as the operator would miss the node it was meant to match; a union may name it both ways. The short names match without their padding, as go-nodeset matches them, and the cluster byte for byte, so with `SIND_CLUSTER=dev1`, `worker-[0-3]!worker-2.dev01` names no node twice: it is the four workers of `dev1`. sind resolves the default cluster for this check only when a short name has both spellings, after it checked the names, so a name that is not valid is reported before an invalid `SIND_CLUSTER`. Write the suffix the same way throughout an expression.
- A group (`@name`) is a usage error: sind has no node groups.
- An expression that names no node is a usage error, and so is one that names more than 2^20 nodes, which go-nodeset refuses before it allocates the names, or a name that begins with `-`, which a command it is passed to could read as an option.

sind acts on the nodes in go-nodeset's order: sorted by the name with each number taken as a placeholder that sorts before letters, `-` and `.`, then by number, the last number varying fastest. `worker-10 worker-2.dev controller worker-1` is controller, worker-1, worker-10, worker-2.dev. `power` and `delete worker` take the nodes cluster by cluster, the clusters in the order of their first node.

### Examples

```bash
sind power shutdown controller                       # controller.default
sind power cycle worker-0                            # worker-0.default
sind power freeze 'worker-[0-3].dev'                 # 4 nodes in dev cluster
sind power reboot 'controller,worker-[0-1]'          # multiple nodes in default
sind power on 'worker-[0-3]' '!worker-2'             # 3 nodes in default
sind delete worker 'worker-[0-1].dev' worker-3.prod  # nodes in two clusters
SIND_CLUSTER=dev sind power on worker-0 controller.prod  # worker-0.dev, controller.prod
```

## Configuration Schema

### Minimal Configuration

The simplest valid configuration creates a minimal cluster with 1 controller and 1 worker node using the generic sind-node image:

```yaml
kind: Cluster
```

This is equivalent to:

```yaml
kind: Cluster
name: default
defaults:
  image: ghcr.io/gsi-hpc/sind-node:vX.Y.Z  # the sind release; latest for other builds
nodes:
  - role: controller
  - role: worker
```

When `defaults.image` is omitted, sind uses the generic image published for its own release, `ghcr.io/gsi-hpc/sind-node:vX.Y.Z` for sind vX.Y.Z, or `ghcr.io/gsi-hpc/sind-node:latest` when sind is not built from a release (see Generic Image).

### Shorthand Node Syntax

Nodes can be specified in short form when only role (and optionally count) are needed:

```yaml
nodes:
  - controller                           # just the role
  - submitter                            # optional roles work too
  - worker: 3                           # role with count
```

This is equivalent to:

```yaml
nodes:
  - role: controller
  - role: submitter
  - role: worker
    count: 3
```

The shorthand and full forms can be mixed in the same configuration.

### Full Configuration Example

```yaml
kind: Cluster
name: test-cluster                       # default: "default"
realm: sind                              # default: "sind"; --realm and SIND_REALM win

defaults:
  image: ghcr.io/gsi-hpc/sind-node:26.05 # default: sind-node:<sind release>
  tmpSize: 256m                          # per-node /tmp tmpfs size
  cpus: 1                                # container CPU limit
  memory: 512m                           # container memory limit

storage:
  dataStorage:
    type: hostPath                       # hostPath | volume (default: from --data)
    hostPath: ./data                     # only for type=hostPath; must exist
    mountPath: /data                     # default: /data
  cvmfs: true                            # mount CVMFS read-only at /cvmfs (default: false)

groups:                                  # Linux groups for the users (default: none)
  - name: hpc
    gid: 3000                            # default: lowest free from 1000, after the users

users:                                   # Linux accounts on every node (default: none)
  - alice                                # uid: lowest free from 1000
  - name: bob
    uid: 2001
    group: hpc                           # primary group (default: private group bob)
  - name: carol
    groups: [hpc]                        # supplementary groups
    accounts: [physics]                  # Slurm associations, the first is the default (needs a managed db node)
    coordinator: [physics]               # accounts the user coordinates
    adminLevel: operator                 # operator | admin (default: none)

identity: local                          # local | nssSlurm | clientIds, or {mode, controllerUsers} (see Identity Modes)

monitoring: true                         # collect metrics and logs in the realm's monitoring stack (default: false; Slurm 26.05+)

accounts:                                # Slurm accounts (needs a managed db node, default: none)
  - name: physics
    parent: root                         # default: root; any account declared before
    limits:                              # passed to sacctmgr as key=value
      GrpTRES: cpu=4

slurm:
  main: |                                # added to slurm.conf, before sind-nodes.conf
    SelectType=select/cons_tres
    SelectTypeParameters=CR_Core_Memory
  cgroup: |                              # appended to cgroup.conf
    ConstrainRAMSpace=yes
  slurmdbd: |                            # appended to slurmdbd.conf (needs a managed db node)
    PurgeJobAfter=1month

nodes:
  - role: controller
    tmpSize: 512m                        # override default
    cpus: 1
    memory: 1g
    backupController: true               # add controller-backup (active/passive pair)

  - role: db                             # optional, at most one: MariaDB + slurmdbd

  - role: api                            # optional, at most one: slurmrestd (Slurm 26.05 and later)

  - role: submitter                      # optional, at most one

  - role: worker
    count: 3                             # default: 1
    cpus: 2
    memory: 1g

  - role: worker
    count: 2
    managed: false                       # slurmd not started, not in slurm.conf
```

### Slurm Configuration Sections

The `slurm` key contains named sections that map to Slurm config files. Each section supports two forms:

- **String**: content appended directly to the config file (`slurm.conf` ends with the `include` of `sind-nodes.conf` after it; see Generated Configuration)
- **Map**: each key creates a fragment in a `.conf.d/` directory, included via explicit `include` directives per fragment file

| Section | Config file | sind generates defaults |
|---------|-------------|:----------------------:|
| `main` | `slurm.conf` | yes |
| `cgroup` | `cgroup.conf` | yes |
| `gres` | `gres.conf` | no |
| `topology` | `topology.conf` | no |
| `plugstack` | `plugstack.conf` | yes (always scaffolded) |
| `slurmdbd` | `slurmdbd.conf` | yes (needs a managed `db` node) |

**String form** — content appended to the config file:

```yaml
slurm:
  main: |
    SelectType=select/cons_tres
    SelectTypeParameters=CR_Core_Memory
  cgroup: |
    ConstrainRAMSpace=yes
```

**Map form** — named fragments in a `.conf.d/` directory:

```yaml
slurm:
  main:
    scheduling: |
      SchedulerType=sched/backfill
      SchedulerParameters=bf_continue
    resources: |
      SelectType=select/cons_tres
```

This produces:

```
/etc/slurm/
├── slurm.conf              # sind defaults + explicit includes per fragment
├── slurm.conf.d/
│   ├── resources.conf
│   └── scheduling.conf
├── sind-nodes.conf
├── cgroup.conf
├── plugstack.conf          # always: include /etc/slurm/plugstack.conf.d/*
└── plugstack.conf.d/
```

`plugstack.conf` is always created with an `include /etc/slurm/plugstack.conf.d/*` directive, and `PlugStackConfig` is always set in `slurm.conf`. This allows SPANK plugins to be dropped in without additional configuration.

Standalone sections (`gres`, `topology`) are only created when configured. They require enabling in `slurm.conf` (e.g., `GresTypes=gpu`, `TopologyPlugin=topology/tree`) via the `main` section.

Validation rules:
- Fragment names hold only ASCII letters, digits, `_`, `.` and `-`, and do not begin with `.` or `-`: Slurm reads an `include` path up to the first blank, cuts it at a `#` and replaces `%c` in it, and the glob of `plugstack.conf` skips a name that begins with a dot
- Fragment names and content must not be empty
- A section built in code (`config.Section`) sets its content or its fragments, not both

### Node Roles

| Role | Count | Required | Slurm Daemons | Description |
|------|-------|----------|---------------|-------------|
| `controller` | exactly 1 | yes | slurmctld | Cluster controller |
| `db` | 0-1 | no | mariadb, slurmdbd | Accounting database (see Database Node) |
| `api` | 0-1 | no | slurmrestd | REST API (see API Node) |
| `submitter` | 0-1 | no | none (clients only; `sackd` with identity `clientIds`) | Job submission node |
| `worker` | 1+ | yes | slurmd | Worker nodes |

### Node Parameters

| Parameter | Scope | Default | Description |
|-----------|-------|---------|-------------|
| `image` | global + per-node | `ghcr.io/gsi-hpc/sind-node:vX.Y.Z` (the sind release; `latest` for other builds) | Container image |
| `tmpSize` | global + per-node | `256m` | tmpfs size for /tmp, in the kernel's tmpfs syntax: a decimal number without a leading zero, which the kernel would read as octal, with an optional `k`, `m`, `g`, `t`, `p` or `e`, or a percentage of the host's RAM (not of `memory`); files there count against `memory` |
| `cpus` | global + per-node | `1` | CPU limit; a managed worker's Slurm `CPUs` |
| `memory` | global + per-node | `512m` | Memory limit, without swap, in Docker's size syntax (`512m`, `2g`, `2gb`, `1.5GiB`, plain bytes); a managed worker's Slurm `RealMemory`, in MiB; `/dev/shm` gets half of it |
| `capAdd` | global + per-node | none | Extra Linux capabilities (e.g. `SYS_ADMIN`) |
| `capDrop` | global + per-node | none | Dropped Linux capabilities, besides `MKNOD` and `NET_RAW` |
| `devices` | global + per-node | none | Host devices to expose (e.g. `/dev/fuse`) |
| `securityOpt` | global + per-node | none | Extra security options |
| `count` | worker only | `1` | Number of worker nodes |
| `managed` | controller + db + api + worker | `true` | Worker: start slurmd and add to slurm.conf. Db: run MariaDB and slurmdbd and configure accounting (see Database Node). Api: run slurmrestd and set up JWT (see API Node). Controller: `false` makes the whole cluster unmanaged (see Unmanaged Cluster) |
| `backupController` | controller only | `false` | Add a backup controller, `controller-backup` |

Per-node scalar values override the `defaults` section. List fields (`capAdd`, `capDrop`, `devices`, `securityOpt`) are **merged** with defaults rather than replacing them.

`memory` limits everything in the node: the jobs, the node's own services (systemd, journald, munge, sshd and the Slurm daemon; mariadb and slurmdbd on the db node) and the files in its tmpfs mounts (`/tmp`, `/run`, `/dev/shm`). Slurm's `RealMemory` is the whole limit, so a job that uses all the memory it may allocate, or files left in `/tmp`, can push a node past it; the kernel then OOM-kills the largest process in the node, usually the job. Raise `memory` for jobs that need much memory or `/tmp`. Nodes get no swap (`--memory-swap` equal to `--memory`), so they behave the same on hosts with and without swap.

### Validation Rules

- `nodes` - optional; if omitted, creates 1 controller + 1 worker
- `role: controller` - exactly one (auto-created if nodes omitted)
- `role: db` - at most one
- `role: api` - at most one
- `role: submitter` - at most one
- `role: worker` - at least one (auto-created if nodes omitted)
- `count` - only valid for worker role; must not be negative, and `0` means the default, 1
- `cpus` - must not be negative, and `0` means the default; `memory` - Docker's size syntax: a number, optionally with a fraction, and an optional unit `b`, `k`, `m`, `g`, `t` or `p` (powers of 1024, either case, the last five optionally followed by `b` or `ib`), at least `6m`, Docker's minimum; `tmpSize` - a decimal number without a leading zero with an optional unit `k`, `m`, `g`, `t`, `p` or `e`, or a percentage. These apply to `defaults` too
- `managed` - only valid for controller, db, api and worker roles; with `managed: false` on the controller, no worker, db or api node may set `managed: true` and no `slurm` section may be set
- `backupController` - only valid for controller role; with it, `slurm.main` must not set `SlurmctldHost` (or `ControlMachine`, `BackupController`, `BackupAddr`) or `StateSaveLocation`
- `slurm.slurmdbd` - requires a managed `db` node; must not set `DbdHost`, `SlurmUser`, `StorageType`, `StorageHost`, `StorageLoc` or `StorageUser`, which the accounting database sind sets up on the db node depends on (Slurm would take the section's value); an `AuthType` it sets is the cluster's plugin, `auth/slurm` with identity `clientIds` and `auth/munge` otherwise (with or without the `auth/` prefix), and with `clientIds` an `AuthInfo` it sets lists `use_client_ids`
- `accounts`, and the users' `accounts`, `coordinator` and `adminLevel` - require a managed `db` node; account names hold only lowercase letters, digits, `_` and `-`, do not start with `-`, have at most 64 characters, are unique and are not `root`; a `parent` is `root` or an account declared before; `limits` keys are among the options listed in Slurm Accounts, in any case, with non-empty values; every account a user names is declared, at most once per list; `adminLevel` is `operator` or `admin`; `coordinator` and `adminLevel` need `accounts`
- `image`, in `defaults` and the nodes - a reference that Docker takes: an optional registry, a lowercase repository path of at most 255 characters with the registry, a tag after `:` and a `sha256:` digest of 64 lowercase hex digits after `@`, as Docker checks the algorithm and the length of a digest
- account `limits` `QOS`, `DefaultQOS` and `QosLevel` - name only the QOS `normal`
- `capAdd`, `capDrop` - recognized Linux capability names (e.g. `SYS_ADMIN`, `ALL`)
- `devices` - absolute paths
- `securityOpt` - options Docker knows by name: `label=`, `apparmor=`, `seccomp=`, `no-new-privileges`, `writable-cgroups=` or `systempaths=`, each with a value (`no-new-privileges` may go without); Docker checks the values
- `storage.dataStorage` - `type` is `volume` or `hostPath`; `hostPath` requires a `hostPath`; `mountPath` is absolute, is not `/`, where Docker mounts nothing, and contains no comma (`sind enter` and `sind exec` read it back from `docker ps`, which joins labels with commas), and is none of the paths where the nodes already mount something, as Docker refuses two mounts at one path: `/etc/slurm`, `/etc/munge` (except with identity `clientIds`), `/tmp`, `/run`, `/run/lock`, `/home` with `users`, `/cvmfs` with `storage.cvmfs`, `/var/spool/slurmctld` with `backupController`, and `/var/log/journal` with `monitoring`. Unless `type` is `volume`, it is also not at or below `/home/<user>` of one of the `users`: `sind create cluster` makes the homes from `/etc/skel` and owns them recursively, which would replace files of the mounted host directory and change their owner. A config without a `type` counts as a host directory, as `--data` defaults to one
- `users`, `groups` - a name or an object; user and group names start with a lowercase letter or `_`, hold only lowercase letters, digits, `_` and `-`, and have at most 32 characters; `uid` and `gid` are between 1000 and 2147483647 and not 65534 (`nobody` in the image) or 65535 (the 16-bit -1); no two users share a name or `uid`, no two groups (private ones included) a name or `gid`; a user's `group` and `groups` are declared in `groups`, and `groups` repeats neither an entry nor `group`
- `identity` - `local`, `nssSlurm` or `clientIds`, or an object with `mode` and `controllerUsers`; `nssSlurm` and `clientIds` require a managed cluster; `controllerUsers` only with `clientIds`; a `LaunchParameters`, `AuthType`, `CredType` or `AuthInfo` that `slurm.main` sets for the mode lists sind's value (see Identity Modes), a plugin with or without its type prefix (`slurm` for `auth/slurm`), as Slurm takes it, and a `LaunchParameters` flag in any case
- with a managed api node, an `AuthAltTypes` that `slurm.main` or `slurm.slurmdbd` sets lists `auth/jwt` (or `jwt`); `AuthAltParameters` there is not checked (see API Node)
- `monitoring` - requires a managed controller; `slurm.main` must not set a `MetricsType` other than `metrics/openmetrics` (or `openmetrics`), a `CommunicationParameters` that lists `disable_http`, or `MetricsAuthUsers` (the collector has no token), and with `PrivateData` it must set `MetricsParameters=ignore_private_data` (see Monitoring)
- `name`, `realm` - valid cluster and realm names, see [Cluster and Realm Names](#cluster-and-realm-names)
- unknown keys are rejected
- the file holds one YAML document: a second one after `---` is an error, unless it is empty, and so is the config after an empty first one
- the file is YAML 1.2: a text field takes any scalar as written (`name: 123` is `123`, `realm: no` is `no`), and a `true`/`false` field also takes `yes`, `no`, `on` and `off`, unquoted; anchors, aliases and merge keys (`<<: *worker`) are followed, so an object, a node's `role` included, can take its keys from another

An error names the config it is about, `config FILE:` or, read from stdin, `config <stdin>:`, and a mistake in its form (YAML syntax, an unknown or repeated key, a value of the wrong type, or a role, identity mode, admin level or storage type that is not one) also the line and key path: `config dev.yaml: line 7: nodes[1].Cpus: unknown key (valid: role, count, …); did you mean "cpus"? keys are case-sensitive`. A config without content, only comments or `null` is `config FILE: empty configuration`.

Validation checks a config's form, not its intent. A cluster config, like the `--data` flag, is as
trusted as a script run with Docker access: `image` runs any image's services as root,
`storage.dataStorage.hostPath` bind-mounts any host directory read-write (`/` included),
`capAdd`, `devices` and `securityOpt` grant host privileges, and the `slurm` sections set programs
Slurm runs as root (`Prolog`, `HealthCheckProgram`). sind does not gate these behind an opt-in
flag: `--data`, `image` and `sind exec` reach the same. `sind create cluster` prints a `Note:` for
each host directory and privilege instead (see `sind create worker`), and the
docs say so (cluster-config.md, Trust).

### Cluster and Realm Names

Cluster and realm names become part of Docker resource names, of DNS names (`<node>.<cluster>.<realm>.sind`) and of state paths (`$XDG_STATE_HOME/sind/<realm>/`), so each must be one DNS label as RFC 1123 defines it:

- lowercase ASCII letters, digits and `-` only; uppercase is rejected, because DNS ignores case and `Dev` and `dev` would share DNS names
- 1 to 63 characters
- not beginning or ending with `-`
- a cluster is not named `ssh`: its config volume, `<realm>-ssh-config`, would be the realm's SSH volume, which `sind delete cluster ssh` would then try to remove. Nor does its name end in `-ssh`: the config volume of cluster `x-ssh` in realm `a`, `a-x-ssh-config`, would be the SSH volume of realm `a-x`. The mesh also refuses an SSH volume whose labels name another realm or another volume, such as the config volume of a cluster `x-ssh` that an earlier sind created, rather than mount it into the relay as `/root/.ssh`
- with a managed db node, the cluster name has at most 40 characters: slurmdbd names the cluster's MariaDB tables `<cluster>_<table>`, MariaDB allows 64 characters, and Slurm documents the limit of 40. A longer name would keep slurmdbd from registering the cluster

sind checks every place a name enters: the `name` and `realm` config fields, the `[CLUSTER]` argument, the cluster part of node arguments (`worker-0.dev`), `exec`'s cluster argument, `SIND_CLUSTER`, `--realm` and `SIND_REALM`. The root command checks `--realm` before any command runs (`checkRealmFlag`), so it is a usage error even for a command that uses no realm, such as `version` or `get realms`. `SIND_REALM` and `SIND_CLUSTER` are only checked when they are in effect. The defaults `default` and `sind` are valid. The library checks the realm where a realm's resources or state directory come into being, for callers other than the CLI; the other entry points act only on names that these checks keep from being created: `cluster.Create` and `cluster.WorkerAdd` check `meshMgr.Realm` (also when the config has no `realm`), `mesh.Manager.EnsureMesh` its realm, and `state.LockRealm` and `state.RealmDir` theirs, before any Docker call or file is made (`config.CheckName`).

The realm in effect is `--realm`, then `SIND_REALM`, then, for `sind create cluster` only, the config's `realm`, then `sind` (`resolveRealm` in `cmd/sind/context.go`). Every other command resolves `--realm` > `SIND_REALM` > `sind`, so ranking `SIND_REALM` above the config keeps every command of a session, sind-action's among them, in the realm the environment names. A realm set only in the config does not carry over to later commands; when a command does not find a cluster in its realm, the error names the clusters the realm holds and the other realms that hold a cluster of that name (`cluster "dev" not found in realm "sind" (existing clusters: default; it exists in realm "ci-42")`). Every command that takes a cluster or a node reports a missing cluster this way (`ErrClusterNotFound`, `clusterNotFound`), `get nodes CLUSTER` included, which fails with exit status 1 instead of listing no nodes, and `logs` and `ssh` check the node first (`cluster.CheckNode`), as `get node` does when docker finds no container, so docker's error with an internal container name never reaches the user. A node missing from an existing cluster is `node "x" not found in cluster "dev"` (`ErrNodeNotFound`).

Resource names join realm and cluster with `-`, so realm `ci` with cluster `42-dev` and realm `ci-42` with cluster `dev` share the names `ci-42-dev-*`. The second `sind create cluster` fails its preflight check, and `sind delete cluster` only removes a network or volume whose `sind.realm` and `sind.cluster` labels, if present, name the cluster being deleted. `sind get node` likewise takes a container of that name for the node only when its labels name the realm and the cluster, and the other getters (`get cluster`, `get nodes`, `get auth-key`, and the Slurm state of `sind ui`) take a cluster without containers for one that exists only when its network's labels, if present, name it.

### Backup Controller

`backupController: true` on the controller spec runs Slurm's active/passive controller pair:

- A second controller container, `controller-backup` (compose container number 2), gets the same image, resources, volumes, capabilities, devices and security options as `controller`.
- `slurm.conf` lists `SlurmctldHost=controller` followed by `SlurmctldHost=controller-backup`, and `SlurmctldTimeout=20` unless `slurm.main` sets it.
- `StateSaveLocation` (`/var/spool/slurmctld`) is the shared volume `<realm>-<cluster>-state`, mounted on both controllers; it only exists for clusters with a backup.
- `slurmctld` is enabled on both controllers in parallel. The backup starts in backup mode because of its `SlurmctldHost` position, and takes over when the primary does not respond for `SlurmctldTimeout` seconds. A starting primary reclaims control from the backup, which Slurm does not do safely: `slurmctld` replaces a state file with two renames, and a primary that reads the state while the backup writes it can find no `job_state` and start without the jobs. `on`, `reboot` and `cycle` of the primary therefore stop a running `slurmctld` of the backup first, wait up to a minute after the start until the primary has written the heartbeat, and start the backup's again (`holdBackup`); failures are warnings. `sind create cluster` fails unless both controllers answer `scontrol ping` for their own host.
- The controller in control is the one that wrote the `heartbeat` file in `StateSaveLocation` (its `SlurmctldHost` index and a timestamp) within the last 60 seconds and whose `slurmctld` answers. `sind get cluster`, `sind get node`, `sind enter` and `sind exec` use this.
- `sind create worker` and `sind delete worker` edit `sind-nodes.conf` and run `scontrol reconfigure` through the primary, or through the backup when the primary container is gone or stopped. They then prepare the next failover (`prepareFailover`). A takeover uses the node state that the slurmctld in control saved, and a reconfigure saves the nodes from before it, so sind reconfigures a second time. `scontrol reconfigure` does not reach the standby, which would exit when it takes over with other nodes than it read at its start, so sind restarts its `slurmctld` (`systemctl try-restart`). The heartbeat tells which controller is the standby. A failure here is a warning, as the change itself is done.

Failover is triggered with `scontrol takeover` (graceful; the primary's `slurmctld` exits; to hand control back, stop the backup's `slurmctld`, start the primary's, and start the backup's again) or by an outage of the primary, e.g. `sind power cut controller`, `sind power shutdown controller` or `sind power freeze controller`.

### Unmanaged Cluster

`managed: false` on the controller spec makes the whole cluster unmanaged: sind builds the nodes but leaves Slurm to the user, e.g. to test Chef or Ansible code that provisions Slurm, or to run `slurmctld -Dvvvvvv` by hand.

```yaml
nodes:
  - role: controller
    managed: false
    backupController: true               # optional: controller-backup and the state volume
  - role: worker
    count: 2
```

- sind creates the network, the volumes (config, munge, data, and state with `backupController`), the munge key and every container, `controller-backup` included, with the usual mounts: `/etc/slurm` rw on the controllers and ro elsewhere, like an NFS share, and `/etc/munge` ro.
- It writes nothing to `/etc/slurm`, does not discover the Slurm version (`sind.slurm.version` is set empty, overriding the image's label of that name; `SLURM` shows `-`), and enables no Slurm daemon. Nodes are ready once container, systemd, sshd and munge are.
- Every node is labelled `sind.managed=false`. Workers default to unmanaged; a worker with `managed: true` is rejected, and so is any `slurm` section.
- Identity `nssSlurm` and `clientIds` are rejected, and so are `accounts` and the users' `accounts`, `coordinator` and `adminLevel`, which need a managed db node (see Identity Modes and Slurm Accounts), and `monitoring`, which needs the slurm.conf sind writes (`monitoring requires a managed controller: sind writes no Slurm configuration for an unmanaged cluster`, from the key and from `--monitoring` alike). `users` and `groups` work as with identity `local`: every node gets them and, with `users`, mounts the home volume.
- `sind create worker` adds unmanaged workers with or without `--unmanaged`. `sind delete worker` never edits the Slurm configuration or runs `scontrol`, whatever files `/etc/slurm` holds.
- `sind get cluster` and `sind get node` list only munge and sshd, report `"managed": false`, and show no HA status. Without a submitter, `sind enter` and `sind exec` target `controller` if it runs, otherwise `controller-backup`.
- With `backupController`, both controllers mount the state volume at `/var/spool/slurmctld`. For sind's names to match the user's pair, point `StateSaveLocation` there and list `SlurmctldHost=controller` before `SlurmctldHost=controller-backup`.

The runtime command `sind create controller --unmanaged` is not provided: the mode is fixed at cluster creation.

### Database Node

A `db` node runs MariaDB and slurmdbd, so the cluster records job accounting:

```yaml
nodes:
  - controller
  - db
  - worker: 2
```

- The container is `<realm>-<cluster>-db` with hostname `db`; it gets the defaults and per-node parameters like any node, but not `count` or `backupController`.
- sind writes `slurmdbd.conf` to the config volume, owned by `slurm` with mode `0600` as slurmdbd requires: `DbdHost=db`, `SlurmUser=slurm`, the log in `/var/log/slurm/slurmdbd.log`, the pid file in `/run/slurmdbd`, and MariaDB storage on `localhost` (database `slurm_acct_db`, user `slurm`). MariaDB authenticates the `slurm` account by `unix_socket`: only a process of the OS user `slurm`, which slurmdbd runs as, logs in as it, so the cluster users on the db node cannot reach the accounting database. When the `slurmdbd` section sets a `StoragePass`, as a mirrored site `slurmdbd.conf` would, sind creates the account with that password instead (passing its `mysql_native_password` hash, never the password, to `mysql` on its standard input, as every user of the host reads command lines, and the unsalted hash is as good as the password to whoever cracks it). `slurm.slurmdbd` extends it like the other sections. The `slurmdbd.conf.d` fragments of its map form get the same protection, as they can hold secrets such as a `StoragePass`: owned by `slurm` with mode `0600`, in a directory owned by `slurm` with mode `0700`. sind writes these files with their final mode, so they are never readable by others on any node, and the munge key with mode `0400`.
- `slurm.conf` gets `AccountingStorageType=accounting_storage/slurmdbd`, `AccountingStorageHost=db` and `JobAcctGatherType=jobacct_gather/cgroup`, each unless `slurm.main` sets it. sind sets no `AccountingStorageEnforce`: jobs run without users, accounts or associations, and `sacct` reports them. `accounts` declares accounts and associations (see Slurm Accounts).
- At creation, sind enables mariadb, creates the database and the `slurm` database user, enables slurmdbd and waits for it before enabling slurmctld and slurmd. slurmdbd creates its schema and slurmctld registers the cluster (`sacctmgr show cluster`) on their first start. A failed slurmdbd fails `sind create cluster` with the unit's journal tail.
- `sind get cluster` and `sind get node` report mariadb and slurmdbd for the db node, and `sind get clusters` counts it in `NODES (S/C/D/A/W)`.
- `managed: false` on the db node of a managed cluster makes it a bare node, labelled `sind.managed=false`, for testing your own slurmdbd provisioning while sind runs slurmctld and slurmd. sind then configures no accounting at all: no `slurmdbd.conf` (a `slurm.slurmdbd` section is rejected), no database, and none of the accounting parameters in `slurm.conf`; add them to `slurm.main` to point slurmctld at your slurmdbd. `slurmctld` starts without waiting for the db node, and `sind get cluster` lists only munge and sshd for it.
- In an unmanaged cluster the db node is a bare node like the others: sind starts neither MariaDB nor slurmdbd and writes no `slurmdbd.conf`, leaving them to the provisioning under test.

Each cluster has its own db node; clusters do not share a slurmdbd.

### Users

sind configures SSH access for root on every node. `users` adds Linux user accounts, and `groups` Linux groups for them, e.g. to run Slurm jobs as someone other than root or to test permissions between users:

```yaml
groups:
  - name: hpc
    gid: 3000                            # default: lowest free gid from 1000
users:
  - alice                                # bare name, private group alice
  - name: bob
    uid: 2001                            # default: lowest free uid from 1000
    group: hpc                           # primary group instead of a private one
  - name: carol
    groups: [hpc]                        # supplementary groups
    accounts: [physics]                  # Slurm associations, the first is the default (needs a managed db node)
    coordinator: [physics]               # accounts the user coordinates
    adminLevel: operator                 # operator | admin (default: none)

identity: local                          # local | nssSlurm | clientIds, or {mode, controllerUsers} (see Identity Modes)

accounts:                                # Slurm accounts (needs a managed db node, default: none)
  - name: physics
    parent: root                         # default: root; any account declared before
    limits:                              # passed to sacctmgr as key=value
      GrpTRES: cpu=4
```

- Every node gets each group and user with the same IDs (`groupadd --gid GID`, then `useradd --uid UID --gid GID --groups ... --shell /bin/bash`), so that a user has the same UID and GIDs across the cluster, as munge and Slurm require. The identity modes `nssSlurm` and `clientIds` keep them off some nodes (see Identity Modes).
- A user without `group` gets a private group of its own name with gid = uid; a user with `group` gets none. `groups` adds supplementary groups. Both name groups declared in `groups`.
- A user without `uid` gets the lowest ID from 1000 up that no user has and no group has as an explicit `gid`, in list order. Then each group without `gid` gets the lowest ID from 1000 up that no user or group has. IDs below 1000 belong to the image's system accounts, and 65534 to its `nobody` user and group; 65534 and 65535 are refused and never assigned. Explicit IDs keep file ownership stable across re-creates, e.g. on a host path `/data`.
- The home directories, `/home/<user>`, are on the cluster's home volume, `<realm>-<cluster>-home`, which every node mounts at `/home`, so a job's working directory and output under a home directory are the same on every node. sind creates them once, on `controller`, from `/etc/skel`, owned by the user's uid and primary gid, and puts the realm's SSH public key in each user's `~/.ssh/authorized_keys`: `sind ssh USER@NODE` and the exported `ssh_config` (`ssh -l USER`) work for users as for root.
- Jobs of the users need no extra capability with sind's default `TaskPlugin=task/cgroup`. With `task/affinity` in `slurm.main`'s `TaskPlugin`, managed workers get `--cap-add SYS_NICE` for them (see slurm.conf under Generated Configuration).
- `sind enter --user USER` and `sind exec --user USER` run as the user in its home directory, on the submitter or the controller.
- A cluster that shares a host directory at `/data` (`hostPath`) also gets a user for the account that runs `sind create cluster`, with its name, uid and gid (`config.Cluster.Caller`, `internal/caller`), so that files which jobs write there belong to that account. `enter` and `exec` run as this user by default (see Enter and Exec). It comes after the declared users, and the IDs that sind assigns to these skip its uid. It is a default that a config can take over, never an error:
  - A declared user with the caller's uid is this user. A declared user with the caller's name and no `uid` gets the caller's uid.
  - A name that is not valid, that an account of the image has, or that a declared user with another uid has, becomes `hostuser`.
  - The gid is the one of the caller's primary group, in a group of the user's own name. A gid below 1000, or one that a user or group has already, gives a private group.
  - Its `useradd` and `groupadd` get `--non-unique`, as the caller cannot change the uid, while an image can have an account with it.
  - On a managed cluster with `accounts`, or with `AccountingStorageEnforce` in `slurm.main`, the user is in the Slurm account `root`, so that its jobs are accepted.
  - There is no such user for root and other uids below 1000, for a cluster with the data volume, or with a data mount point in `/home`, where sind makes the home directories.
- The users and groups are stored on each container as the `sind.users` and `sind.groups` labels, so `sind create worker` adds them to new workers. The home volume only exists for clusters with users.
- A user or group name that already exists in the image (`root`, `slurm`, `munge`, `wheel`, ...), or a uid or gid an image account already has (Ubuntu's `ubuntu` at 1000), fails `sind create cluster` with the `groupadd` or `useradd` error.

Users exist on unmanaged clusters too.

### Slurm Accounts

With a managed db node, `accounts` declares Slurm accounts, and the users' `accounts`, `coordinator` and `adminLevel` give them associations and roles:

```yaml
nodes: [controller, db, submitter, worker: 2]
accounts:
  - physics                              # bare name, parent root
  - name: theory
    parent: physics
    limits:
      MaxJobs: 1
users:
  - name: alice
    accounts: [theory]
  - name: bob
    accounts: [physics, theory]          # the first is the default account
    coordinator: [physics]
  - name: carol
    accounts: [physics]
    adminLevel: operator
```

Once slurmctld has registered the cluster (`sacctmgr show cluster` lists it; before that, `sacctmgr` refuses to add users), sind runs `sacctmgr -i` as root on `controller`, in this order:

```bash
sacctmgr -i add account physics
sacctmgr -i add account theory parent=physics MaxJobs=1
sacctmgr -i add user alice account=theory defaultaccount=theory
sacctmgr -i add user bob account=physics,theory defaultaccount=physics
sacctmgr -i add user carol account=physics defaultaccount=physics adminlevel=operator
sacctmgr -i add coordinator account=physics names=bob
```

- Accounts are created in list order, so a parent is declared before its children. `limits` are passed as `key=value`, in key order. Numbers are passed in plain decimal form, as the YAML parser reads them before sind sees them: `MaxJobs: 1` becomes `MaxJobs=1`, but `010` is octal and becomes `8`, `0x10` becomes `16`, `1e3` `1000` and `1.10` `1.1`, also for options that take text, such as `Description: 1.0`. A quoted value is passed as written.
- `limits` take these `sacctmgr add account` options, matched case-insensitively: `Description`, `Organization` and `Flags` of the account, and `Comment`, `DefaultQOS`, `Fairshare` (or `Shares`), `GrpJobs`, `GrpJobsAccrue`, `GrpSubmitJobs`, `GrpTRES`, `GrpTRESMins`, `GrpTRESRunMins`, `GrpWall`, `MaxJobs`, `MaxJobsAccrue`, `MaxSubmitJobs`, `MaxTRES` (or `MaxTRESPerJob`), `MaxTRESMins` (or `MaxTRESMinsPerJob`), `MaxTRESPerNode`, `MaxTRESRunMins`, `MaxWall` (or `MaxWallDurationPerJob`), `MinPrioThresh`, `Priority` and `QOS` (or `QosLevel`) of its association. It is an allow list because sacctmgr accepts any prefix of an option name: a deny list could not keep `A`, `Acct`, `N`, `C` or `Pa` off the name, cluster and parent sind sets, and `Where` makes `sacctmgr add account` loop forever. `QOS`, `DefaultQOS` and `QosLevel` may name only the QOS `normal` (`+` and `-` forms included): a new cluster has no other, and sind creates none.
- Every account a user names must be declared in `accounts`: a typo fails validation instead of creating a new account.
- With identity `local` or `nssSlurm`, and with `clientIds` when the controllers get the users, the Linux users exist on the controller before `sacctmgr` runs (setupNodes). slurmctld then resolves the uids of the new associations right away; it would otherwise retry only once an hour. With `clientIds` and no users on the controllers, slurmctld sets each uid from the user's token at their first request instead. slurmdbd pushes the associations to slurmctld before `sacctmgr` returns, so jobs can use them as soon as `sind create cluster` returns.
- sind sets no `AccountingStorageEnforce`: jobs run without associations unless `slurm.main` enforces them, e.g. `AccountingStorageEnforce=associations,limits`. Enforcement changes which jobs run, so sind keeps Slurm's default, but `sind create cluster` prints a `Warning:` to stderr when an account sets a `Max*` or `Grp*` limit and `slurm.main`'s `AccountingStorageEnforce` lists none of `limits`, `safe` and `all`, as Slurm then ignores the limit.
- The Slurm accounts and the Linux groups are unrelated, even when they share a name.
- The commands run in one `docker exec` (a script with each argument shell-quoted), which stops at the first failing command: a failing `sacctmgr` fails `sind create cluster` with the command and its output. A `docker exec` that has not finished after 2 minutes fails it too, as does `--wait` running out.
- Accounts need a managed db node, as `slurm.slurmdbd` does: without one, or with `managed: false` on it or the controller, they fail validation.

### Identity Modes

`identity` selects which nodes get the Linux accounts, to mirror how a site resolves its users, and with that how Slurm authenticates them:

```yaml
identity: nssSlurm                       # local (default) | nssSlurm | clientIds
```

```yaml
identity:
  mode: clientIds
  controllerUsers: true                  # also create the users and groups on the controllers, for AllowGroups
```

| | `local` (default) | `nssSlurm` | `clientIds` |
|---|---|---|---|
| Slurm settings | munge | munge + `LaunchParameters=enable_nss_slurm` | `AuthType=auth/slurm` + `CredType=cred/slurm` + `AuthInfo=use_client_ids` + `enable_nss_slurm` |
| Linux accounts on | every node | every node but the managed workers: controllers, db, api, submitter | login node: the submitter, or the controllers without one; the controllers too with `controllerUsers` |
| Secret sind distributes | munge key | munge key | `slurm.key` |
| munge | on every node | on every node | masked on every node; `sackd` on the submitter |
| Image needs | nothing new | `libnss_slurm.so.2` on managed workers | `libnss_slurm.so.2` on managed workers, `auth/slurm` and `serializer/json` (Slurm built `--with-jwt --with-json`) everywhere, `sackd` on the submitter |
| SSH as a user to | every node | every node but the managed workers | login node, and the controllers with `controllerUsers` |
| Mirrors a site where | every node has LDAP/SSSD | compute nodes have no directory | only login nodes have a directory |

- **Controller:** with `local` and `nssSlurm`, slurmctld resolves each job's user and groups, and the uids of Slurm users, from its own passwd and group files; for an unknown user it retries only once an hour, which is why the controller gets the users before sind creates the Slurm accounts. With `clientIds` it takes the identity from the user's token: `sackd` on the login node puts the caller's passwd and group entries into it, and slurmctld sets the uid on the user's associations before it processes the request.
- **db:** slurmdbd resolves user names itself only for its own checks (admin levels, coordinators, a user changing their default account); with `clientIds` it learns the uids from tokens. sind gives the db node the accounts in `local` and `nssSlurm`.
- **Workers:** with `nssSlurm` and `clientIds`, a managed worker has no Linux accounts. Before it creates any node, sind refuses a local sind-node image from before identity modes, one whose labels lack `sind.libjwt.version`: such an image has neither nss_slurm nor auth/slurm, and is usually a cached official tag that docker reuses without `--pull`, so the error says to pull a current one with `--pull` (or to rebuild a local build). `sind create cluster` checks the images of the managed workers, and with `clientIds` of every managed node, unless it pulls them; `sind create worker` checks the new workers' image. On each managed worker, sind then checks that the image has nss_slurm (`ldconfig -p`, or `/usr/lib64/libnss_slurm.so.2`) and fails `sind create cluster` or `sind create worker` with the image name if not, then puts `slurm` first on the `passwd` and `group` lines of `/etc/nsswitch.conf`. nss_slurm answers only for the job's user and groups, from the job credential, and only to processes inside a job step; sshd, prolog, epilog and health checks run outside one, so SSH as a user to a worker fails by design. No `/etc/nss_slurm.conf` is needed: the hostname is the Slurm node name and the spool directory is the default.
- **clientIds:** sind writes `slurm.key` (1024 random bytes, `slurm`-owned, mode `0600`) to the config volume, creates no munge volume or key, masks `munge.service` from the node entrypoint (`ln -sf /dev/null /etc/systemd/system/munge.service` before systemd starts) and waits for no munge, and enables `sackd` on the submitter like a Slurm daemon. `slurmdbd.conf` gets `AuthType=auth/slurm` and `AuthInfo=use_client_ids`, each unless `slurm.slurmdbd` sets it. Root's client commands on the other nodes get their tokens from the SACK service of slurmctld, slurmdbd or slurmd.
- **Every node, every mode:** root and SlurmUser stay local; the `slurm` user needs the same uid on every node, which the image ensures. Unmanaged nodes (unmanaged workers, db and api nodes) get the Linux accounts as with `local`, as sind does not manage their Slurm. `nssSlurm` and `clientIds` need a managed cluster.
- The `slurm.conf` parameters are each set unless `slurm.main` sets it. A value `slurm.main` sets must list sind's, or validation fails, as the mode would not work without it: `LaunchParameters` must list `enable_nss_slurm`, and with `clientIds` `AuthInfo` must list `use_client_ids`, `AuthType` be `auth/slurm` and `CredType` `cred/slurm`, with or without their type prefix, as Slurm takes them, and `enable_nss_slurm` in any case.
- The mode is stored as the `sind.identity` label, so `sind create worker` sets up new workers the same way.
- slurmctld checks a partition's `AllowGroups` with local lookups only: with `clientIds`, `controllerUsers: true` gives the controllers the users and groups for it. sind does not parse `slurm.main` for `AllowGroups`.

### API Node

An `api` node runs slurmrestd, Slurm's REST API daemon, with JWT authentication:

```yaml
nodes: [controller, db, api, worker: 2]
```

- The container is `<realm>-<cluster>-api` with hostname `api`; it gets the defaults and per-node parameters like any node, but not `count` or `backupController`. Its mounts are the submitter's: `/etc/slurm` and `/etc/munge` read-only (no munge with identity `clientIds`), the data, `/home` with `users`, `/cvmfs` with `storage.cvmfs` and its journal directory at `/var/log/journal` with `monitoring`. It gets the cluster users like the nodes that are neither worker nor controller: in `local` and `nssSlurm`, not in `clientIds`; slurmrestd itself needs none.
- The API is at `http://api.<cluster>.<realm>.sind:6820`, for the SSH relay, the nodes of the cluster and the host (with host DNS, see Host DNS Resolution); containers joined to the cluster network reach it at its address, which `sind get node api -o json` has. sind publishes no host port. Every account of the host and every job on the nodes reaches it, so a token is all that guards it: a token of root runs root jobs, which write to the data directory on the host. The docs therefore keep tokens out of command lines (`curl -H @<(echo "X-SLURM-USER-TOKEN: $TOKEN")`, as `/proc/<pid>/cmdline` is readable by every user) and use a short `lifespan`.
- sind enables the unit Slurm ships, `slurmrestd.service`, in Phase 4, alongside slurmctld and slurmd: it runs slurmrestd as the user `slurmrestd` (slurmrestd refuses root and SlurmUser) with `SLURM_JWT=daemon`, listening on `:6820`. sind waits until the unit is active and the port accepts connections. slurmrestd loads the `/slurmdb/` endpoints only when `slurm.conf` sends accounting to slurmdbd, i.e. with a managed db node.
- Before that, on each managed api node, sind checks that the image has `slurmrestd` and its unit, and fails `sind create cluster` with the image's name if not. The sind-node images ship it from Slurm 26.05 on (see Generic Image); the 25.11 images fail this check.
- slurmrestd unshares its System V IPC namespace and its file descriptor table when it starts, and exits when it cannot: a container denies `unshare`, as Docker's default seccomp profile allows it only with `CAP_SYS_ADMIN`. sind therefore adds the drop-in `/etc/systemd/system/slurmrestd.service.d/sind.conf` with `Environment=SLURMRESTD_SECURITY=disable_unshare_sysv,disable_unshare_files` and reloads systemd, in the setup step after the check. This isolates no less: the container has an IPC namespace of its own, and systemd starts slurmrestd with a file descriptor table of its own.
- **JWT:** sind writes `jwt_hs256.key`, 32 random bytes as Slurm's JWT guide creates it, to the config volume, owned by `slurm` with mode `0600` (slurmctld refuses a key that others can read). `slurm.conf`, and `slurmdbd.conf` with a managed db node, get `AuthAltTypes=auth/jwt` and `AuthAltParameters=jwt_key=/etc/slurm/jwt_hs256.key`, with identity `clientIds` followed by `,use_jwt_client_ids`, each unless `slurm.main` (or `slurm.slurmdbd`) sets it. An `AuthAltTypes` there must list `auth/jwt`; an `AuthAltParameters` there is taken as written, e.g. to test a JWKS setup (`jwks=…`), and then sind's key is unused. slurmdbd has no default key path, so a `slurm.slurmdbd` that sets `AuthAltParameters` without `jwt_key=` or `jwks=` keeps slurmdbd from starting.
- **Two checks per request:** slurmrestd holds no key and looks no user up; it passes the caller's token (`X-SLURM-USER-NAME`, `X-SLURM-USER-TOKEN`) on with each RPC. slurmctld (for `/slurm/`) or slurmdbd (for `/slurmdb/`) checks the signature and expiry with the key, the same in every identity mode, and then resolves the user: from the token's identity claims when `use_jwt_client_ids` is set and they are complete, otherwise by looking the name up in its own node's `/etc/passwd`.
- **Tokens:** `scontrol token username=USER [lifespan=SECONDS]`, run as root (`sind exec -u root`), prints `SLURM_JWT=<token>`; such a token carries only the user name (`sun`). `sind get auth-key --type jwt` exports the key, so that tooling can sign tokens of its own (HS256), with any lifespan, also while slurmctld is down. Such a token can also carry the identity: `uid`, `gid` and `id` with `name` (equal to `sun`), a non-empty `gecos`, `dir`, `shell` and `gids` or `groups`. Whoever holds the key can sign a token for any user, root included.
- **Identity modes:** in `local` and `nssSlurm` the controller and the db node have the users, so tokens from `scontrol token` work for every user. In `clientIds` they don't: root's tokens work everywhere, a user's only with identity claims, or with `controllerUsers: true` for the `/slurm/` endpoints. This is why sind sets `use_jwt_client_ids` there, the JWT counterpart of sackd's tokens. Slurm 26.11.0 to 26.11.2 have a bug here: slurmctld takes a job from slurmrestd with a user's token that it cannot resolve, with uid `NO_VAL` (4294967294), instead of refusing it. slurmrestd sends the job without a uid, and `_valid_id` checks the job's uid for `NO_VAL` before it sets the uid of the token.
- `sind get cluster` and `sind get node` list slurmrestd on a managed api node, and `sind get clusters` counts it in `NODES (S/C/D/A/W)`.
- `managed: false` on the api node of a managed cluster makes it a bare node, labelled `sind.managed=false`, for testing your own slurmrestd provisioning: sind starts no slurmrestd and sets up no JWT. In an unmanaged cluster the api node is a bare node like the others.

## Docker Resources

### Per-Cluster Resources

| Type | Name Pattern | Example (`sind create cluster dev`) |
|------|--------------|------------------------|
| Network | `<realm>-<cluster>-net` | `sind-dev-net` |
| Controller | `<realm>-<cluster>-controller` | `sind-dev-controller` |
| Backup controller | `<realm>-<cluster>-controller-backup` | `sind-dev-controller-backup` |
| Db | `<realm>-<cluster>-db` | `sind-dev-db` |
| Api | `<realm>-<cluster>-api` | `sind-dev-api` |
| Submitter | `<realm>-<cluster>-submitter` | `sind-dev-submitter` |
| Worker | `<realm>-<cluster>-worker-<N>` | `sind-dev-worker-0` |
| Config volume | `<realm>-<cluster>-config` | `sind-dev-config` |
| Munge volume (not with identity `clientIds`) | `<realm>-<cluster>-munge` | `sind-dev-munge` |
| Data volume | `<realm>-<cluster>-data` | `sind-dev-data` |
| State volume (backup controller only) | `<realm>-<cluster>-state` | `sind-dev-state` |
| Home volume (`users` only) | `<realm>-<cluster>-home` | `sind-dev-home` |
| Config helper (temporary, managed clusters only) | `<realm>-<cluster>-config-helper` | `sind-dev-config-helper` |
| Munge helper (temporary, not with identity `clientIds`) | `<realm>-<cluster>-munge-helper` | `sind-dev-munge-helper` |
| Journal helper (temporary, `monitoring` only) | `<realm>-<cluster>-journal-helper` | `sind-dev-journal-helper` |

The helpers mount the config and munge volumes while `sind create cluster` writes the Slurm configuration and the munge key into them, and the realm's journal volume while it makes the nodes' journal directories, using the controller's image, and are removed once they are done. A config or munge helper that Docker does not remove fails the create, whose rollback removes it with the rest. They carry the `sind.realm` and `sind.cluster` labels, so `sind delete cluster` removes one that an interrupted create left behind (`docker ps -a`). They carry no `sind.role`, which tells them from nodes: `sind get clusters`, `get cluster`, `get nodes`, `get node`, `get auth-key` and the power commands leave them out, so a cluster of which only a helper is left shows as `empty` with no nodes.

### Global Resources (Mesh)

| Type | Name Pattern | Example | Image |
|------|-------------|---------|-------|
| Mesh network | `<realm>-mesh` | `sind-mesh` | — |
| DNS container | `<realm>-dns` | `sind-dns` | `coredns/coredns:1.15.0` |
| SSH container | `<realm>-ssh` | `sind-ssh` | sind's default node image (runs `sleep infinity`) |
| SSH volume | `<realm>-ssh-config` | `sind-ssh-config` | — (keys copied in through `<realm>-ssh` before it first starts) |

The mesh images do not follow `defaults.image`: the relay needs the `ssh` client of sind's own node image, which custom images need not have. CoreDNS is pinned to a release (`mesh.DNSImage()`); bump `dnsImage` in `pkg/mesh` by hand. `--pull` pulls the mesh images when `sind create cluster` creates the mesh containers; an existing mesh keeps its containers, and their images, until the realm's last cluster is deleted. `CleanupMesh` also removes a `<realm>-ssh-keygen` container, the key helper of earlier sind versions, if one is left over.

### Monitoring Stack

A realm with a monitored cluster has one monitoring stack (see Monitoring):

| Type | Name Pattern | Example | Image |
|------|-------------|---------|-------|
| Grafana container | `<realm>-grafana` | `sind-grafana` | `grafana/grafana:13.4.1` |
| Prometheus container | `<realm>-prometheus` | `sind-prometheus` | `prom/prometheus:v3.17.0` |
| Loki container | `<realm>-loki` | `sind-loki` | `grafana/loki:3.7.11` |
| Alloy container | `<realm>-alloy` | `sind-alloy` | `grafana/alloy:v1.23.0` |
| Data volumes | `<realm>-<service>` | `sind-grafana`, `sind-prometheus`, `sind-loki`, `sind-alloy` | — |
| Journal volume | `<realm>-journal` | `sind-journal` | — (a directory `<cluster>/<node>` per monitored node) |

The names have two parts, so they never equal a cluster's `<realm>-<cluster>-<type>` resources, and no cluster name has to be reserved. A service's container and its data volume share a name, so sind inspects containers with `docker inspect --type container` (`docker.Client.InspectContainers`), which never returns the volume of a missing container. The images are pinned constants in `internal/observability` (`GrafanaImage`, `PrometheusImage`, `LokiImage`, `AlloyImage`), each bumped on its own by hand; they do not follow `defaults.image`. Grafana must be the standard image: its Prometheus and Loki datasources ship only in the standard image's bundled plugins, which the `-slim` image would download at start, and it is the only one of the four with `curl`, which sind runs there to reach the others. A create that makes the stack pulls its images in Phase 2 with the node images; an existing stack keeps its containers, and their images, until it is removed or recreated (see Monitoring).

### Realm Lock

| Type | Name Pattern | Example | Image |
|------|-------------|---------|-------|
| Configuration-only network | `<realm>-lock` | `sind-lock` | — |

The network exists only while a sind command changes the realm: it is the realm lock's part on the Docker daemon (see Realm Advisory Locking). It is not part of the mesh, `sind get networks` leaves it out, and it has no `sind.cluster` label, so cluster discovery and `sind delete cluster --all` do not see it.

### Defaults

The default realm is `sind` and the default cluster name is `default`, resulting in prefixes like `sind-default-*`.

## Volume Mounts

| Volume | Mount Point | Controller | Db | Api | Worker | Submitter |
|--------|-------------|------------|----|-----|---------|-----------|
| `<realm>-<cluster>-config` | `/etc/slurm` | rw | ro | ro | ro | ro |
| `<realm>-<cluster>-munge` | `/etc/munge` | ro | ro | ro | ro | ro (not with identity `clientIds`) |
| `<realm>-<cluster>-data` | `/data` | rw | rw | rw | rw | rw |
| `<realm>-<cluster>-state` | `/var/spool/slurmctld` | rw (backup controller pairs only) | — | — | — | — |
| `<realm>-<cluster>-home` | `/home` | rw | rw | rw | rw | rw (`users` only) |
| `cvmfs` plugin volume or host `/cvmfs` | `/cvmfs` | ro | ro | ro | ro | ro (`storage.cvmfs` only) |
| `<realm>-journal`, subpath `<cluster>/<node>` | `/var/log/journal` | rw | rw | rw | rw | rw (`monitoring` only) |
| tmpfs | `/tmp` | per-node | per-node | per-node | per-node | per-node |

### Mount Options

SELinux relabeling (`:z`) is not used because containers run with `--security-opt label=disable`. This avoids expensive recursive relabeling of bind-mounted host directories, and lets systemd (PID 1) write to its cgroups, which SELinux denies a `container_t` process unless a host admin turns on the `container_manage_cgroup` boolean.

The cost: on a Docker daemon with SELinux labelling enabled (`selinux-enabled`, the default of Fedora's moby-engine), every node runs unconfined, as `spc_t` instead of `container_t`, whatever its data backend, so SELinux no longer separates the nodes from the host. A daemon without labelling confines no container either way. A `securityOpt` such as `label=type:...` cannot restore the labelling: Docker gives `disable` precedence.

Container mount flags:
```
-v <realm>-<cluster>-config:/etc/slurm:rw     # controller
-v <realm>-<cluster>-config:/etc/slurm:ro     # all others
-v <realm>-<cluster>-munge:/etc/munge:ro      # all nodes, not with identity clientIds
--mount type=volume,source=<realm>-<cluster>-data,target=/data  # all nodes, data volume
--mount type=bind,source=/host/dir,target=/data  # all nodes, data on a host directory
-v <realm>-<cluster>-state:/var/spool/slurmctld:rw  # both controllers of a backup pair
-v <realm>-<cluster>-home:/home:rw            # all nodes, users only
--mount type=volume,volume-driver=cvmfs,source=cvmfs,target=/cvmfs,readonly     # storage.cvmfs: plugin
--mount type=bind,source=/cvmfs,target=/cvmfs,readonly,bind-propagation=rslave  # storage.cvmfs: host
--mount type=volume,source=<realm>-journal,target=/var/log/journal,volume-subpath=<cluster>/<node>  # monitoring
--tmpfs /tmp:rw,nosuid,nodev,size=256m     # tmpSize
--tmpfs /run:exec,mode=755,size=64m        # systemd runtime, volatile journal
--tmpfs /run/lock                          # systemd lock files
```

Resource flags, for the default `cpus: 1` and `memory: 512m`:
```
--cpus 1 --memory 512m
--memory-swap 512m                         # no swap
--shm-size 256m                            # /dev/shm: half the memory
```

### Data Mount

By default, all nodes mount the cluster's Docker volume `<realm>-<cluster>-data` as `/data`, so without a choice of the user no node writes to a file of the host. Before v0.20.0 the default was the working directory. Docker creates the volume with the mode of the image's directory, where only root can write, so on a cluster with users the setup of the controllers sets mode `1777` on it.

The `--data` flag, else `SIND_DATA`, controls the mount source:
- `--data .` — bind-mount the current working directory
- `--data /path` — bind-mount a specific host directory
- `--data volume` (default) — use the Docker volume, mounted with `--mount` as the host directory is, so that a mount point with a colon, which `-v` would split at, works

When a YAML config sets `storage.dataStorage.type` or `hostPath`, the config takes precedence over
`--data`; a config that sets only `mountPath` keeps the source `--data` gives.

When the resolved host directory is `/` or the user's home directory (`$HOME`), `sind create
cluster` prints a `Warning:` on stderr and goes on: every node mounts it read-write, which is
usually an accident, a create run there with `--data .`.

Docker has no option that maps the IDs of a bind mount, and the nodes have no user namespace, so
root in a node is root in the shared directory. sind therefore adds a cluster user with the IDs of
the account that creates the cluster, and `enter` and `exec` run as this user by default (see
Users): a job that it submits writes files that belong to the account on the host. Root in a node
(`--user root`, `sind ssh`) still writes files of root.

The resolved host path is stored on each container as the `sind.data.hostpath` label (empty with
the data volume), and the mount point as the `sind.data.mountpath` label, so that
dynamically added workers (`sind create worker`) inherit the same mount, and `sind get cluster`,
`enter` and `exec` use the same mount point. A relative `hostPath` from the config is resolved
against the directory `sind create cluster` runs in; `pkg/cluster` resolves it the same way for
library callers, so that Docker never reads it as a named volume.

The bind mount uses `--mount`, not `-v`: with `-v`, Docker creates a missing source directory,
empty and owned by root, while `--mount` fails, so a mistyped `--data` or a `hostPath` that does
not exist yet fails `sind create cluster` (or `sind create worker`) instead. Docker reads the
`--mount` value as a CSV record, so sind quotes a field whose path contains a comma or a quote.
The directory is resolved on the Docker host, which sind assumes is the machine it runs on: with a
Docker daemon elsewhere, such as a CI job container that shares the host's Docker socket, use
`--data volume`.

In the config, `type: hostPath` bind-mounts `hostPath` and `type: volume` uses the data volume and
ignores `hostPath`; a `hostPath` without `type` means `hostPath`.

### CVMFS Mount

`storage.cvmfs: true` mounts CVMFS read-only at `/cvmfs` on every node. Repositories mount on
demand when first accessed, as on a bare-metal client with autofs. Neither backend needs extra
container privileges. `sind create cluster` picks the backend once, in parallel with the other
preparation, and logs it:

1. **Volume plugin**, when an enabled Docker volume plugin named `cvmfs` (`cvmfs:latest` in
   `docker plugin ls`) is installed:
   ```
   --mount type=volume,volume-driver=cvmfs,source=cvmfs,target=/cvmfs,readonly
   ```
   The plugin runs its own CVMFS client. All clusters share the `cvmfs` volume, so sind never
   removes it.
2. **Host bind mount** otherwise, a slave of the Docker host's `/cvmfs`:
   ```
   --mount type=bind,source=/cvmfs,target=/cvmfs,readonly,bind-propagation=rslave
   ```
   A lookup inside a container reaches the host's autofs, and the repository it mounts
   propagates into the containers, as do autofs idle unmounts. Docker accepts `rslave` only when
   the host's `/cvmfs` is on a `shared` or `slave` mount (`findmnt -o TARGET,PROPAGATION /cvmfs`),
   the default on systemd hosts.

For the host bind mount, sind first runs `true` in a throwaway container of the controller image
with that mount. With neither backend available (no plugin, and a Docker host without `/cvmfs` or
with a `private` one), `sind create cluster` fails before creating any node, with Docker's error
and a hint to install CVMFS on the Docker host or the `cvmfs` volume plugin.

The backend is stored on each container as the `sind.cvmfs` label, so `sind create worker` mounts
CVMFS the same way without detecting it again, and `sind get cluster` lists `/cvmfs` under
`MOUNTS`.

Running the CVMFS client inside the nodes, e.g. to test the configuration management that
provisions it, is a different use case: it needs `capAdd: [SYS_ADMIN]` and `devices: [/dev/fuse]`
on those nodes instead (see Node Parameters).

### Container Labels

sind applies labels to containers for filtering and metadata:

| Label | Example | Description |
|-------|---------|-------------|
| `sind.realm` | `sind` | Realm namespace |
| `sind.cluster` | `dev` | Cluster name |
| `sind.role` | `worker` | Node role |
| `sind.managed` | `true` | Whether sind manages Slurm on the node: `false` for unmanaged workers, db and api nodes and for every node of an unmanaged cluster. Nodes created before this label existed count as managed. |
| `sind.slurm.version` | `25.11.10` | Slurm version; empty for an unmanaged cluster |
| `sind.data.hostpath` | `/home/user/project` | Resolved data mount host path; empty with the data volume |
| `sind.data.mountpath` | `/shared` | Data mount point, `/data` by default |
| `sind.cvmfs` | `hostPath` | How the node mounts CVMFS: `volume` (plugin) or `hostPath` (host `/cvmfs`); empty without `storage.cvmfs` |
| `sind.users` | `alice:1000:1000 bob:2001:3000` | The cluster users, space-separated `name:uid:gid` entries (gid of the primary group); empty without `users` |
| `sind.data.user` | `alice` | The cluster user that is the host's user on a cluster that shares a host directory, the default user of `enter` and `exec`; empty for none |
| `sind.groups` | `alice:1000 hpc:3000:carol` | The cluster groups, private groups included, space-separated `name:gid` entries with `:member+member...` for supplementary members; empty without `users` and `groups` |
| `sind.identity` | `clientIds` | The identity mode: `local`, `nssSlurm` or `clientIds` |
| `sind.monitoring` | `true` | Whether the node's cluster is monitored: `true` or `false`. For listings and filters only: what decides is the node's mount of the realm's journal volume, which an image cannot forge (see Monitoring) |

Every node container gets each of these labels, with an empty value where there is nothing to
record. Docker merges the image's labels into the container's, so a label sind left out could come
from the image: an image labelled `sind.data.hostpath=/` would otherwise make `sind create worker`
bind-mount the host's root directory on a cluster that uses the data volume. Nodes created by
earlier sind versions lack some of the labels; sind reads a missing label like an empty one. On
such a node, a label of the image shows through, so `enter` and `exec` take `sind.data.user` only
when `sind.users` lists it, and `sind create worker` refuses a data, CVMFS,
users, groups or identity label of the controller that is not empty and has the image's value,
unless the controller's mounts, which an image cannot set, agree with it: the data directory or
volume at the data mount path, CVMFS at `/cvmfs`, the home volume for users and groups, and the
munge volume for every identity mode but `clientIds`. So an image made from a sind node with
`docker commit`, which has the node's own labels, still gets new workers.

Every node container, the mesh's DNS and SSH containers, and every network and volume but the realm lock also carry Docker Compose labels (`com.docker.compose.*`), so Compose-aware tools group them. The project is `<realm>-<cluster>` (`<realm>-mesh` for the mesh). A container's service is its role (`dns` or `ssh` in the mesh) and its container number is 1, N+1 for `worker-N` and 2 for `controller-backup`; networks and volumes name themselves `net`, `mesh`, the volume type (`config`, `munge`, `data`, `state`, `home`) or `ssh-config`.

The monitoring stack's containers carry only the Compose labels of the mesh's project, `<realm>-mesh`, with their service (`grafana`, `prometheus`, `loki`, `alloy`) and container number 1, like the DNS and SSH containers, and `sind.observability.version`, the fingerprint of the stack sind created them with (see Monitoring). They have no `sind.realm`: a container with it and without `sind.cluster` counts as another cluster to `hasOtherClusters`, so the stack would keep the mesh, and itself, after the last cluster is deleted, and `sind get realms` would list a realm that has only a stack. The stack's volumes and the journal volume carry `sind.realm` and the Compose labels of `<realm>-mesh`, naming themselves after their service or `journal`.

### Enter and Exec

`sind enter` and `sind exec` run commands directly inside the target container via `docker exec`
with the working directory set to the data mount point (`/data` by default). This means commands operate on the shared data mount.
They run as root, or as the user that the label `sind.data.user` names: on a cluster that shares a
host directory, the cluster user with the IDs of the account that created the cluster.
With `--user USER` they run as that cluster user (`docker exec -u USER`) in its home directory,
`/home/USER`, which is shared too (see Users). `--user root` runs as root in the data mount point.
Commands that need root, such as `scontrol update`, name it: sind ui runs them as
`sind exec -u root`.

`docker exec` always gets `-i`. `enter` adds `-t` when stdin is a terminal, for the login shell. `exec` adds `-t` only when stdin and stdout are both terminals, the rule of `sind ssh` (see sind ssh Implementation): `sind exec -- top` and `sind exec -- srun --pty bash` then get a pseudo-terminal, while output that a script captures or redirects keeps its line endings and its separate stderr.

`sind ssh` continues to use the SSH relay container, for a login through the node's sshd. Its ssh client runs in the relay container, so port forwarding (`-L`, `-R`, `-D`) and the files that options name (`-i`, `-F`) are the relay's; forwarding to the host goes through the exported `ssh_config` (see User SSH Client Integration).

## Networking

### Cluster Network

Each cluster has an isolated Docker bridge network:
- Name: `<realm>-<cluster>-net`
- Nodes can reach each other by container hostname

Nodes join it with gateway priority 1 (`--network name=<realm>-<cluster>-net,gw-priority=1`, Docker 28+), ahead of the mesh network's 0. Docker makes a container's hostname a DNS name on every user-defined network it joins, so the mesh holds `controller`, `db` and `worker-N` once per cluster of the realm. The embedded DNS answers a name from the first of the container's networks that knows it, ordered by gateway priority and then by network name. With the priority, the short names Slurm uses resolve to the node's own cluster whatever the cluster is called; without it, a cluster whose network name sorts after `<realm>-mesh` (`test`, `prod`) would resolve `controller` to the controllers of every cluster in the realm. A name the cluster lacks, such as `db` without a db node, still falls through to the mesh and resolves to another cluster's node. The cluster network is also the nodes' default gateway. `docker create` attaches a node to both networks, the cluster network first, as its network mode (`--network name=<realm>-<cluster>-net,gw-priority=1 --network <realm>-mesh`); Docker joins both when the container starts, as it would a network connected between create and start, so no `docker network connect` is needed.

### Mesh Network

All nodes of a realm also join its shared mesh network, which carries the realm's DNS server and SSH relay:

| Event | Result |
|-------|--------|
| First cluster created | Creates `sind-mesh` network, starts `sind-dns` and the SSH relay `sind-ssh` |
| Subsequent clusters | Connects cluster nodes to `sind-mesh`, updates DNS |
| Cluster deleted | Disconnects cluster nodes, updates DNS (unless it is the last cluster) |
| Last cluster deleted | Removes the monitoring stack's containers and volumes, if any, then `sind-dns` and `sind-ssh`, detaches any other container from `sind-mesh` and removes it |

The mesh does not route traffic between clusters by DNS name: the mesh DNS records point at cluster network addresses, which the SSH relay (on every cluster network) and the host reach, but the nodes of other clusters do not, as Docker isolates bridge networks from each other. Nodes of different clusters reach each other on the mesh by container name (`sind-dev-controller`).

### External Containers

Containers outside sind, such as kind nodes, reach a realm's nodes by joining its networks: the mesh, for the DNS server, and every cluster network, for the addresses DNS answers with. `sind connect container CONTAINER...` attaches them to all of them, the mesh first, and skips the networks a container already joins; `sind disconnect container CONTAINER...` detaches them from every network of the realm, the mesh last. Both take the realm lock, so that no cluster network appears meanwhile, print nothing on success, and fail for a container that does not exist or is sind's own, in this realm or another: it has the `sind.realm` label, as nodes do, or the Compose labels of a realm's mesh project (`<realm>-mesh`, with a valid realm name) with the service `dns`, `ssh` or one of the monitoring stack's, and the name sind gives that service in the realm (`<realm>-dns`, `<realm>-ssh`, `<realm>-prometheus` and the like), as the mesh's and the stack's containers have no `sind.realm`. The name keeps out a user's Compose project of the same name, such as `service-mesh`, whose containers Compose names `<project>-<service>-N`. `cluster.Connectable` and the completion of `sind connect container` leave them out by the same test.

sind keeps no list of them: an external container is any container on the mesh network that is not sind's own (`cluster.ExternalContainers`), whether `sind connect container` or `docker network connect` put it there. `sind create cluster` connects them to the new cluster network right after the SSH relay; a container that cannot be connected is a warning, not a failed create. Deleting a cluster network or the mesh detaches whatever is still attached, stopped containers included, so external containers never block a delete and still start afterwards.

So external containers are connected to the clusters created while the realm has a cluster, that is, while its mesh exists. Deleting the realm's last cluster with `sind delete cluster` takes the mesh with it, and with it what made them external containers: sind then writes a `Warning:` to stderr that names the detached containers and the `sind connect container` command that attaches them to a cluster created later. When the removal of the mesh fails, it still names those that the removal detached before it failed, as a retry no longer finds them on the mesh, and all of them when it cannot list the mesh to tell. `sind delete cluster --all` and `sind delete realm`, which delete everything on purpose, detach them without a warning. sind keeps no state to connect them again on its own; a new mesh may also have another DNS address, which a CoreDNS forward to the old one (`sind get coredns-config`) then misses.

### DNS

The `sind-dns` container (CoreDNS) names every node of the realm, for the SSH relay and host-side resolution, using a realm-aware zone:

```
<realm>.sind:53
```

Records follow the pattern:
```
<node>.<cluster>.<realm>.sind → container IP
```

Nodes are configured with:
```
--dns <sind-dns-ip>
--dns-search <cluster>.<realm>.sind
```

The DNS container's address is pinned for the life of the mesh (see Host Reboot and Docker Daemon Restart). `sind get mesh` reports it, so DNS servers outside sind, such as the CoreDNS of a kind cluster on the same host, can forward the `<realm>.sind` zone to it.

The DNS container is lightweight and does not run systemd/sshd.

A realm with a monitoring stack also has `grafana.<realm>.sind`, `prometheus.<realm>.sind` and `loki.<realm>.sind`, at the services' mesh addresses: the stack runs on the mesh only (see Monitoring).

sind keeps the records in the Corefile's `hosts` block and writes them when it creates or deletes nodes, and when `sind power on`, `reboot` and `cycle` start nodes, as a node can get another address on each start. The `hosts` block sets `ttl 1`, the least the plugin takes, in place of its default of an hour: the host's systemd-resolved (see Host DNS Resolution) caches an answer for its TTL, and would keep a started node's old address. Docker's embedded DNS, which the nodes and the relay ask first, does not cache, and the Corefile has no `cache` plugin. Reading the records back takes the lines of the block that start with an IP address, so the `ttl` option is not one, and a Corefile of an earlier sind, without it, gets it on the next write. Both server blocks log errors only (`errors`), not each query (`log`): the DNS container lives as long as the mesh and answers every lookup of the nodes, the relay and the monitoring stack, and sind sets no `--log-opt` for it, as the options depend on the daemon's log driver. The server block for the zone has the `file` plugin after `hosts`, with a zone file `/zone.db` that holds only an SOA record (TTL and minimum 0, so the answer is not cached): CoreDNS's `hosts` plugin has no SOA and answers `SERVFAIL` for a name it lacks, which resolvers retry and report as a temporary failure, while `file` answers `NXDOMAIN`. A name that exists keeps `hosts`' answer, also for a type it has no record of (`AAAA`). Names with no record of their own, the zone's apex and `<cluster>.<realm>.sind`, answer `NXDOMAIN` too, as the zone file knows no names below the apex; nothing looks them up. Every write of the Corefile writes the zone file too, so a DNS container of an earlier sind gets it on the next update. A running CoreDNS reloads the Corefile on `SIGUSR1` (`docker kill -s USR1`), without dropping queries; a stopped DNS container is started instead. The write and the reload ignore Ctrl+C and the `--wait` deadline, but not the 5-minute bound of a rollback, or outside one their own 5-minute bound (`internal/detach`), and so does the rewrite of `known_hosts`, which replaces the file in one step (`docker.Client.ReplaceFile`: a temporary file next to it, renamed over it once complete), so that a write cut short, even by a Ctrl+C that reaches the docker CLI directly, leaves the old file rather than an empty one. Each realm-wide file has one writer at a time (the realm lock); the Corefile and `known_hosts` updates run in parallel, as they live in different containers, except when a cluster is deleted from a mesh that stays: `known_hosts` then goes first (see `sind delete cluster`).

#### Host DNS Resolution

When systemd-resolved runs on the host and polkit lets the user change its per-link settings (`org.freedesktop.resolve1.set-dns-servers`, `set-domains` and `revert`), `sind create cluster` makes the mesh bridge (`br-` and the first 12 characters of the mesh network's ID) a resolver link:

```
resolvectl dns <bridge> <sind-dns-ip>
resolvectl domain <bridge> ~<realm>.sind default.<realm>.sind
```

`~<realm>.sind` is a routing domain: the host sends queries for `*.<realm>.sind` to the realm's CoreDNS, and the link does not become a default route for other queries. `default.<realm>.sind` is a search domain, which systemd-resolved tries for single-label lookups from any process on the host, so a bare `controller` resolves to the `default` cluster's controller; each realm with a mesh adds its own. The setup is best-effort: without systemd-resolved, the polkit authorization or the bridge interface, sind skips it with a debug log line. `sind doctor` checks the polkit policy. Deleting the realm's last cluster runs `resolvectl revert <bridge>` before it removes the mesh network, when polkit allows `revert` without a password, as create skipped the link otherwise. The CLI turns it on with `mesh.Manager.HostDNS`, which is off by default for library callers.

### Host Reboot and Docker Daemon Restart

sind sets no restart policy: nodes keep the power state `sind power` gave them, and after a host reboot or a Docker daemon restart the mesh containers and the nodes stay stopped. `sind get cluster` shows a stopped DNS container or relay with ✗. `sind power on` starts the realm's DNS container, then the relay, then the nodes, re-registers the nodes' DNS records, and reapplies host DNS; `sind create cluster` and `sind create worker` also start a stopped mesh, DNS first, and so do `sind delete cluster` and `sind delete worker` before they remove nodes from a mesh that stays: `known_hosts` is read and written with `docker exec` in the relay.

The monitoring stack has no restart policy either. `sind power on`, `reboot` and `cycle` start its stopped containers after the nodes, wait until it is ready and register its DNS names again; Alloy's configuration stays, as the nodes keep their container IDs. A monitored `sind create cluster` and `sind create worker` on a monitored cluster start it too, and so do `sind delete cluster` and `sind delete worker` of a monitored cluster before they sync Alloy. `sind get cluster` shows a stopped service with ✗, and `sind get monitoring` with its state.

The DNS container's address is fixed into every node's and the relay's `--dns` when Docker creates them, and Docker does not keep a stopped container's address: a container that starts first can take it. sind therefore pins the address. A new mesh network gets a user-configured subnet, as Docker accepts `--ip` only on such a network, with the subnet's lower half as its `--ip-range`, the range Docker takes the addresses of the nodes and the relay from. The DNS container is created with `--ip` at the subnet's last address before the broadcast address (`172.18.255.254` in `172.18.0.0/16`), which no other container gets, so it has that address again in whatever order the containers start. The mesh network records it in the label `sind.dns.ip`; a DNS container removed by hand is created again at that address.

sind lets Docker choose the subnet: it creates the mesh network without one, so that Docker takes a subnet from its default address pools that no other network and no route of the host uses, reads the subnet and gateway with `docker network inspect`, removes the network and creates it again with them and the range. A network created in between can take the subnet. Docker then refuses the mesh's, with `Pool overlaps with other one on this address space` or, since Docker's address allocator does not check a subnet that comes with an `--ip-range` ([moby#46756](https://github.com/moby/moby/issues/46756)), with `failed to allocate gateway (...): Address already in use` when it shares the other network's subnet and gateway, or with the bridge driver's `networks have overlapping IPv4`, and sind starts over with the subnet Docker picks next, five times at most. Picking a free subnet itself would mean repeating Docker's checks against the other networks and the host's routes, and `docker info` lists only the pools configured in `daemon.json`, not Docker's built-in ones. The price is three more Docker calls when a realm's mesh is created, and a moment in which the mesh network exists without the subnet pinned: an interrupted `sind create cluster` can leave it like that, and it then works like a mesh of earlier sind versions.

The range is half the subnet, and it has to hold every container but the DNS container that a bridge network can take (1,022, see Limits), besides the subnet's first address and the gateway: sind pins the address only in a subnet of `/21` or larger. Docker's stock pools always give one (`/16` and `/20`). With smaller pools (`default-address-pools` with a `size` above 21), and when the subnet was taken five times, the mesh network keeps the subnet Docker gave it, without a pinned address.

A mesh without a pinned address, such as one created by an earlier sind version, works as before; sind does not create it again. Started before anything else on the mesh, its DNS container gets its old address back: it was the first container on the mesh, and Docker hands out the lowest free address. When it gets another one, sind warns (`Warning:` on stderr) and names the containers that still use the old address; they resolve neither `*.<realm>.sind` names nor external names until their clusters are created again (the relay with the realm's mesh, after the last cluster is deleted, when the realm's next mesh pins the address).

### Limits

- Each cluster network and each mesh takes one network from Docker's default address pools, which a stock daemon fills at about 30 networks, shared with every other network on the host. `default-address-pools` in `daemon.json` gives hosts that run many realms or clusters smaller pools; with a `size` of 21 or less, the networks are still large enough for a mesh to pin its DNS address (see Host Reboot and Docker Daemon Restart). When the pools are used up, Docker refuses the network (`all predefined address pools have been fully subnetted`, or `could not find an available, non-overlapping IPv4 address pool` in older versions); sind returns that error wrapping `docker.ErrAddressPoolsExhausted`, with a pointer to `default-address-pools`.
- A Linux bridge has 1,024 ports and the kernel reserves port 0, so one Docker bridge network holds at most 1,023 containers; past that, Docker fails to connect one with `exchange full`. The mesh holds the DNS container, the relay and every node of the realm, a cluster network its nodes and the relay. `sind create cluster`, in its preflight check before it creates the cluster's network, volumes and nodes, and `sind create worker`, before it starts a stopped mesh or creates a worker, list the containers connected to the realm's mesh and to the cluster network in one `docker ps -a --filter network=<realm>-mesh --filter network=<realm>-<cluster>-net`, stopped ones too, as they take a port again when they start. They refuse nodes that would not fit, counting the DNS container and the relay where the network lacks them, with an error that names the network, the containers it has, the number the command adds and the limit (`ErrNetworkFull`). Host limits such as inotify instances and memory bind long before.
- The realm lock serializes the clients that share a daemon (several users of a host, CI jobs that share the host's Docker socket, other `XDG_STATE_HOME`s) through its part on the daemon, `<realm>-lock` (see Realm Advisory Locking). Go programs that call `state.LockRealm` without `LockOptions.Client` take only the file lock and are not serialized against other clients; a mesh network that such a client created between the check and the create counts as existing, so that the other client's failure handling never removes it, and sind reads its labels again, so that the DNS container gets the address that network pins. A lock left by a process that was killed on another host or in another container stays until it is removed by hand, as sind cannot tell whether that process still runs. Waiting clients take a freed lock in no particular order. Sharing a realm is safe, not isolated: `sind delete cluster --all` deletes every cluster of the realm, another user's or job's too, cluster names must differ, and each user's exported SSH configuration follows only that user's own commands. Independent jobs still use a realm each.

### SSH

The `sind-ssh` container provides SSH access to all cluster nodes. It runs sind's default node image with `sleep infinity` instead of systemd, on the mesh network, and joins each cluster network.

#### Global SSH Resources

| Resource | Purpose |
|----------|---------|
| `sind-ssh` container | SSH client for accessing nodes |
| `sind-ssh-config` volume | SSH keypair and known_hosts |

The `sind-ssh-config` volume contains:

| File | Description |
|------|-------------|
| `id_ed25519` | Private key (generated on first cluster creation) |
| `id_ed25519.pub` | Public key (injected into nodes) |
| `known_hosts` | Host keys of all nodes (updated dynamically) |

#### Lifecycle

| Event | Result |
|-------|--------|
| First cluster created | Creates `sind-ssh-config` volume and `sind-ssh` container, copies a new keypair into the volume through the container, starts it |
| Cluster created | Copies a new keypair into a `sind-ssh-config` volume that has no public key, as an interrupted first create leaves it |
| Node created | Collects sshd host key, appends to `known_hosts` |
| Node powered on | Adds the node's host key when `known_hosts` lacks it |
| Node deleted | Removes entry from `known_hosts` |
| Last cluster deleted | Removes `sind-ssh` container and `sind-ssh-config` volume |

#### Public Key Injection and Host Key Collection

When sind creates a node, it waits for sshd to start, then appends the public key from `sind-ssh-config` to root's `authorized_keys` and collects the host key that sshd serves, in the last step of the node's single setup `docker exec` (see Container Startup), as the cluster's setup waits for its slowest node. The node image ships no host keys, so each container generates its own on first boot and the pinned key identifies that node. The step runs these commands under `sh -e`, and it is the only step that writes to the setup's stdout:

```bash
docker exec <node> sh -c '... mkdir -p /root/.ssh
printf "%s\n" "$1" >> /root/.ssh/authorized_keys
chmod 700 /root/.ssh
chmod 600 /root/.ssh/authorized_keys
ssh-keyscan -t ed25519 localhost' sh "$pubkey"
```

The public key is an argument of the shell, not part of its script. The `localhost` field is dropped and the key is added to `known_hosts` with the node's DNS name:

```
controller.dev.sind.sind ssh-ed25519 AAAA...
worker-0.dev.sind.sind ssh-ed25519 AAAA...
```

#### User Access

sind configures SSH access for root and for the cluster users (see Users): the realm's key is in root's and in each user's `authorized_keys`. Anything beyond that (sudo, passwords, SSH keys for logins between nodes) is left to the user.

#### sind ssh Implementation

`sind ssh` executes SSH via the `sind-ssh` container:

```bash
sind ssh [SSH_OPTIONS] NODE [-- COMMAND [ARGS...]]
```

Internally:

```bash
docker exec -i [-t] sind-ssh ssh [SSH_OPTIONS] -- <node>.<cluster>.<realm>.sind [COMMAND [ARGS...]]  # -t only when stdin and stdout are terminals
```

The `--` ends ssh's options: ssh reads a word after the host that starts with `-` as an option, so without it `sind ssh worker-0 -- -oProxyCommand=…` would run a command in the relay container instead of on the node.

`-t` needs a terminal at both ends: through a pseudo-terminal, the output gets CRLF line endings and the remote stderr is merged into stdout, which would corrupt output that a script captures or redirects in an interactive shell.

SSH options are passed through verbatim, before or after the node. sind reads them as ssh's getopt does: an option that takes a value (`-B -D -E -F -I -J -L -O -P -Q -R -S -W -b -c -e -i -l -m -o -p -w`) takes the rest of its argument (`-p2222`, `-vL`) or else the next one. The node is the one argument before `--` that is neither an option nor an option's value. Another one is a usage error that names it: ssh would run `sind ssh worker-0 hostname` as `ssh worker-0 hostname`, but sind takes a remote command only after `--`. A `USER@` before the node becomes `-l USER` after the other SSH options. Examples:

```bash
sind ssh worker-0                           # interactive shell
sind ssh alice@worker-0                     # as cluster user alice
sind ssh worker-0.dev                       # node in dev cluster
sind ssh -v worker-0                        # verbose SSH
sind ssh worker-0 -- hostname               # run command
sind ssh -t worker-0 -- top                 # force TTY allocation
```

ssh runs in the relay container, so `-L`, `-R` and `-D` forward ports of the relay, which the host cannot reach, and `-i`, `-F` or `-E` name files in the relay. Port forwarding to the host uses the exported `ssh_config` instead (`ssh -F "$(sind get ssh-config)" -L 8080:localhost:80 controller.default.sind.sind`).

#### User SSH Client Integration

sind exports SSH configuration per realm to `$XDG_STATE_HOME/sind/<realm>/` (defaulting to `~/.local/state/sind/<realm>/`; a relative `XDG_STATE_HOME` is ignored, as the XDG Base Directory specification requires) for integration with the user's SSH client:

| File | Description |
|------|-------------|
| `ssh_config` | SSH config snippet |
| `id_ed25519` | Private key (copy from volume) |
| `known_hosts` | Host keys (copy from volume) |
| `lock` | The realm lock's file part (see Realm Advisory Locking) |

The generated `ssh_config` (for default realm `sind`; sind writes the state directory's absolute path, in double quotes with `%` doubled and `\` and `"` escaped, as ssh would otherwise split a path with a space and expand its `%` tokens; a line it cannot parse makes ssh reject the file, and with it every connection that includes it):

```
Host controller controller.* controller-backup controller-backup.* db db.* api api.* submitter submitter.* worker-*
    CanonicalizeHostname yes
    CanonicalDomains default.sind.sind sind.sind

Host *.sind.sind
    IdentitiesOnly yes
    IdentityFile "/home/user/.local/state/sind/sind/id_ed25519"
    UserKnownHostsFile "/home/user/.local/state/sind/sind/known_hosts"
    User root
    StrictHostKeyChecking yes

Host controller.default.sind.sind
    ProxyCommand docker exec -i sind-ssh bash -c 'exec 3<>/dev/tcp/controller.default.sind.sind/22; cat <&3 & cat >&3; kill $!'

Host worker-0.default.sind.sind
    ProxyCommand docker exec -i sind-ssh bash -c 'exec 3<>/dev/tcp/worker-0.default.sind.sind/22; cat <&3 & cat >&3; kill $!'
```

The first block enables short-name resolution for the default realm: `ssh controller` expands to `controller.default.sind.sind`, and `ssh controller.dev` expands to `controller.dev.sind.sind`. ssh looks the candidates up in the host's DNS, which knows them where sind has pointed systemd-resolved at the mesh DNS for `*.<realm>.sind`, and reads the config again for the name it found. The block applies only to host names shaped like a node's, the node names alone or followed by `.<cluster>`, so ssh does not look up every other host it connects to under the sind domains first; `CanonicalizeMaxDots` keeps its default, 1, as these names have at most one dot. Other realms get no such block; use full names such as `controller.dev.ci.sind` there. While a node of that name exists, its short name reaches it rather than a host of the same name on the user's network. Short names need that host DNS (systemd-resolved with the polkit authorization `sind doctor` checks): without it, ssh falls back to the bare name, which matches no `Host` block (`Could not resolve hostname controller`); full names still work.

The realm's block authenticates with sind's key only (`IdentitiesOnly yes`). ssh would otherwise offer the keys of the user's agent first, and the nodes' sshd ends the connection after `MaxAuthTries` (6) failed keys, so six agent keys would lock the user out; the nodes need not see those keys either.

Each node in the realm's `known_hosts` gets a `Host` block of its own with the relay's `ProxyCommand`, the node's name written into it. ssh substitutes `%h` into a `ProxyCommand` unquoted and runs it in a shell, and a wildcard `Host *.sind.sind` matches any name with that suffix, so a host name with shell syntax in it, e.g. from a git submodule URL, would have run in the user's shell and in the relay's bash (the CVE-2023-51385 pattern). A name in `known_hosts` that is not `<node>.<cluster>.<realm>.sind` with lowercase host name labels gets no block. The file is rewritten whenever a cluster or worker of the realm is created or deleted, as `known_hosts` is.

To find the path for a realm, use `sind get ssh-config`. Add to the **top** of `~/.ssh/config` (before any `Host` or `Match` blocks, as an `Include` after one belongs to that block, and as ssh uses the first value it gets for each option) for a single realm:

```
Include ~/.local/state/sind/sind/ssh_config
```

Or include all realms at once using a wildcard (supported by OpenSSH's `Include`):

```
Include ~/.local/state/sind/*/ssh_config
```

This allows direct use of standard SSH tools:

```bash
ssh controller.default.sind.sind
ssh worker-0.dev.sind.sind hostname
scp file.txt controller.dev.sind.sind:/tmp/
ssh -L 8080:localhost:80 controller.default.sind.sind   # port forwarding to the host
```

sind updates these files automatically when clusters or nodes are created/deleted, also after a `delete cluster` or `delete worker` that fails partway, and after a `power on`, `reboot` or `cycle` that started nodes, reading the private key and `known_hosts` from the relay container in one `docker exec`; a relay container that no longer exists means the realm has no cluster. `ssh.ExportConfig` replaces each file through a temporary file in the directory and a rename, `id_ed25519` and `known_hosts` before `ssh_config` (`ssh.ExportFiles`), so that a concurrent `ssh` never reads a truncated file or a `Host` block before its key; `ssh.RemoveExport` removes them. The operations of pkg/cluster do not export: a library caller that keeps an export runs `cluster.ExportSSHConfig` itself, which also removes the files when the relay container is gone. When the last cluster in a realm is deleted, `ssh_config`, `id_ed25519` and `known_hosts` are removed; the realm directory stays, as it holds the realm's `lock` file. The files are the invoking user's, so only that user's commands update them: in a realm shared with other clients of the daemon, their creates and deletes do not reach them.

## Monitoring

`monitoring: true` in the cluster config, or `sind create cluster --monitoring`, collects a managed cluster's Slurm metrics, its nodes' resource use and their journals into a monitoring stack that belongs to the realm: Grafana Alloy collects, Prometheus stores the metrics, Loki the logs, and Grafana shows them, as four containers on the realm's mesh network (`internal/observability`). The first monitored cluster creates the stack, the realm's last cluster takes it along with the mesh, and the monitored clusters of a realm share it. Clusters without the setting get no extra mounts, an unchanged `slurm.conf`, and in a realm without a stack no extra docker calls; in a realm with one they are not collected.

The setting is fixed for the cluster's life, like `managed`: the journal mounts and `slurm.conf` are made when the nodes are created. `sind create worker` takes it from the cluster, which is monitored when its controller mounts the realm's journal volume, and has no flag of its own. A config with `monitoring` fails to parse in sind versions before the key, as unknown keys are errors.

### Stack

| Service | Container | Port | Address | Memory | Data volume |
|---------|-----------|------|---------|--------|-------------|
| Grafana | `<realm>-grafana` | 3000 | pinned, DNS address - 1; `grafana.<realm>.sind` | `1g` | `<realm>-grafana` at `/var/lib/grafana` |
| Prometheus | `<realm>-prometheus` | 9090 | pinned, DNS address - 2; `prometheus.<realm>.sind` | `1g` | `<realm>-prometheus` at `/prometheus` |
| Loki | `<realm>-loki` | 3100 | pinned, DNS address - 3; `loki.<realm>.sind` | `1g` | `<realm>-loki` at `/loki` |
| Alloy | `<realm>-alloy` | 12345 | dynamic, no DNS name | `512m` | `<realm>-alloy` at `/var/lib/alloy/data` |

Images and names are listed under Docker Resources. Grafana, Prometheus and Loki take the addresses just below the mesh DNS container's (`mesh.ServiceIP`): like it, they lie in the upper half of the mesh subnet, outside the `--ip-range`, so no other container takes them while the stack is stopped. A mesh without a pinned DNS address (see Host Reboot and Docker Daemon Restart) gives them dynamic addresses, which sind registers again whenever it starts the stack. No port is published, so realms and CI jobs never compete for port 3000.

- **Alloy** runs `run /etc/alloy/sind.alloy --server.http.listen-addr=0.0.0.0:12345 --storage.path=/var/lib/alloy/data --disable-reporting`: it listens on the mesh, as its default `127.0.0.1` would hide `/-/ready` and `/-/reload`, and reports no usage. It runs as root (`--user 0:0`), in the host's cgroup namespace (`--cgroupns host`) with the host's `/sys/fs/cgroup` mounted read-only, so that its embedded cAdvisor reads the nodes' cgroups, and mounts the journal volume at `/var/log/sind`, whose journal files are `root:systemd-journal 0640` and whose directories it clears and removes; `--security-opt label=disable` exempts it from SELinux labeling, which would deny both. It needs no Docker socket.
- **Prometheus** runs with `--config.file=/etc/prometheus/sind.yml --storage.tsdb.path=/prometheus --storage.tsdb.retention.time=7d --storage.tsdb.retention.size=2GB --web.enable-remote-write-receiver`. It scrapes nothing itself: Alloy writes every series through the remote-write receiver.
- **Loki** runs `-config.file=/etc/loki/sind.yaml`, the image's single-process configuration with filesystem storage on its volume, plus the compactor's retention of 168 hours (the stock configuration keeps logs forever), `deletion_mode: disabled`, `log_level: warn` and no usage reports. Retention would also serve Loki's delete API (`POST /loki/api/v1/delete`), which takes its parameters from the query string, so that a web page could send it as a plain form; `deletion_mode: disabled` turns it off and leaves retention as it is.
- **Grafana** runs the standard image with its provisioning (`/etc/grafana/provisioning`): Prometheus and Loki as datasources with the fixed UIDs `sind-prometheus` and `sind-loki`, which the dashboards refer to, not editable; and a dashboard provider for the sind dashboards in the folder `sind`, with `allowUiUpdates: false` and `disableDeletion: true`, so they can be copied but not changed in place. The Slurm cluster dashboard is the home dashboard (`GF_DASHBOARDS_DEFAULT_HOME_DASHBOARD_PATH`). Dashboards refresh at most every 15 s, the shortest scrape interval (`GF_DASHBOARDS_MIN_REFRESH_INTERVAL=15s`): a faster refresh shows nothing new and only loads Grafana.

sind copies each service's configuration into its container with `docker cp` before the first start, as it does the Corefile. The dashboards are part of the sind binary, so a stack created by a newer sind gets that version's dashboards.

Grafana is open to whoever reaches it: there is no login to manage on a development stack. Its environment makes every visitor an anonymous org Editor, with no login at all, and keeps it from fetching anything:

```
GF_AUTH_ANONYMOUS_ENABLED=true
GF_AUTH_ANONYMOUS_ORG_ROLE=Editor
GF_AUTH_DISABLE_LOGIN_FORM=true
GF_AUTH_DISABLE_LOGIN=true                     # no password login: admin/admin is unusable
GF_AUTH_BASIC_ENABLED=false
GF_AUTH_DISABLE_SIGNOUT_MENU=true
GF_PLUGINS_PREINSTALL_DISABLED=true            # no plugin downloads at start: offline and pinned
GF_PLUGINS_PLUGIN_ADMIN_ENABLED=false
GF_PLUGINS_PUBLIC_KEY_RETRIEVAL_DISABLED=true
GF_ANALYTICS_REPORTING_ENABLED=false
GF_ANALYTICS_CHECK_FOR_UPDATES=false
GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES=false
GF_ANALYTICS_FEEDBACK_LINKS_ENABLED=false
GF_NEWS_NEWS_FEED_ENABLED=false
GF_SECURITY_DISABLE_GRAVATAR=true
GF_SNAPSHOTS_EXTERNAL_ENABLED=false            # no publishing to an external snapshot service
GF_UNIFIED_ALERTING_ENABLED=false              # no contact points or alert rules: sind provisions no alerts
```

An org Editor can use Explore and save dashboards, but cannot add or change datasources, create service accounts or their tokens, install plugins or change settings. Alerting is off, so there are no contact points or alert rules either: with alerting on, an Editor could add a webhook contact point and an alert rule that send query results to any address. Anyone who reaches the mesh acts as that Editor: local users of the host, jobs on the nodes, and web pages that a browser on the host opens, by the services' predictable addresses or by DNS rebinding, as no service of the stack checks the `Host` header. An Admin would let such a page point a new datasource at any address the Grafana container reaches and keep a service account token; an Editor without alerting cannot. Prometheus and Loki are unauthenticated on the mesh as well, so such a page reads what they hold, and writes without reading an answer: series through Prometheus's remote-write receiver, which takes a body without `Content-Type` as protobuf, and log lines through Loki's push API, which takes `text/plain` as protobuf. It can also stop Loki with `GET /ingester/shutdown` of the single-process target, which `sind get monitoring` then shows and `sind power on` repairs; Loki refuses deletes (`deletion_mode: disabled`). Browsers that enforce Local Network Access, such as Chrome from version 142, ask the user before a public page reaches such an address. With plugin preinstallation off, the Logs and Metrics Drilldown apps are absent; Explore remains.

From the host, Grafana is at `http://grafana.<realm>.sind:3000` when host DNS works (see Host DNS Resolution), otherwise at the address `sind get monitoring -o json` prints. For a Docker host reached over SSH, `ssh -L 3000:grafana.sind.sind:3000 devbox` (or the address) forwards it.

### Collection

sind generates Alloy's whole configuration from Docker state: the realm's node containers (with `sind.role`) that mount its journal volume, and the daemon's cgroup driver (`docker info`). It writes `/etc/alloy/sind.alloy` with `docker cp` and asks Alloy to reload it with `POST /-/reload`, through `curl` in the Grafana container, as Alloy's image has no `curl`; the endpoint returns Alloy's error where `SIGHUP` would only log it. Every sync rewrites the file whole, so no state is kept and nothing is left to repair after an interrupted command. Alloy reaches the nodes by container name (`sind-dev-controller`), which Docker's DNS resolves to their mesh addresses; the `*.<realm>.sind` names point at cluster network addresses that the mesh does not reach.

| Source | Alloy component | Target | Interval |
|--------|-----------------|--------|----------|
| Slurm metrics | `prometheus.scrape` per endpoint | `/metrics/jobs`, `/metrics/nodes`, `/metrics/partitions` and `/metrics/scheduler` on port 6817 of each managed controller | 30 s |
| Slurm users and accounts | `prometheus.scrape` | `/metrics/jobs-users-accts` on the same | 60 s |
| Slurm daemon health | `prometheus.exporter.blackbox` | slurmctld `/livez` and `/readyz` (6817) on managed controllers, slurmd `/readyz` (6818) on managed workers, a TCP connect to slurmdbd (6819) on a managed db node | 15 s |
| Containers and units | `prometheus.exporter.cadvisor` | each monitored node's cgroup and the cgroups below it | 15 s |
| Logs | `loki.source.journal`, one per node | `/var/log/sind/<cluster>/<node>` | as written |

- The metrics scrapes do not follow redirects: a standby slurmctld answers `/metrics/*` with 303, so its `up` is 0, and `up == 1` marks the controller in control, steadily through reconfigures, unlike `/readyz`. Following the redirect would be wrong, as its `controller` resolves on the mesh to any cluster's controller.
- slurmdbd serves no HTTP, hence the TCP probe. sackd, slurmrestd, munge, sshd and MariaDB get no probe: each unit runs in a cgroup of its own, whose use cAdvisor reports.
- cAdvisor runs with `docker_only = false` and `raw_cgroup_prefix_allowlist` listing each node's cgroup, `/system.slice/docker-<id>.scope` under the systemd cgroup driver and `/docker/<id>` under cgroupfs, from the container IDs, and with `disabled_metrics` set to Alloy's default list of disabled metric kinds without `process` (the attribute replaces that list), so that cAdvisor reports `container_processes`. A relabeling generated with it maps the cgroup path to `cluster`, `node` and `role`, the rest of the path to `cgroup`, a `job_<id>` in it to `job_id`, and a `<unit>.service` at its end to `unit`; series of other cgroups are dropped. `container_processes` counts only the processes directly in a cgroup, and a node's own cgroup holds none, as its PID 1 runs in `init.scope`, so the Nodes dashboard sums it over all of the node's cgroups.
- Each journal source sets `unit` from `_SYSTEMD_UNIT`, or `UNIT` for PID 1's messages about a unit ("Started", "Failed with result"), as `journalctl -u` and so `sind logs` show them, and `level` from the journal priority, by journalctl's names (`err` for priority 3, which Alloy's keyword calls `error`). journald files every stderr line of a service at priority info, so for the Slurm daemons' units (slurmctld, slurmd, slurmdbd, sackd, slurmrestd) the level is parsed from the message (`fatal:` becomes `crit`, `error:` `err`, `warning:` and `debug...:` stay), and for `mariadb.service` from `[ERROR]`, `[Warning]` and `[Note]` (`err`, `warning`, `info`).
- Every series and log line carries `realm`, `cluster`, `node` and `role` (the probes also `service` and `check`), so a dashboard can link a panel to the matching logs. slurmctld's series also carry `slurm_version`, the cluster's Slurm version (the `sind.slurm.version` label of the controller), as the unit of its node memory depends on it (see Dashboards).
- Component names are `n_<cluster>__<node>` with `-` turned into `_`, as Alloy labels must be identifiers and cluster names may start with a digit. They stay the same across sind versions: Alloy keys a journal's read position by them.

What a node gets depends only on its role and its `sind.managed` label (`observability.Collect`):

| Node | Journal | cgroups | Slurm metrics | Health probe | Image probe |
|------|---------|---------|---------------|--------------|-------------|
| controller, controller-backup | yes | yes | 5 endpoints; a standby's `up` is 0 | slurmctld `/livez`, `/readyz` | yes, with slurmctld (replaces `slurmctld -V`) |
| managed worker | yes | yes | no (slurmd has none) | slurmd `/readyz` | its image, with slurmd (with `--image`, also its version check) |
| managed db | yes, slurmdbd and MariaDB included | yes | no | slurmdbd TCP | MariaDB's error log setting only |
| api, submitter | yes | yes | no | no | no |
| unmanaged worker, db or api node | yes | yes | no | no | no |
| any node of an unmanaged cluster | rejected by validation | | | | |

Unmanaged nodes in a managed cluster exist to test someone's provisioning, so their logs and resource use are worth collecting; Slurm probes there would only show sind's own daemons as down.

### Nodes of a monitored cluster

- `slurm.conf` gets `MetricsType=metrics/openmetrics`, unless `slurm.main` sets it (see slurm.conf).
- Every node mounts its own directory of the realm's journal volume at `/var/log/journal` (`--mount type=volume,source=<realm>-journal,target=/var/log/journal,volume-subpath=<cluster>/<node>`; `-v` cannot mount a subpath). With the directory present, journald's default `Storage=auto` writes a persistent journal there, into a `<machine-id>/` it creates. A directory per node, not per cluster, is needed: the nodes of an image very likely share the machine ID baked into it, and in one directory they would all write the same `<machine-id>/system.journal`. The subpath must exist when the container is created: `sind create cluster` makes it with the journal helper (see Container Startup), `sind create worker` with `docker exec` in Alloy.
- The node entrypoint writes `/etc/systemd/journald.conf.d/zz-sind-monitoring.conf` with `SystemMaxUse=64M` before it execs `/sbin/init`. journald sorts the drop-ins of `/etc`, `/run` and `/usr/lib` by name and the last wins, so the `zz-` name also replaces a cap that a custom image, or the provisioning under test on an unmanaged node, sets; without it, an image without a cap could write up to 4 GB per node to the shared volume.
- The journal moves from the `/run` tmpfs, which counts against the node's memory, to the volume on the host's disk, up to 64 MB per node until the stack goes. It survives `sind power reboot` and `cycle`, so `sind logs` on a monitored node also shows its earlier runs.
- A node name can come back, as a cluster deleted and created again or a worker removed and added again. The journal helper empties `<cluster>/` at `sind create cluster`, and `sind create worker` empties `<cluster>/<node>/`, so neither `sind logs` nor Loki shows the earlier node's journal again.
- Every node gets the label `sind.monitoring`, `true` or `false`, for listings and filters. Docker merges an image's labels into a container's, so an image could carry it; what decides whether a node is collected, and whether a cluster is monitored (its controller), is the node's mount of `<realm>-journal`, which an image cannot forge.
- Nothing else runs in the node: no agent, and no extra docker call per node.

### Checks

A monitored cluster is checked at three points: its config before any docker call, its images before any node exists, and slurmctld's HTTP endpoint once Slurm runs.

The config checks are in `config.Validate` (see Validation Rules), so library callers of `cluster.Create` get them too: monitoring needs a managed controller, and `slurm.main` must not keep the collector from slurmctld's metrics with another `MetricsType`, `CommunicationParameters=disable_http`, `MetricsAuthUsers` (the collector has no JWT) or `PrivateData` without `MetricsParameters=ignore_private_data`. The CLI ORs `--monitoring` into the config before `Validate`, so a monitored unmanaged config fails before the realm lock is taken.

Slurm 26.05 and later serve HTTP on slurmctld's and slurmd's RPC ports, telling it apart from RPC by a connection's first bytes, once an HTTP parser, a URL parser and a TLS plugin load; with HTTP on, they also load an HTTP authentication and a data parser plugin, and abort without them. The HTTP parser is built only when configure finds its library, and without one Slurm logs only at debug level that HTTP is disabled. The image probe (`slurm.ProbeImage`) therefore runs one throwaway container per distinct image (`--network none --entrypoint /bin/sh`) in Phase 2, after the pull: the controllers' image with slurmctld, each managed worker group's image with slurmd (both in one run when they share an image), and a managed db node's image for MariaDB's error log setting. The run reports each daemon's version, the plugin directories (`PluginDir` from `slurm.main`, else the directory of the `libslurmfull` the first daemon links, which is Slurm's plugin directory whatever `--libdir` an image used, else the usual ones that exist), the plugin files of the needed types in them and whether their libraries resolve (`ldd`), and with a db node `my_print_defaults --mysqld`'s last log-error option. The image is untrusted: every line of the output must have one of the expected forms, with versions, paths and file names of the expected shapes, or the probe fails. The run of the controllers' image also gives the Slurm version, replacing `slurmctld -V` (see Slurm Version Discovery).

`ImageInfo.Problems` lists what keeps an image from serving the endpoints, and the create fails with `cluster.ErrImageUnsupported` naming every problem, before any node container exists:

| Check | Passes when | Otherwise |
|-------|-------------|-----------|
| Daemon | the image has the daemon | `has no slurmd` |
| Version | `slurm X.Y.Z` with X.Y at least 26.05; 26.05 pre-releases count | `image ghcr.io/gsi-hpc/sind-node:25.11 cannot serve monitoring: Slurm 25.11.10 is older than 26.05, which monitoring needs` |
| Plugin directory | `PluginDir` is set, `ldd` finds `libslurmfull`, or a usual directory exists | `cannot find Slurm's plugin directory; set PluginDir in slurm.main` |
| HTTP parser, URL parser, TLS, HTTP authentication, data parser | a plugin of each type whose libraries resolve | `Slurm has no HTTP parser plugin in /usr/lib64/slurm; build it with --with-llhttp-parser`, or `Slurm's <plugin> in <dir> cannot load: a library it needs is missing` |
| OpenMetrics (controllers' image only) | `metrics_openmetrics.so`, loadable | the same forms |
| MariaDB error log (managed db image) | `--skip-log-error` is the last log-error option, or there is none; MariaDB's other spellings count too: either case, `-` or `_`, `loose-` before it and `disable-` for `skip-` | a warning only: `MariaDB writes its error log to a file, which monitoring does not collect; add skip-log-error to a my.cnf.d file` |

`sind create worker` on a monitored cluster probes the image of new managed workers the same way, with slurmd, whether it comes from `--image` or from the newest worker; unmanaged workers are not probed.

The probe cannot see everything: a plugin can fail at start, and edited configuration shapes the result. Readiness therefore adds the `slurmctld HTTP` check on monitored clusters, after slurmctld is ready (see Readiness Checks): `GET /metrics/nodes` on port 6817 must answer 2xx on `controller`, and `GET /livez` on `controller-backup`, whose standby slurmctld redirects the metrics.

### Lifecycle

Every command below holds the realm lock, so the stack needs no locking of its own.

| Command | Effect on monitoring |
|---------|----------------------|
| `create cluster`, monitored | Validation; in Phase 2 the stack's images pulled with the node images, the image probe, the journal volume and the nodes' directories; in Phase 3 the nodes mount them; in Phase 4 the stack created, or started or upgraded, waited for and synced with the new nodes, beside the Slurm daemons, and its DNS names registered after the nodes' (see Container Startup) |
| `create cluster`, not monitored | Nothing; a stack of the realm is left as it is, stopped or not |
| `create worker` on a monitored cluster | The image probe for managed workers; before the workers exist, the stack started, or created again if it was removed, and its DNS names registered, and the workers' journal directories emptied or made with `docker exec` in Alloy; after Slurm, a sync. A failed create worker takes the workers out of the stack again |
| `delete worker` of monitored workers | After the containers are gone: the stack started if stopped, a sync, then the workers' directories removed |
| `delete cluster`, monitored, not the realm's last | After the containers are gone: the stack started if stopped, a sync, then the cluster's directory removed, also when the removal of the network or the volumes fails, as a retry finds no container to tell that the stack collected the cluster. Whether it does is read before the nodes leave the mesh, so that a failed listing changes nothing. The collected metrics and logs stay until retention or the stack's removal; the stack stays while the realm has a cluster, monitored or not |
| `delete cluster` of the realm's last cluster, and `--all` | The stack's containers removed, then the stack's volumes and the journal volume, which Docker removes only once no container refers to them, then the mesh, whose network must have no endpoints left. A delete cut short thus leaves a mesh, which the next delete finds, not volumes that a stack created later would take up with the old metrics, logs and dashboards. `--all` deletes clusters in parallel without a sync each; when a cluster fails to delete and the mesh stays, one sync takes the deleted ones out of the stack |
| `power on`, `reboot`, `cycle` | The stack's stopped containers started after the nodes, waited for, and their DNS names registered again; container IDs do not change, so Alloy's configuration stays. A stack that does not get ready fails the command of a monitored cluster, and is a warning for another |
| `power shutdown`, `cut`, `freeze`, `unfreeze` | Nothing: probes and `up` show the node down, a frozen one timing out |

The failures that come after the work is done, in `delete worker`, `delete cluster` and the rollback of `create worker`, are warnings: Alloy reads what is gone until the next sync, and a directory left behind is emptied when a node of its name comes back, or goes with the stack. A failed `create cluster` removes the stack when the mesh goes too, or when the create made the stack and no other cluster of the realm is monitored; its containers, then its volumes, before the mesh, which stays when a part of the stack cannot be removed.

The stack is ready when Grafana's `/api/health`, Prometheus's `/-/ready`, Loki's `/ready` and Alloy's `/-/ready` answer, which sind checks with `curl` in the Grafana container, Grafana first. sind waits for it within `--wait`, and at most two minutes (`observability.DefaultReadyTimeout`), so tests and CI jobs can query the stack once the create returns.

Each stack container carries `sind.observability.version`, a fingerprint of the stack sind creates: the first 16 hex digits of a SHA-256 over every service's container arguments (images, environment, mounts, memory caps, commands) and the files sind provisions it with (Prometheus's and Loki's configuration, Grafana's provisioning and dashboards), but not Alloy's configuration, which each sync rewrites. When `sind create cluster` or `sind create worker` finds a container with another fingerprint, as after a sind upgrade that changed an image, a configuration or a dashboard, it removes the container and creates it again, keeping its volume, so the stack never runs one sind version's configuration with another's images. A container gets its files with `docker cp` after its `docker create`, so a create killed, or a copy that failed, in between leaves one without them, which never started: `create cluster` and `create worker` create a container that never started again too, and `power on`, `reboot` and `cycle` do not start it, and report it as a missing one: an error for a monitored cluster, a warning for another.

### Dashboards

The dashboards are generated in `internal/observability` for sind's labels and versioned with sind, provisioned into the folder `sind`. Each has a realm and a cluster variable; the logs dashboard filters further.

| Dashboard | Built from | Shows |
|-----------|------------|-------|
| Slurm cluster (home) | OpenMetrics | The controller in control; nodes, idle and down or draining nodes, running and pending jobs; jobs and nodes by state; CPUs and memory allocated against allocatable; pending, running and allocated CPUs per partition; scheduler and backfill cycles, queues and slurmctld threads |
| Nodes | cAdvisor and OpenMetrics | Per node: the container's CPU, memory, processes and disk I/O next to what Slurm has allocated on it; CPU and memory per unit. Slurm reports allocation per node and states per cluster only |
| Service health | probes, metrics scrape and Loki | The Slurm daemons' probes as a node by service matrix and their durations; which controller is in control, from the scrape's `up`; errors and warnings per unit, and the latest ones, Slurm, MariaDB and systemd alike |
| Users and accounts | OpenMetrics and cAdvisor | Running and pending jobs and allocated CPUs per user and per account; CPU and memory per running job, from its cgroup on the workers |
| Logs | Loki | The nodes' journals, filtered by node, unit, level and a literal search text (`${search:regex}` in backticks, so that quotes and brackets reach Loki escaped), with the log volume by level. The other dashboards link their node panels into it |

Slurm 26.05 reports the node memory of `/metrics/nodes` (`slurm_node_memory_bytes` and the other `slurm_node_memory_*bytes`) in MiB, as `slurm.conf` states `RealMemory`, whatever the `_bytes` in the names says; Slurm 26.11 and later report bytes. The memory panels show bytes: they multiply by 1048576 the series whose `slurm_version` is a 26.05 release, and those without the label, which sind scraped before it set the label, from Slurm 26.05, the oldest release monitoring takes. Slurm reports the memory of jobs and partitions in MiB in every release. Job history, efficiency and timelines as `sacct` shows them need accounting data, which no metric carries.

## Command Routing

Interactive sessions are routed based on cluster configuration:

| Command | Target Node |
|---------|-------------|
| `sind ssh <node>` | explicit node |
| `sind enter [cluster] [--user USER]` | submitter (if exists) → controller in control (falls back to `controller`) |
| `sind exec [cluster] [--user USER] -- <cmd>` | submitter (if exists) → controller in control (falls back to `controller`) |

On an unmanaged cluster sind does not know which controller is in control; `enter` and `exec` then target `controller` if it runs, otherwise `controller-backup`.

### sind enter

Opens an interactive shell on the submitter (or, without a submitter, on the controller in control: `controller-backup` after a failover of a backup pair, otherwise `controller`). Unlike `sind ssh`, it runs `bash -l` through `docker exec` rather than the SSH relay, in the data mount point (`/data` by default), or as `--user` in its home directory (see Enter and Exec).

### sind exec

Runs a command on the same target as `sind enter`, through `docker exec` in the data mount point (`/data` by default) rather than the SSH relay, with a pseudo-terminal when stdin and stdout are terminals (see Enter and Exec).

## Container Images

### Generic Image

sind provides a generic multi-role image that works for all node types, built for each supported Slurm release line:

```
ghcr.io/gsi-hpc/sind-node:latest                # newest release line
ghcr.io/gsi-hpc/sind-node:<YY>.<MM>             # newest patch release of a line, e.g. 25.11
ghcr.io/gsi-hpc/sind-node:<YY>.<MM>.<patch>     # a patch release, e.g. 25.11.10
ghcr.io/gsi-hpc/sind-node:vX.Y.Z                # newest release line at sind release vX.Y.Z
ghcr.io/gsi-hpc/sind-node:vX.Y.Z-<YY>.<MM>      # a release line at sind release vX.Y.Z
```

The default image when `defaults.image` is not specified is `config.DefaultNodeImage()`. Release builds set it with `-ldflags -X` (`.goreleaser.yaml`) to `vX.Y.Z`, the image published for their own tag, so a sind upgrade switches to the image it was released with, which Docker then pulls, and a pinned sind version keeps its Slurm version. Other builds take the tag from the build info of the program (`runtime/debug.ReadBuildInfo`): when sind's module is a release `vX.Y.Z`, as the main module of `go install github.com/GSI-HPC/sind/cmd/sind@vX.Y.Z` or as the dependency of a library caller that requires that version, the image is `vX.Y.Z` too; a build of a commit between releases, of a modified tree, or of a module that a `replace` directive takes from elsewhere uses `latest`, the newest Slurm release line. The image workflow (`.github/workflows/image.yml`) publishes `latest`, `<YY>.<MM>` and `<YY>.<MM>.<patch>` from `main` when the image build changes, and `vX.Y.Z` and `vX.Y.Z-<YY>.<MM>` for each release tag; it publishes from no other ref. Every week, and when run by hand on `main`, it rebuilds the images of `main` and of the newest release with the current Rocky Linux packages: the runtime stage, which runs `dnf -y upgrade`, is built without the cache (`REFRESH_PACKAGES=true` sets the bake target's `no-cache-filter`), while the compiled components come from the cache. Before an image gets its tags, the workflow runs four integration tests of the commit it builds on the image of each platform (`TestQuickstart`, `TestMPI`, `TestClusterCreateDeleteLifecycle`, `TestDBNodeAccounting`); an image that fails them stays untagged, so the tags keep the last image that passed. Each published multi-platform image gets a build provenance attestation (`actions/attest`, stored in the registry), which `gh attestation verify oci://ghcr.io/gsi-hpc/sind-node:<tag> --repo GSI-HPC/sind --signer-workflow GSI-HPC/sind/.github/workflows/image-build.yml` checks (gh 2.102.0 or later). The maintainer publishes a release once the image workflow of its tag has finished, since its binaries refer to these tags.

The generic image:
- Published for linux/amd64 and linux/arm64
- Based on Rocky Linux 10
- Builds Slurm, OpenMPI, PMIx, PRRTE, UCX and libjwt from source
- Contains the Slurm daemons (slurmctld, slurmdbd, slurmd, and from Slurm 26.05 on slurmrestd), munge, sshd, MariaDB and a full MPI stack
- MariaDB's data directory is initialised at build time, so the first `systemctl enable --now mariadb` on a db node skips `mariadb-install-db`
- MariaDB writes its error log to the journal, like the Slurm daemons: `/etc/my.cnf.d/mariadb-sind.cnf` sets `skip-log-error`, which unsets the `log-error=/var/log/mariadb/mariadb.log` of Rocky Linux's `mariadb-server.cnf`, so `sind logs db mariadb` shows MariaDB's own messages and `/var/log/mariadb/mariadb.log` stays empty
- Slurm is built with `--with-pmix` for native PMIx job launch support
- Ships what the identity modes need (see Identity Modes): nss_slurm as `/usr/lib64/libnss_slurm.so.2`, built from Slurm's `contribs/nss_slurm`; Slurm's `auth/slurm` and `cred/slurm` plugins, built with libjwt 1.x (`--with-jwt`), and the `serializer/json` plugin they load (`--with-json`); and `sackd`. The build fails without them
- Ships slurmrestd from Slurm 26.05 on, built with Rocky Linux's llhttp (`llhttp-devel` from CRB at build time, `llhttp` at run time), with its JWT plugin (`rest_auth_jwt.so`), its systemd unit and a `slurmrestd` system user, created after `slurm` so that `slurm` keeps its uid. Slurm 25.11's configure knows only the nodejs http-parser, which upstream archived and Rocky Linux 10 does not package, so the 25.11 images have no slurmrestd; one Dockerfile builds both, and its build check requires slurmrestd unless `slurmctld -V` reports 25.x
- Ships no SSH host keys: each container generates its ed25519 key on first boot
- Caps the systemd journal at 32 MB in `/run`, which counts against the node's memory limit, and 64 MB on disk
- sind enables the appropriate services based on node role

The `Dockerfile` uses a multi-stage build with a shared `builder-base` stage. UCX, PMIx and libjwt build in parallel; PRRTE depends on PMIx, Slurm on PMIx and libjwt, and OpenMPI on UCX, PMIx and PRRTE. UCX, PMIx, PRRTE, OpenMPI and libjwt are pinned only in the Dockerfile: their versions are `ARG` defaults, the tarballs are checked with `ADD --checksum`, and libjwt, which published no release tarball for 1.18.4, is cloned by tag and checked against `LIBJWT_COMMIT`. The Slurm version and tarball checksum are build arguments without defaults: `SLURM_RELEASES` in `docker-bake.hcl` lists one Slurm release per supported release line, newest first, and each becomes a bake target `slurm-<YY>-<MM>` tagged `<version>` and `<YY>.<MM>`, the first one also `latest`. Targets build for linux/amd64 and linux/arm64; CI builds each platform on a native runner and merges them into one multi-platform image per tag, while `make image` builds for the host platform only. The targets use the host network (`network = "host"`), which bake grants only with `--allow=network.host`; `make image` and CI pass it. The image workflow builds all targets of a platform in one build, so the release lines share every layer up to the Slurm one: the Dockerfile copies Slurm last and declares the version `ARG`s right before the `LABEL`.

### Custom Images

Custom images must provide:

**All roles:**
- systemd as init at `/sbin/init`, and `/bin/sh`: sind starts each node with its own `/bin/sh` entrypoint, which execs `/sbin/init` (see Container Startup), so node containers do not use the image's `ENTRYPOINT` and `CMD`. sind's helper and probe containers set their own entrypoint too (`sleep`, `slurmctld`, `/bin/sh`, `cat`, `true`), so an image may set any `ENTRYPOINT`
- `bash` with its `/dev/tcp` redirection, which the readiness checks run on every node (see Readiness Checks) and `sind enter` opens (`bash -l`)
- `STOPSIGNAL SIGRTMIN+3`, systemd's shutdown request, so that `sind power shutdown` and `sind power reboot` shut the node down cleanly
- sshd service (enabled, sind injects authorized_keys at runtime), with no host keys in the image: each container generates its ed25519 host key on first boot (on RHEL-family images `sshd-keygen@.service` does), so nodes do not share the key sind pins
- `ssh-keyscan`, which sind runs on every node to read the host key it pins (on RHEL-family images in `openssh-clients`, which `openssh-server` does not pull in)
- `/etc/shadow` readable by root without `CAP_DAC_OVERRIDE` (e.g. `0400 root:root`; Rocky's default `0000` is not). On nodes with `apparmor=unconfined`, the host's `unix-chkpwd` AppArmor profile (e.g. Ubuntu 24.04) denies that capability, and sshd's `pam_unix` account check would refuse root
- munge service (enabled)
- Slurm client tools (srun, sbatch, squeue, etc.)
- Slurm's `mpi/pmix` plugin (`mpi_pmix.so`, built when Slurm finds PMIx, `--with-pmix`): the generated `slurm.conf` sets `MpiDefault=pmix`, and without the plugin every `srun` fails with "Invalid MPI type 'pmix'". An image without it needs `MpiDefault=none` in `slurm.main`
- `munge` and `slurm` users with the same uids as in the controller's image: sind sets the owner of the munge key, `slurm.key` and `slurmdbd.conf` from there, and munged, slurmctld, slurmdbd and, with identity `clientIds`, sackd read them as these users

**Per-role requirements:**

| Role | Additional Requirements |
|------|------------------------|
| controller | slurmctld (installed, not enabled) and `/var/spool/slurmctld` (`StateSaveLocation`) owned by `slurm`: slurmctld runs as SlurmUser and cannot create it, and a backup pair's state volume is seeded from it |
| db | mariadb-server (MariaDB 10.4 or later, for the built-in `unix_socket` authentication) with the `mysql` client, root access to MariaDB over its local socket without a password, slurmdbd (installed, not enabled) with a unit that creates `/run/slurmdbd` for the `slurm` user, and `/var/log/slurm` writable by it |
| worker | slurmd (installed, not enabled) and Slurm's `cgroup/v2` plugin (`cgroup_v2.so`, built only when configure finds the dbus-1 development files and `linux/bpf.h`): slurmd loads it at start through `CgroupPlugin=autodetect` and exits without it |
| api | slurmrestd (Slurm built with an HTTP parser, llhttp from 26.05 on, and `--with-jwt`) with its systemd unit, installed but not enabled, running it as a user other than root and SlurmUser (Slurm's unit: `slurmrestd`) and listening on port 6820; sind adds a drop-in that sets `SLURMRESTD_SECURITY` (see API Node) |
| submitter | Slurm client tools only |

sind enables Slurm services based on the node's role once every node is ready (`systemctl enable --now`). Services should be installed but not enabled in the image.

The identity modes `nssSlurm` and `clientIds` need more from the image: see the "Image needs" row under Identity Modes.

The Slurm requirements apply to managed clusters only. sind neither runs nor queries Slurm on an unmanaged cluster, so its image may leave Slurm for the provisioning under test to install.

**With monitoring** (see Monitoring): the controllers' image and the image of each managed worker group need Slurm 26.05 or later with the plugins its daemons serve HTTP with, in the plugin directory (`PluginDir`, else the directory of the `libslurmfull` the daemon links): an HTTP parser (`http_parser_*.so`, built when configure finds llhttp 9 or later or libhttp_parser), a URL parser, a TLS plugin, an HTTP authentication plugin and a data parser, and on the controllers `metrics_openmetrics.so`, each with its libraries resolving; the probe needs `/bin/sh`, `ldd`, `awk`, `grep` and `head` there, and `tail` on a managed db node's image. Every node's journald must keep the persistent journal under `/var/log/journal` (`Storage=auto` or `persistent`), and the Slurm daemons must log to the journal (stderr or syslog, as Slurm's own units do), not only to a file. On a managed db node's image, MariaDB's error log must go to the journal too (`skip-log-error`; Debian-family packages leave it unset): `my_print_defaults` must report `--skip-log-error` as the last log-error option, or none; otherwise `sind create cluster` warns that MariaDB's log is not collected. sind writes a journald drop-in that caps the persistent journal at 64 MB, `zz-sind-monitoring.conf`, whose name sorts after the drop-ins images usually ship, so it also replaces a cap the image sets.

**With users** (managed or unmanaged): the nodes that get the users need `groupadd`/`useradd` and `/bin/bash`, the controller `/etc/skel`; the image must have no user or group with a declared name or ID, and IDs from 1000 up, which sind assigns, must be free unless the configuration sets them.

The repository's `Dockerfile`, which builds the official images, serves as the reference.

## Generated Configuration

### Munge

During `sind create cluster`, before starting any containers, sind generates a random munge key and writes it to the `<realm>-<cluster>-munge` volume. This ensures all nodes share the same key from first boot. With identity `clientIds` there is no munge volume or key: sind writes `slurm.key`, the key of `auth/slurm` and `cred/slurm`, to the config volume instead (see Identity Modes).

### Slurm Configuration

sind auto-generates a minimal Slurm configuration based on cluster topology and writes it to the `<realm>-<cluster>-config` volume. For an unmanaged cluster it writes nothing: the volume stays empty for the user's own configuration (see Unmanaged Cluster).

#### Multi-file Configuration

sind generates a multi-file configuration structure:

```
/etc/slurm/
├── slurm.conf              # main config
├── sind-nodes.conf         # sind-managed node definitions
├── cgroup.conf             # cgroupv2 configuration
├── plugstack.conf          # SPANK plugin config (always created)
├── plugstack.conf.d/       # SPANK plugin fragments (always created)
├── slurm.conf.d/           # main config fragments (if slurm.main is a map)
├── cgroup.conf.d/          # cgroup fragments (if slurm.cgroup is a map)
├── gres.conf               # generic resources (if slurm.gres is set)
├── gres.conf.d/            # gres fragments (if slurm.gres is a map)
├── topology.conf           # network topology (if slurm.topology is set)
├── topology.conf.d/        # topology fragments (if slurm.topology is a map)
├── slurmdbd.conf           # accounting daemon config (if a managed db node exists)
├── slurmdbd.conf.d/        # slurmdbd fragments (if slurm.slurmdbd is a map)
├── slurm.key               # auth/slurm key (identity clientIds only)
└── jwt_hs256.key           # auth/jwt key (managed api node only)
```

#### slurm.conf

sind writes `slurm.conf` once, at `sind create cluster`:

```
# Generated by sind
ClusterName=<cluster>
SlurmctldHost=controller
SlurmUser=slurm
StateSaveLocation=/var/spool/slurmctld
SlurmdSpoolDir=/var/spool/slurmd
PlugStackConfig=/etc/slurm/plugstack.conf

ProctrackType=proctrack/cgroup
TaskPlugin=task/cgroup
MpiDefault=pmix
ReturnToService=2
DefMemPerCPU=<the smallest RealMemory/CPUs of the managed workers>

<identity parameters: identity nssSlurm and clientIds (see Identity Modes)>

<JWT parameters: a managed api node (see API Node)>

<accounting parameters: a managed db node (see Database Node)>

<metrics parameters: monitoring, MetricsType=metrics/openmetrics (see Monitoring)>

<slurm.main: its content, or an include line per fragment>
include /etc/slurm/sind-nodes.conf
```

- The first block is fixed, as sind's volumes, images and readiness checks depend on it; a backup controller adds `SlurmctldHost=controller-backup` to it, and `SlurmctldTimeout=20` unless `slurm.main` sets it (see Backup Controller).
- Every other parameter is set unless `slurm.main` sets it, so that a value there replaces sind's instead of following it (Slurm would take the later one and log an error for the duplicate).
- `sind-nodes.conf` is included after `slurm.main`, so that the `NodeName=DEFAULT` and `PartitionName=DEFAULT` lines of `slurm.main`, which apply only to the lines after them, reach sind's nodes and partition `all`, e.g. `PartitionName=DEFAULT DefaultTime=00:30:00` for a default time limit. slurmctld reads every node before any partition, so a partition in `slurm.main` may name sind's nodes (`Nodes=worker-[0-1]` or `ALL`).
- `TaskPlugin=task/cgroup` leaves out `task/affinity`. A node's CPUs are a CPU quota (`--cpus`), not a cpuset, so every worker sees all host CPUs, and `task/affinity` would bind the tasks of every worker, of every cluster on the host, to the same first host CPUs. To test CPU binding (`--cpu-bind`), set `TaskPlugin=task/cgroup,task/affinity` in `slurm.main`. Managed workers then get `--cap-add SYS_NICE`, unless their `capDrop` lists `SYS_NICE` or `ALL`: slurmstepd sets each task's CPU affinity after the task has switched to the job's user, and root needs `CAP_SYS_NICE`, which Docker drops by default, to change the affinity of another user's process; without it, every job of a user other than root fails with `task_g_set_affinity` ("Slurmd could not execve job"). `sind create worker` reads the `TaskPlugin` from `slurm.conf` and the files it includes on the config volume, so workers added later match. Nothing else adds `SYS_NICE`.
- `MpiDefault=pmix` makes `srun` launch through PMIx, which needs Slurm's `mpi/pmix` plugin (see Custom Images); set `MpiDefault=none` in `slurm.main` for an image without it.
- `ReturnToService=2` returns a `DOWN` worker to service when its slurmd registers with a valid configuration, e.g. after `sind power cut` and `sind power on`.
- `DefMemPerCPU` is the smallest `RealMemory`/`CPUs` over the managed workers, in MB, rounded down, and is left out when `slurm.main` sets `DefMemPerCPU` or `DefMemPerNode`. Slurm's defaults, `SelectType=select/cons_tres` with `SelectTypeParameters=CR_Core_Memory`, make memory a consumable resource, and without a default a job that does not ask for memory gets all of a node's memory: a worker would run one such job at a time, whatever its `cpus`. With it, each CPU of every worker can run such a job. sind writes `slurm.conf` once, so a worker added later with less memory per CPU runs fewer jobs without `--mem` at a time than it has CPUs.

#### sind-nodes.conf

This file contains node and partition definitions for sind-managed nodes, e.g. for three workers with `cpus: 2` and `memory: 1g`:

```
# Generated by sind
NodeName=worker-0 CPUs=2 RealMemory=1024 State=UNKNOWN
NodeName=worker-1 CPUs=2 RealMemory=1024 State=UNKNOWN
NodeName=worker-2 CPUs=2 RealMemory=1024 State=UNKNOWN
PartitionName=all Nodes=worker-0,worker-1,worker-2 Default=YES
```

- A worker's `CPUs` and `RealMemory` are its container's `cpus` and `memory` (in MiB); see Node Parameters.
- Partition `all` holds every managed worker and is the default partition. It sets nothing else, so Slurm's defaults apply (`MaxTime=UNLIMITED`, `State=UP`, no `DefaultTime`) unless a `PartitionName=DEFAULT` line in `slurm.main` changes them. When `slurm.main` declares a default partition of its own (a `PartitionName` line other than `DEFAULT` with `Default=YES`), sind writes `Default=NO` on `all`: slurmctld takes the last default partition it reads, and `sind-nodes.conf` comes last. `sind create worker` decides the same way, from `slurm.conf` and the files it includes on the config volume, when it writes the line again: after `sind delete worker` took it along with the last managed worker, or on a cluster created without managed workers.
- `sind create cluster` generates the file; `sind create worker` adds new nodes (unless `--unmanaged`), replacing a definition of the same name, and removes them again when it fails; `sind delete worker` removes them (for managed nodes). Both rewrite only the `Nodes=` list of the line of partition `all` and keep everything else, so edits to the other lines survive, other `PartitionName` lines and `NodeName=DEFAULT` lines added by hand included. The line of partition `all` keeps its place, so that a `PartitionName=DEFAULT` line or a default partition after it keeps its effect, and new `NodeName` lines go just before it; a line continued with a backslash counts as the one line that Slurm reads, and a continued last line gets an empty line after it, which ends it as the end of the file did, before the lines that sind adds after it. The line goes with the last managed worker, and `sind delete worker` never adds one; a `sind delete worker` that removes no line leaves the file as it is. Both replace the file in one step: a temporary file next to it takes its place (`mv -f`) only once it holds all of the new content, and the write ignores Ctrl+C and the `--wait` deadline (only a rollback's 5-minute bound ends it), so an interrupted command never leaves the file cut short, which would take every worker out of Slurm. To change sind's nodes and partition, prefer `NodeName=DEFAULT` and `PartitionName=DEFAULT` lines in `slurm.main`; their `CPUs`, `RealMemory` and `Default` stay sind's.
- Nodes with `managed: false` in the cluster config are excluded from `sind-nodes.conf`. To add custom node definitions, put them in `slurm.main` or in a separate file included from `slurm.conf`.

#### cgroup.conf

sind generates a minimal `cgroup.conf`, `CgroupPlugin=autodetect`, which selects cgroup v2, unless `slurm.cgroup` sets `CgroupPlugin`. With `ProctrackType=proctrack/cgroup`, `TaskPlugin=task/cgroup` and `JobAcctGatherType=jobacct_gather/cgroup`, Slurm puts every job and step into a cgroup to track its processes and gather its usage, but it constrains nothing. Constraints are opt-in through the `slurm.cgroup` section:

- `ConstrainRAMSpace=yes` limits each job to the memory it was allocated: `--mem`, or `DefMemPerCPU` per CPU (see slurm.conf). A worker's `RealMemory` is its whole container memory limit, with no reserve for slurmd, the other daemons and `/tmp`, so jobs that together use all of it can make the container's OOM killer hit the daemons. Leave room with a smaller `DefMemPerCPU` in `slurm.main`.
- `ConstrainCores=yes` confines each job to a cpuset of its allocated CPUs. sind limits workers with a CPU quota, not a cpuset, so every worker sees all host CPUs, and Slurm maps a worker's CPU N to host CPU N: the jobs of every worker, of every cluster on the host, run on the same low-numbered host CPUs. Use it to test the setting, not for throughput. `task/affinity` binds the same way (see slurm.conf).

#### slurmdbd.conf

Only generated for a cluster with a managed db node (not with `managed: false`), together with the accounting parameters in `slurm.conf`; see Database Node. It authenticates with `AuthType=auth/munge`, or with identity `clientIds` with `AuthType=auth/slurm` and `AuthInfo=use_client_ids`, each unless `slurm.slurmdbd` sets it; `CredType` is a `slurm.conf` parameter only. With a managed api node it also gets the JWT parameters (see API Node).

#### User Customization

sind delivers a working starter configuration. The `slurm` config key allows extending it declaratively at creation time (see Slurm Configuration Sections above). For post-creation changes, the `/etc/slurm` volume is writable on the controller node.

Users may:
- Use `slurm.main`, `slurm.cgroup`, etc. to extend config at creation time
- Edit config files directly after creation (sind changes none of them afterwards except `sind-nodes.conf`, which `sind create worker` and `sind delete worker` rewrite)
- Add additional include files for custom configuration
- Replace the entire configuration (but `sind create worker` will then fail for managed nodes)

## Slurm Version Discovery

sind does not manage Slurm versions directly—the version is implicit in the chosen container images. sind discovers the Slurm version of the controller's image to show it in CLI output (the `SLURM` column, `slurm_version` in JSON) and to label the node containers with it. The generated configuration does not depend on the version.

sind skips the discovery for unmanaged clusters: the Slurm the user provisions may differ from the one in the image. On a monitored cluster, the image probe replaces it (see Monitoring): its run of the controllers' image reports the version too, so a cluster whose nodes share one image starts no extra container.

### Discovery Method

While it creates the cluster network and volumes, sind runs an ephemeral container of the controller's image:

```bash
docker run --rm --entrypoint slurmctld <controller image> -V
# Output: "slurm 26.11.2"
```

The version must have the form `X.Y.Z`, optionally with a pre-release suffix such as `-0rc1` (`[0-9A-Za-z.]`); any other output, such as a version followed by a terminal control sequence from an untrusted image, fails the create.

The discovered version is stored as a label on each node container:

```
--label sind.slurm.version=26.11.2
```

Workers added with `sind create worker` copy the controller's label. Without `--image` they run an image the cluster already runs, by ID. With `--image`, sind asks the image's slurmd for its version instead, with the image probe (`slurm.ProbeImage`, which runs `slurmd -V`; see `sind create worker`), and refuses an image without slurmd and managed workers whose version differs from the label. At cluster creation, nodes whose `image` differs from the controller's carry the controller's version too: `sind create cluster` does not discover versions per image or compare them.

## DNS Naming Convention

The mesh DNS uses a realm-aware hierarchical namespace:

```
<role>.<cluster>.<realm>.sind
<role>-<N>.<cluster>.<realm>.sind
```

The hierarchy is: `node . cluster . realm . sind`

Each realm gets its own CoreDNS zone (`<realm>.sind`), and nodes within a cluster are configured with `--dns-search <cluster>.<realm>.sind` so short names resolve within the cluster.

Examples (default realm `sind`):
- `controller.default.sind.sind`
- `submitter.default.sind.sind`
- `worker-0.default.sind.sind`
- `worker-1.default.sind.sind`
- `controller.dev.sind.sind`

Examples (custom realm `ci-42`):
- `controller.default.ci-42.sind`
- `worker-0.dev.ci-42.sind`

Within a cluster, short names resolve via the search domain: a node in the `dev` cluster of realm `sind` can reach `controller` without the full `controller.dev.sind.sind`.

A realm's monitoring stack takes the names `grafana.<realm>.sind`, `prometheus.<realm>.sind` and `loki.<realm>.sind` (see Monitoring). They have no cluster part, so they cannot clash with a node's name.

## Realm Advisory Locking

Mutating operations acquire a per-realm lock to prevent concurrent modifications to shared realm state. It has two parts, taken in this order and released in reverse:

1. A `flock(2)` on a file in the invoking user's state directory, which orders the commands that share that directory, and the goroutines of one process, without a call to the daemon:

   ```
   $XDG_STATE_HOME/sind/<realm>/lock    # default: ~/.local/state/sind/<realm>/lock
   ```

2. The daemon lock: the network `<realm>-lock` on the Docker daemon, which exists while a command holds the lock. The realm's resources live on the daemon, which several clients can share: users of one host, CI jobs that share the host's Docker socket, containers that mount it, shells with another `XDG_STATE_HOME`. Each of them has a file lock of its own; they meet at the daemon.

The file lock stays as the fast path: commands of one user wait for each other without a call to the daemon, and only one of them at a time polls the daemon.

### Protected operations

- `sind create cluster`
- `sind delete cluster` (single and `--all`) and `sind delete realm`
- `sind create worker`
- `sind delete worker`
- `sind connect container` and `sind disconnect container`
- `sind power on`, `sind power reboot` and `sind power cycle` (they start a stopped mesh and rewrite DNS records)

Read-only operations (`get`, `logs`, `ssh`, etc.) and the other `power` commands do not acquire the lock.

### Library callers

The lock is `state.LockRealm` in `pkg/state`, which also resolves the state directory (`state.Dir`, `state.RealmDir`). `cluster.Create`, `cluster.Delete`, `cluster.DeleteAll`, `cluster.WorkerAdd`, `cluster.WorkerRemove`, `cluster.Connect`, `cluster.Disconnect`, `cluster.PowerOn`, `cluster.PowerReboot` and `cluster.PowerCycle` take no lock themselves: their caller holds the realm lock for the whole operation, for `Create` from before `mesh.Manager.EnsureMesh` (`CreateInRealm` runs both), as the CLI does. Without it, concurrent calls in one realm lose each other's DNS records, `known_hosts` entries and `sind-nodes.conf` lines, or remove each other's resources, and a `Create` can leave a container that `Connect` attaches meanwhile off its new cluster network, or put one that `Disconnect` detaches on it. `LockOptions.Client` is the daemon to take the daemon lock on; without it, `LockRealm` takes the file lock only, which does not serialize other clients of the daemon (see Limits). `LockOptions.OnWait` receives the holder of a lock it waits for (`state.LockHolder`, nil for the file lock), `OnWarning` the warnings below, and `Command` overrides the command line the lock records (the process's arguments). `state.LockNetworkName` names the daemon lock.

`state.Holder(ctx, client, realm)` tells who holds the lock without taking it, for a caller that only shows it: the `LockHolder` (command, host, PID and since when) read from the lock network's labels, or nil with no error when the network does not exist, as nobody holds the lock then. It reads the daemon part alone: a command that waits for the file lock of its state directory holds nothing yet, and a network of the lock's name that sind did not make is a holder with no command and no host.

### Daemon lock

The daemon lock is a configuration-only network (`docker network create --config-only`) named `<realm>-lock`. dockerd refuses a network name that another network has: since Docker 25 the check is unconditional, and libnetwork checks and creates under a lock per name, so of the clients that create it at once exactly one succeeds; the others get `network with name <realm>-lock already exists`. A configuration-only network has the driver `null`: Docker takes no subnet from its address pools for it, creates no bridge device, and attaches no container to it, and creating it needs no image. Its labels describe the holder:

| Label | Example | Description |
|-------|---------|-------------|
| `sind.realm` | `sind` | Realm namespace |
| `sind.lock.command` | `sind create cluster dev` | The holder's command line, with the program's base name |
| `sind.lock.host` | `build-07` | Host name of the machine or container the holder runs on |
| `sind.lock.pid` | `4242` | The holder's process ID |
| `sind.lock.boot-id` | `6b1f3a52-…` | `/proc/sys/kernel/random/boot_id` of the holder's kernel |
| `sind.lock.pid-ns` | `pid:[4026531836]` | The holder's PID namespace (`/proc/self/ns/pid`) |
| `sind.lock.start` | `618810` | The holder's start time, in clock ticks since boot (field 22 of `/proc/self/stat`); empty when `/proc` is not of its PID namespace |
| `sind.lock.token` | random | One acquisition: a create that failed after the daemon made the network removes only its own lock |

The network carries no Docker Compose labels, as it belongs to no Compose project. `sind get networks` leaves it out; as it has no `sind.cluster` label, cluster discovery and `sind delete cluster --all` do not see it, and completion lists containers only.

Alternatives that were rejected:

- A never-started container `<realm>-lock`. Container names are reserved atomically as well, but a container needs an image. The pinned CoreDNS image is on the daemon wherever the realm has a mesh, but not before the realm's first create, and not after a sind upgrade that bumps it: taking the lock would pull, and fail on an offline host, even for `sind delete cluster`. sind's container listings by `sind.realm` (`get realms`, `get nodes`) would need to filter it too.
- A bridge network `<realm>-lock`. It takes one of the about 30 networks of the default address pools and a bridge device while it is held, and fails when the pools are exhausted, which is when the user deletes clusters to free them.
- A volume: `docker volume create` of an existing name succeeds, so it cannot be a mutex.

### Behavior

- Each part is attempted non-blocking first; if both are free, the operation proceeds immediately, without a notice
- If another operation holds the file lock, sind prints `Warning: waiting for another sind command in realm "<realm>" to finish` to stderr, at every verbosity, and tries again (`LOCK_NB`) at intervals that double from 100 ms to 2 s until it has the lock: waiting is a state the user may have to act on, so it is not left to `-v`. It never blocks in `flock(2)`, as closing the file does not end a blocked `flock`: a wait that the context ends would keep its goroutine and thread until the holder lets go, and then take the lock on a file that nobody uses
- If another client holds the daemon lock, the warning names it from the lock's labels, e.g. `Warning: waiting for another sind command in realm "sind" to finish: sind create cluster dev (pid 4242 on build-07, since 2026-10-04 10:02:03)`, with the time the daemon created the lock in local time. sind tries again at intervals that double from 100 ms to 2 s; waiting clients take a freed lock in no particular order, so the lock can change hands during a wait: sind then prints the warning again, with the new holder, and the progress wait names it. What the warnings quote of the labels is escaped, as another client wrote it
- The waits have no timeout; context cancellation (e.g., Ctrl+C, SIGTERM) ends them
- The wait is also the progress wait `realm lock`, from the first wait until sind takes the lock or gives up, whose message names the holder of the daemon lock once it is known: on a terminal, the progress display shows it below the `Warning:` line, which stays
- Lock is released when the operation completes, success or failure, after the rollback of a failed `create cluster`, and after Ctrl+C or SIGTERM: sind removes the daemon lock by its network ID, so that it never removes another client's lock, with a context that the interrupt does not cancel, for at most 30 s, and then releases the file lock by closing the file. A second call of `state.LockRealm`'s unlock function does nothing, so that it cannot release a lock that another caller has taken since on the same file descriptor number. If the removal fails, sind warns `Warning: releasing the realm lock: <error>; remove it with: docker network rm <realm>-lock`

### Stale daemon locks

A process killed with SIGKILL, or by a second Ctrl+C, cannot release the daemon lock; the kernel releases its file lock. sind takes over a daemon lock whose holder ran on the same host name, kernel boot (boot ID) and PID namespace as itself, so that the holder's PID means the same process to both, and that no longer runs: `kill(pid, 0)` fails with `ESRCH` (`EPERM` means it runs as another user), or the process with that PID started at another time than the holder (`sind.lock.start` against field 22 of `/proc/<pid>/stat`), as after the PID was given to another process, or to sind itself: sind does not hold the lock it waits for, unless another goroutine of its process does, which started when it did. It warns `Warning: removing the realm lock of <holder>, which no longer runs`, removes the lock by ID and takes it. The boot ID tells a reboot, after which PIDs start over; a PID namespace's inode number can pass to a new namespace only after the old one has ended with all its processes. sind compares start times only when its `/proc` is that of its own PID namespace (`/proc/self` names its PID), as only there `/proc/<pid>` is the process that `kill` reaches. A holder whose PID a process has now, but that sind cannot tell from that process, counts as running, but not for sure: one of an earlier sind, which records no start time, unless that process is sind itself, one whose `/proc/<pid>/stat` sind cannot read (`hidepid`), and any holder while sind has no start time of its own.

A holder on another host, in another container (PID namespace) or since another boot cannot be checked from here, and sind never removes its lock, as that process may be running. Once such a holder, or one that runs but not for sure, has held the lock for a minute of the wait, sind warns once for that holder, so that the hint never names a lock that a command took moments ago: `Warning: the realm lock is still held by <holder>; if that command no longer runs, remove the lock with: docker network rm <realm>-lock`.

### Realm independence

Locks are per-realm. Operations in different realms run concurrently without contention. This makes realm-based CI isolation safe for parallel jobs.

## Future Features

### Cluster Lifecycle Commands

Commands that suspend and resume a whole cluster, without destroying it and without naming its nodes, are planned. The power commands do this today for the nodes they are given (see Power Control): `sind power shutdown` stops their containers (`docker stop`) and keeps their volumes and networks, and `sind power on` starts a stopped mesh DNS and SSH relay, starts the nodes, points their mesh DNS records at their new addresses and starts a stopped monitoring stack. A cluster whose nodes are all stopped shows as `stopped` in `sind get clusters`. The cluster commands would do the same for every node of the cluster:

```bash
sind stop cluster [NAME]               # stop all containers, preserve volumes
sind start cluster [NAME]              # start previously stopped cluster
```

**stop cluster:**
- Stops all node containers (`docker stop`)
- Preserves all volumes (config, munge, data)
- Preserves network configuration
- Cluster appears as "stopped" in `sind get clusters`

**start cluster:**
- Starts previously stopped containers
- Nodes rejoin mesh network
- DNS records restored
- Slurm daemons resume normal operation

This enables resource conservation when clusters are not actively in use without losing cluster state or configuration.
