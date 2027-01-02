---
weight: 354
title: "Controller Failover"
description: "Run a primary/backup slurmctld pair and trigger graceful or outage failovers"
toc: true
---

sind can run Slurm's active/passive controller setup: a primary `slurmctld` on `controller` and a backup `slurmctld` on `controller-backup`. This guide shows how to create the pair, check which controller is in control, and trigger a failover gracefully or by simulating an outage.

{{< tour-link 3 >}}

## Create a cluster with a backup controller

{{< ways >}}
{{< cli >}}

```yaml
kind: Cluster
name: dev
nodes:
  - role: controller
    backupController: true
  - role: worker
    count: 2
```

```bash
sind create cluster --config ha.yaml
```

{{< /cli >}}
{{< ui >}}

1. Press **New cluster…** and set the name to `dev`.
2. Open **More nodes** below the nodes and tick **backup**.
3. Press **Create dev**.

{{< uishot "new-cluster" >}}

{{< /ui >}}
{{< /ways >}}

sind then:

- creates `controller-backup` next to `controller`, with the same image, resources, volumes, capabilities, devices and security options
- writes both hosts to `slurm.conf` (`SlurmctldHost=controller`, then `SlurmctldHost=controller-backup`) and sets `SlurmctldTimeout=20`
- mounts a shared state volume, `<realm>-<cluster>-state`, at `/var/spool/slurmctld` (`StateSaveLocation`) on both controllers
- starts `slurmctld` on both; the backup waits in backup mode and takes over when the primary stops responding for `SlurmctldTimeout` seconds

`sind create cluster` waits until both controllers answer `scontrol ping`.

To change the takeover delay, set `SlurmctldTimeout` in the `main` section:

```yaml
slurm:
  main: |
    SlurmctldTimeout=10
```

`SlurmctldHost` and `StateSaveLocation` are generated for the pair and cannot be set in `slurm.main`.

## Check which controller is in control

`sind get cluster` adds an `HA` column for the pair. It shows each controller's position, and `*` marks the one in control:

```
NODES
NAME                   ROLE        HA        IP          STATUS   SLURM  SERVICES
controller.dev         controller  primary*  172.19.0.2  running  -      munge ✓ slurmctld ✓ sshd ✓
controller-backup.dev  controller  backup    172.19.0.3  running  -      munge ✓ slurmctld ✓ sshd ✓
worker-0.dev           worker      -         172.19.0.4  running  idle   munge ✓ slurmd ✓ sshd ✓
```

With `-o json`, each controller's `health` carries `"ha": {"position": "primary", "in_control": true}`. `sind get node controller-backup.dev` shows the same information for one node.

sind reads this from the heartbeat file the controller in control writes to `StateSaveLocation`. A controller counts as in control when it wrote the heartbeat within the last 60 seconds and its own `slurmctld` answers `scontrol ping`.

From inside the cluster, `scontrol ping` reports whether each `slurmctld` is up:

```bash
sind exec dev -- scontrol ping
```

```
Slurmctld(primary) at controller is UP
Slurmctld(backup) at controller-backup is UP
```

## Graceful failover

Ask the backup to take over:

```bash
sind exec -u root dev -- scontrol takeover
```

The backup takes control and the primary's `slurmctld` stops. Running and pending jobs are kept because both controllers share the saved state. `sind get cluster dev` then shows `backup*` and `slurmctld ✗` on `controller`.

To hand control back, stop the backup's `slurmctld`, start the primary's, and start the backup's again:

```bash
sind ssh controller-backup.dev -- systemctl stop slurmctld
sind ssh controller.dev -- systemctl start slurmctld
sind ssh controller-backup.dev -- systemctl start slurmctld
```

{{< callout type="warning" >}}
Do not start the primary's `slurmctld` while the backup is in control. The primary can then read the saved state while the backup still writes it, and in rare cases it starts without any jobs.
{{< /callout >}}

## Failover by outage

Use [power control]({{< relref "/usage/power-control" >}}) to simulate the primary failing. The backup takes over once the primary has been unresponsive for `SlurmctldTimeout` seconds.

| Scenario | Command | Recovery |
|----------|---------|----------|
| Host crash | `sind power cut controller.dev` | `sind power on controller.dev` |
| Clean host shutdown | `sind power shutdown controller.dev` | `sind power on controller.dev` |
| Hung controller | `sind power freeze controller.dev` | `sind power unfreeze controller.dev`, then hand control back as below |
| Daemon crash | `sind ssh controller.dev -- systemctl kill -s KILL slurmctld` | Hand control back as in [Graceful failover](#graceful-failover) |

`sind power on`, `reboot` and `cycle` hand control back safely: they stop the backup's `slurmctld`, start the primary, wait up to a minute until it is in control, and start the backup's `slurmctld` again.

A frozen primary resumes without knowing that the backup took over. After you unfreeze it, restart its `slurmctld` while the backup's is stopped:

```bash
sind ssh controller-backup.dev -- systemctl stop slurmctld
sind ssh controller.dev -- systemctl restart slurmctld
sind ssh controller-backup.dev -- systemctl start slurmctld
```

Watch the takeover and the logs of either controller:

```bash
watch sind get cluster dev
# in a second terminal
sind logs controller-backup.dev slurmctld --follow
```

## While the backup is in control

- `sind enter` and `sind exec` run on the controller in control when the cluster has no submitter.
- `sind create worker` and `sind delete worker` update `sind-nodes.conf` and reconfigure Slurm through a running controller, so they keep working while the primary is down. With both controllers down, they refuse to add or delete managed workers.
- `sind ssh controller.dev` and `sind logs controller.dev` still address the primary container by name.

To run a pair whose Slurm configuration you provision yourself, see [Unmanaged Cluster]({{< relref "/guides/unmanaged-cluster" >}}).
