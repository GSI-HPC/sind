---
weight: 110
title: "Installation"
description: "Prerequisites and installation instructions"
toc: true
webui: none
webuiNote: "sind ui is a command of sind: install sind first. Its [Doctor page](../../web-ui/pages/#doctor) shows the checks of `sind doctor`. The steps on this page are for the CLI."
---

## Prerequisites

- Linux on x86-64 or ARM64, with the unified cgroup v2 hierarchy at `/sys/fs/cgroup`, mounted with `nsdelegate`.
- Docker Engine 28.0 or later on that host, rootful and without `userns-remap`, with a Docker CLI of the same release.
- A user that can run `docker ps` without `sudo`, usually as a member of the `docker` group. This access amounts to root on the host.
- For 10 or more nodes on the host, in one cluster or in several: `fs.inotify.max_user_instances` of at least 1024. The kernel's default is 128, and raising it takes root (see [Container exits with code 255]({{< relref "/troubleshooting/container-exit-255" >}})).

`sind doctor` checks the Docker Engine, the daemon, cgroup v2 with `nsdelegate` and the inotify limit (see [Verify](#verify)).

## Install

{{< tabs >}}
{{< tab name="Pre-built binary (Linux)" >}}

Releases include binaries for linux/amd64 and linux/arm64. The commands below install the amd64 one; on 64-bit ARM, use `sind-linux-arm64` instead.

Download the binary and check it before you install it:

```bash
curl -fLO https://github.com/GSI-HPC/sind/releases/latest/download/sind-linux-amd64
gh attestation verify sind-linux-amd64 --repo GSI-HPC/sind \
  --signer-workflow GSI-HPC/sind/.github/workflows/release.yml
```

Each release publishes a build provenance attestation for its binaries, and the [GitHub CLI](https://cli.github.com/) checks with it that sind's release workflow built the download. `gh attestation verify` needs a signed-in `gh` (`gh auth login`, or `GH_TOKEN` in the environment); without one, use the checksum route below. `--signer-workflow` matters: with `--repo` alone, any workflow of the repository would pass. Use gh 2.102.0 or later. Older releases match `--signer-workflow` only as a prefix, and 2.92.0 and earlier send your token to TUF mirror hosts. Without the GitHub CLI, compare the download with the release's `checksums.txt`. That only detects a corrupted download, as the checksums come from the same release:

```bash
curl -fLO https://github.com/GSI-HPC/sind/releases/latest/download/checksums.txt
sha256sum --check --ignore-missing checksums.txt
```

System-wide installation into `/usr/local/bin`:

```bash
# install sets mode 755 and copies to the target directory
sudo install ./sind-linux-amd64 /usr/local/bin/sind
```

Per-user installation into `~/.local/bin`:

```bash
install -D ./sind-linux-amd64 ~/.local/bin/sind
```

> Most distributions include `~/.local/bin` in `$PATH` by default, but only
> if the directory exists at login time. You may need to log out and back in
> after creating it.

{{< /tab >}}
{{< tab name="mise" >}}

Install the release binary for your platform (linux/amd64 or linux/arm64) with [mise](https://mise.jdx.dev/):

```bash
mise use -g github:GSI-HPC/sind
```

Drop `-g` to pin sind in the current project's `mise.toml` instead. mise checks the download against its published digest and verifies the release's build provenance attestation.

{{< /tab >}}
{{< tab name="From source" >}}
Build and install with Go 1.26 or later:

```bash
go install github.com/GSI-HPC/sind/cmd/sind@latest
```

{{< /tab >}}
{{< /tabs >}}

## Verify

Check that sind is installed and your system meets the prerequisites:

```bash
sind doctor
```

This checks the Docker Engine version, the daemon's mode, where the daemon runs, the cgroup configuration, the inotify limit and, when systemd-resolved runs, the polkit rule for host DNS, and prints fix instructions if anything is missing. The Docker host, inotify and DNS policy checks only warn.

sind runs on the Docker host itself. Docker Desktop, whose daemon runs in a VM, and a daemon on another host, through `DOCKER_HOST` or a `docker context`, are not supported; `sind doctor` warns about them (see [Docker host]({{< relref "/usage/diagnostics#docker-host" >}})).

sind needs a rootful Docker daemon. Rootless Docker and a daemon with `userns-remap` are not supported: Docker refuses the `--security-opt writable-cgroups=true` that every sind node runs with. `sind doctor` reports both, and `sind create cluster` refuses them before it pulls an image. sind itself needs no root privileges and starts no privileged containers; it uses the Docker daemon your user can reach. Setting up the host can take root, such as to raise its inotify limit for 10 or more nodes (see [Prerequisites](#prerequisites)).

## Container image

sind requires a container image with systemd, munge, sshd, and Slurm installed. The default image is the official image published with your sind release, for sind v0.19.0 for example:

```
ghcr.io/gsi-hpc/sind-node:v0.19.0
```

It carries the newest Slurm release line that release supports and is published for linux/amd64 and linux/arm64. sind installed with `go install` at a release (`@vX.Y.Z`, or `@latest`), or built with `make build` in a clean checkout of a release tag, defaults to that release's image too; built from any other commit (`go install ...@main`, `make build` between releases) it defaults to `ghcr.io/gsi-hpc/sind-node:latest` instead, the newest supported release line. To stay on a specific release line, set `defaults.image` in the cluster configuration to its tag, e.g. `ghcr.io/gsi-hpc/sind-node:25.11`. See [Official images]({{< relref "/container-images/building-images#official-images" >}}) for the available tags.

sind pulls the image when it creates your first cluster, and after a sind upgrade, whose default image has a new tag. Subsequent creates reuse the cached image — use `--pull` to force a fresh pull:

```bash
sind create cluster --pull
```

Besides the node image, each realm's mesh runs `coredns/coredns:1.15.0` (DNS) from Docker Hub, and its SSH relay runs sind's default node image whatever `defaults.image` says. A realm with a [monitored]({{< relref "/guides/monitoring" >}}) cluster also runs `grafana/grafana:13.4.1`, `prom/prometheus:v3.17.0`, `grafana/loki:3.7.11` and `grafana/alloy:v1.23.0` from Docker Hub. Hosts that cannot reach Docker Hub or ghcr.io need these images preloaded.

See [Container Images](../../container-images/building-images/) for details on building custom images.
