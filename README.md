<p align="center">
  <img src="docs/static/images/sind-icon-tagline.svg" alt="sind — Slurm in Docker" width="200" />
</p>

<p align="center">
  <strong>Create and manage containerized <a href="https://slurm.schedmd.com/">Slurm</a> clusters for development, testing, teaching, and CI/CD workflows.</strong>
</p>

<p align="center">
  <a href="https://gsi-hpc.github.io/sind/getting-started/installation/"><strong>🚀 Getting Started</strong></a>&nbsp;&nbsp;&nbsp;&nbsp;<a href="https://gsi-hpc.github.io/sind/"><strong>📖 Documentation</strong></a>
</p>

<p align="center">
  <a href="https://gsi-hpc.github.io/sind/tour/"><img src="https://gsi-hpc.github.io/sind/videos/tour.jpg" alt="The video tour of sind" width="720" /><br /><strong>▶ Watch the tour</strong></a>
</p>

---

Inspired by [kind](https://kind.sigs.k8s.io/) (Kubernetes in Docker), **sind** offers a familiar CLI experience for quickly spinning up and tearing down Slurm clusters. [Related tools](https://gsi-hpc.github.io/sind/introduction/related-tools/) describes how sind compares to other ways to run a Slurm cluster for development and tests, such as Docker Compose setups, virtual machines and Slurm on Kubernetes.

## Features

- **Multi-node, multi-cluster & multi-realm** — run controller, database, REST API, submitter, and worker nodes side by side, run multiple clusters with shared networking, and keep independent ones apart in realms
- **System containers** — full systemd-based nodes that emulate bare metal, compatible with Ansible, Chef, and other config management tools; [unmanaged clusters](https://gsi-hpc.github.io/sind/guides/unmanaged-cluster/) leave Slurm itself to them
- **Made to be broken** — with the default settings, nodes mount no directory of your machine, and have a limit for CPU and memory. So a mistake in a node does not change your files or the settings of your machine. sind is not a sandbox for code that you do not trust: see [Security Considerations](https://gsi-hpc.github.io/sind/security/)
- **Designed for CI/CD** — runs on standard GitHub Actions runners with the runner's Docker daemon, without `--privileged` containers; [sind-action](https://github.com/GSI-HPC/sind-action) sets up clusters in a single step
- **Multiple Slurm versions** — [official node images](https://gsi-hpc.github.io/sind/container-images/building-images/#official-images) for the supported Slurm release lines (26.11, 26.05 and 25.11) on linux/amd64 and linux/arm64, each with a full MPI stack, or bring your own image
- **Job accounting, users and identity** — a [db node](https://gsi-hpc.github.io/sind/configuration/node-definitions/#database-node) runs MariaDB and slurmdbd; [users, groups and Slurm accounts](https://gsi-hpc.github.io/sind/guides/users/) with limits, and identity modes from local accounts to nss_slurm and auth/slurm
- **REST API** — slurmrestd on an [api node](https://gsi-hpc.github.io/sind/guides/rest-api/) with JWT authentication (Slurm 26.05 and later)
- **CVMFS** — [mount `/cvmfs`](https://gsi-hpc.github.io/sind/guides/cvmfs/) read-only on every node, from the Docker host or a volume plugin
- **Monitoring** — an opt-in [Prometheus, Loki and Grafana stack](https://gsi-hpc.github.io/sind/guides/monitoring/) per realm collects Slurm's metrics, the nodes' resource use and their journals, with dashboards for clusters, nodes, services, users and logs (Slurm 26.05 and later)
- **Web UI** — [`sind ui`](https://gsi-hpc.github.io/sind/web-ui/) shows realms, clusters, nodes and runs live in your browser, says what needs a look and which fix to try first, and shows the exact `sind` command before it runs one
- **Connect outside containers** — attach containers such as [kind nodes](https://gsi-hpc.github.io/sind/guides/kind/) to a realm's mesh and cluster networks
- **Worker lifecycle** — dynamically add and remove worker nodes from running clusters
- **Power cycle simulation** — shutdown, reboot, freeze, and power-cycle nodes to simulate real-world failure scenarios
- **Minimal dependencies** — just Docker Engine on a Linux host and a sind container image; usable as both a CLI tool and a Go library, whose public API is the packages under `pkg/` (see [Dual use](https://gsi-hpc.github.io/sind/architecture/overview/#dual-use) for its stability)
- **AI-ready via MCP** — built-in [MCP](https://modelcontextprotocol.io/) server lets AI assistants manage your Slurm clusters

## Quick start

With Docker 28 or later on a Linux host with cgroup v2:

```bash
curl -fLo sind https://github.com/GSI-HPC/sind/releases/latest/download/sind-linux-amd64
sudo install sind /usr/local/bin/sind
mkdir sind-demo && cd sind-demo
sind create cluster && sind exec -- sinfo
```

Every node mounts a Docker volume as `/data`. To see the files of your jobs on your machine, create the cluster with `--data .`, which shares the working directory.

See the [installation guide](https://gsi-hpc.github.io/sind/getting-started/installation/) to verify the download or install on ARM64, and `sind doctor` to check the host.

## Citation

[![DOI](https://zenodo.org/badge/DOI/10.5281/zenodo.25877913.svg)](https://doi.org/10.5281/zenodo.25877913)

If you use sind in your research, please cite it. The DOI [10.5281/zenodo.25877913](https://doi.org/10.5281/zenodo.25877913) stands for all versions of sind, and its Zenodo page lists the DOI of each release. GitHub shows the citation in APA and BibTeX under "Cite this repository" on the [repository page](https://github.com/GSI-HPC/sind), from [CITATION.cff](CITATION.cff).

## AI disclosure

This project is developed with the help of AI coding tools. Since September 2026, changes written by Anthropic's Claude Code agent are committed as `Claude <noreply@anthropic.com>` and/or carry a `Co-Authored-By: Claude …` trailer; earlier AI-assisted commits are not individually marked.

## License

sind is licensed under the [GNU Lesser General Public License v3.0](LICENSE).

Copyright © GSI Helmholtzzentrum für Schwerionenforschung GmbH
