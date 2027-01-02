---
weight: 50
title: "Introduction"
description: "What is sind and why use it?"
---

## What is sind?

**sind** (Slurm-IN-Docker) creates and manages containerized [Slurm](https://slurm.schedmd.com/) clusters for development, testing, teaching, and CI/CD workflows. Each node runs as a separate Docker container with systemd as init, providing a realistic multi-node Slurm environment without requiring bare-metal infrastructure.

Inspired by [kind](https://kind.sigs.k8s.io/) (Kubernetes in Docker), sind offers a familiar CLI experience for quickly spinning up and tearing down complete Slurm clusters in seconds.

## Why sind?

Setting up a multi-node Slurm cluster for development or testing traditionally requires dedicated machines, VMs, or complex provisioning. Tools like Vagrant and Docker Compose can get you there, but they demand significant configuration effort and maintenance. sind complements these approaches by trading some flexibility for ease of use and speed — a single command creates a fully working cluster. [Related Tools]({{< relref "related-tools" >}}) describes these and other approaches, and when each of them fits best.

- **Instant clusters** — go from zero to a working Slurm cluster in seconds, not hours
- **Reproducible environments** — every team member gets the same setup, every CI run starts clean
- **No infrastructure needed** — just Docker Engine on a Linux laptop, workstation or CI runner

## Features

### Multi-node, multi-cluster & multi-realm

Each cluster consists of individual containers for controller, database, REST API, submitter, and worker nodes. Run multiple clusters simultaneously with shared networking, and organize them into separate realms, each with its own networks, DNS and keys, for parallel CI jobs or independent projects.

### System containers

Unlike typical Docker containers that run a single application process, sind nodes are full system containers running systemd as init — closely emulating bare-metal machines. Services like munge, sshd, and slurmctld start and interact exactly as they would on real nodes, with proper service dependencies, process supervision, and signal handling. This means you can apply the same configuration management tools you use on bare metal — Ansible, Chef, Puppet, Salt — directly to sind nodes. An [unmanaged cluster]({{< relref "/guides/unmanaged-cluster" >}}) leaves Slurm itself to them, for end-to-end tests of your Slurm provisioning.

### Made to be broken

A cluster is the place to try what you would not try on a production cluster. With the default settings, nodes mount no directory of your machine, and have a limit for CPU and memory. So a mistake in a node does not change your files or the settings of your machine. Options such as `--data DIR` open your machine to the nodes, and sind tells you when you use them.

sind is not a sandbox for code that you do not trust. [Security Considerations]({{< relref "/security" >}}) says what the defaults protect, and what they do not.

### Designed for CI/CD

sind runs on standard GitHub Actions runners with the runner's Docker daemon — without `--privileged` containers or custom runner images. The [sind-action](https://github.com/GSI-HPC/sind-action) GitHub Action installs sind and creates clusters in a single workflow step. Use realms to keep parallel matrix jobs on the same runner apart.

### Multiple Slurm versions

[Official node images]({{< relref "/container-images/building-images#official-images" >}}) cover the supported Slurm release lines, 26.11, 26.05 and 25.11, on linux/amd64 and linux/arm64, each with a full MPI stack. Pin a release line, test against several, or bring your own image.

### Worker lifecycle

Dynamically add and remove worker nodes from running clusters. Test how your workloads react to nodes joining and leaving — without touching the controller.

### Job accounting, users and identity

A [db node]({{< relref "/configuration/node-definitions#database-node" >}}) runs MariaDB and slurmdbd, so job accounting, `sacct` and `sacctmgr` work as on a production cluster. sind also creates [Linux users and groups, Slurm accounts and associations]({{< relref "/guides/users" >}}) with their limits, and lets you choose where the nodes resolve the users: in local accounts on every node, through nss_slurm on the workers, or from auth/slurm tokens with sackd on the login node.

### REST API

An [api node]({{< relref "/guides/rest-api" >}}) runs slurmrestd, Slurm's REST API daemon, with JWT authentication (Slurm 26.05 and later), so portals, workflow engines and tests can drive the cluster over HTTP.

### CVMFS

With `storage.cvmfs`, every node [mounts `/cvmfs`]({{< relref "/guides/cvmfs" >}}) read-only, from the Docker host or a CVMFS Docker volume plugin, and repositories mount on demand as on bare metal.

### Monitoring

With `monitoring: true`, or `sind create cluster --monitoring`, a [monitoring stack]({{< relref "/guides/monitoring" >}}) of Prometheus, Loki and Grafana collects the cluster's Slurm metrics, its nodes' resource use and their journals, with dashboards for clusters, nodes, services, users and logs (Slurm 26.05 and later). The stack is shared by the realm's clusters.

### Web UI

[`sind ui`]({{< relref "/web-ui" >}}) serves a web UI on 127.0.0.1 that shows the realms, clusters, nodes, networks and the runs of sind commands, and updates live. It says what needs a look and which fix to try first, such as a restart of a service that failed. Its pages and dialogs create clusters, add workers, power nodes, restart services and delete, and show the exact `sind` command first, so the UI also teaches the CLI. `sind ui --demo` shows made-up clusters without Docker.

### Connect outside containers

`sind connect container` attaches containers that sind did not create, such as the nodes of a [kind cluster]({{< relref "/guides/kind" >}}), to a realm's mesh and every cluster network, and `sind get coredns-config` prints the CoreDNS server block that forwards the realm's zone to sind's DNS server.

### Power cycle simulation

Shutdown, reboot, freeze, and power-cycle individual nodes to simulate real-world failure scenarios. Validate your fault-tolerance strategies before they matter.

### Minimal dependencies

sind needs nothing but Docker Engine on a Linux host and a container image. Install a single binary and you're ready to go. sind is also usable as a Go library for embedding cluster management into your own tooling.

### AI-ready via MCP

sind includes a built-in [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server that exposes its CLI commands as tools for AI assistants. Run `sind mcp start` to let tools like Claude, VS Code Copilot, or Cursor create clusters, check status, and manage nodes on your behalf. Register sind with your editor in one command — `sind mcp claude enable`, `sind mcp vscode enable`, or `sind mcp cursor enable`.

## Cite sind

If you use sind in your research, please cite it. The DOI [10.5281/zenodo.25877913](https://doi.org/10.5281/zenodo.25877913) stands for all versions of sind, and its Zenodo page lists the DOI of each release. GitHub shows the citation in APA and BibTeX under "Cite this repository" on the [repository page](https://github.com/GSI-HPC/sind), from its `CITATION.cff`.

## Next steps

Ready to try it? Head to the [Getting Started]({{< relref "getting-started" >}}) section to install sind and create your first cluster.
