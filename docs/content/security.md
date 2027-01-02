---
weight: 540
title: "Security Considerations"
description: "What sind protects, what it does not, and which options open your machine to a cluster"
toc: true
---

sind is a tool for development, tests and teaching. Break a node, fill its memory or cut its power: with the default settings, this does not change your files or the settings of your machine. A cluster can still use up resources that Docker does not limit, such as the disk (see [What stays open](#what-stays-open)).

{{< callout type="warning" >}}
**sind is not a security sandbox.** Nodes are containers that share the kernel of your machine, and most programs in them run as root. The defaults protect you from accidents, not from a person who attacks your machine from a node. Run only code that you would also run on your machine yourself. For code that you do not trust, use a virtual machine.
{{< /callout >}}

## What the defaults do

```
your machine                            container wall
  your files          ◄─ no access ───────┤
  kernel settings     ◄─ no access ───────┤   node: root, your jobs
  devices             ◄─ no access ───────┤
  CPU and memory      ◄─ limited ─────────┤
  disk, inotify       ◄─ not limited ─────┤
  network, internet   ◄─ open ────────────┤
```

- **Files.** A cluster mounts no directory of your machine. `/data` is a Docker volume, which goes away with the cluster.
- **Privileges.** Nodes do not run with `--privileged`. They have Docker's default capabilities without `MKNOD` and `NET_RAW`, Docker's seccomp profile, and no devices of your machine. Two settings are weaker than Docker's defaults, because systemd needs them: a node can write to its own cgroups, and SELinux does not separate it from the host (see [Design Overview]({{< relref "/architecture/overview#container-per-node" >}})).
- **CPU and memory.** Each node has a limit for both. A node that starts too many processes runs out of its own memory, and your machine goes on.
- **Ports.** sind publishes no port of a node to other machines.
- **Realms.** Each [realm]({{< relref "/configuration/realms" >}}) has its own networks, keys and names.

## What you open with an option

Some options give the nodes more. sind does what you ask, without a question, and prints a `Note:` or `Warning:` on stderr for the first two:

| Option | What it opens |
|---|---|
| `--data DIR`, `SIND_DATA`, `hostPath` | The directory. Jobs of [your user]({{< relref "/usage/node-access#your-user" >}}) write there as you, and root in a node as root |
| `capAdd`, `devices`, `securityOpt` | Up to root on your machine, for example with `SYS_ADMIN` or a disk (see [Capabilities and devices]({{< relref "/configuration/node-definitions#capabilities-and-devices" >}})) |
| `storage.cvmfs` | Read access to `/cvmfs`, of your machine or of the volume plugin |
| `monitoring` | Metrics and journals of all nodes, without a login, for local accounts and for jobs (see [Monitoring]({{< relref "/guides/monitoring" >}})) |
| `sind connect container` | Your container joins the networks of the realm |
| `sind mcp` | An AI client gets root in the nodes. With `--host-access`, it also gets what amounts to root on your machine (see [MCP]({{< relref "/guides/mcp#security" >}})) |

### Share a directory with care

- Share a directory for the cluster, not your home directory: `--data ~/sind-scratch`.
- A job can change each file in the shared directory that you can change. That includes Git hooks, a `Makefile` or `.envrc`, which you run later on your machine. Share a directory with the input and output of jobs rather than a repository.
- Use `-u root` only for administration. Root in a node can create a program in the directory that runs as root on your machine for each account that can start it. A directory that only you can enter (mode `0700`) stops other accounts.
- The IDs of a cluster's users count on your machine too: what `alice` with uid 1001 writes belongs to the account with uid 1001.

### A config is a script

A cluster config can use all options above, and it chooses the images and the programs that Slurm runs as root. Read a config from someone else before you use it, as you would read a Compose file or a script. See [Trust]({{< relref "/configuration/cluster-config#trust" >}}).

## What stays open

Docker has no limit for these, or sind cannot set it for you:

- **Disk.** Nodes, volumes and images can fill the disk that holds Docker's data. Put `/var/lib/docker` on a file system of its own to protect the rest of the machine.
- **inotify.** All nodes take inotify instances from the limit of your machine's root user. Raise `fs.inotify.max_user_instances`, which `sind doctor` checks.
- **Outgoing connections.** A node reaches what your machine reaches: the internet, your local network, and services of your machine that listen on all addresses. To block a destination for containers, add a rule to Docker's [`DOCKER-USER` chain](https://docs.docker.com/engine/network/packet-filtering-firewalls/). Let a service of your machine listen on `127.0.0.1` if containers must not reach it.
- **Other accounts on your machine.** They can connect to the open ports of your nodes, as to each Docker container. Slurm, SSH and the REST API ask for a key or a token. The pages of the monitoring stack do not.
- **Clusters in one realm.** They share the DNS server, the SSH relay and the monitoring stack. Use one realm for each group of clusters that must not affect each other.
- **Nodes in one cluster.** All nodes share the cluster's keys, so root in one node can control the cluster, as in a real Slurm cluster.

## Docker access is root access

sind needs access to a Docker daemon that runs as root. Each account with this access, for example in the group `docker`, can become root on the machine, with or without sind. sind cannot protect a machine, or the clusters of one account, from another account with Docker access.

Keep Docker current. In Docker Engine before 29.5.1, a program in a container can use `docker cp`, which sind runs, to overwrite files of the machine ([CVE-2026-42306](https://nvd.nist.gov/vuln/detail/CVE-2026-42306)). `sind doctor` warns of these releases.

## Verify what you run

The binaries of a release and the published images have a build provenance attestation: see [Installation]({{< relref "/getting-started/installation" >}}) and [Building Images]({{< relref "/container-images/building-images" >}}) for the commands. sind itself does not check the images that Docker pulls. An image tag can move: name an image by its digest (`image@sha256:…`) where you need the same image each time.
