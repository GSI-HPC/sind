---
name: bump-image-deps
description: Bump Slurm or another source-built component (UCX, PMIx, PRRTE, Open MPI, libjwt) in the sind-node images, or add or drop a Slurm release line. Updates SLURM_RELEASES or the version ARGs, sha256 checksums, docker-bake.hcl, and every doc and test reference. Use when a new Slurm point release or release line is out or an issue asks to update a node-image component.
---

# Bump a node-image component

`update-image-deps` finds the pending bumps (`.github/scripts/image-updates.sh`) and
drives them into one PR; this skill is the procedure for each one.

`Dockerfile` builds these from source, each pinned by version and sha256, or for
libjwt, which published no release tarball for 1.18.4, by version and git commit.
Slurm's version and checksum are build args without defaults; `SLURM_RELEASES` in
`docker-bake.hcl` sets them for each image, one entry per supported release line,
newest line first. The first entry is also tagged `latest`, the default image of
sind built from a commit between releases, and at each sind release `vX.Y.Z`, the
default of sind built from that release (its binaries, `go install`, library callers).

| Component | ARG | Tarball URL |
|-----------|-----|-------------|
| Slurm | `SLURM_RELEASES` entry (`version`, `sha256`) | `https://download.schedmd.com/slurm/slurm-${V}.tar.bz2` |
| UCX | `UCX_VERSION` | `https://github.com/openucx/ucx/releases/download/v${V}/ucx-${V}.tar.gz` |
| PMIx | `PMIX_VERSION` | `https://github.com/openpmix/openpmix/releases/download/v${V}/pmix-${V}.tar.bz2` |
| PRRTE | `PRRTE_VERSION` | `https://github.com/openpmix/prrte/releases/download/v${V}/prrte-${V}.tar.bz2` |
| Open MPI | `OMPI_VERSION` | `https://download.open-mpi.org/release/open-mpi/v5.0/openmpi-${V}.tar.bz2` |
| libjwt | `LIBJWT_VERSION`, `LIBJWT_COMMIT` | tag `v${V}` of `https://github.com/benmcollins/libjwt.git`; `LIBJWT_COMMIT` is the commit it points to (`git ls-remote https://github.com/benmcollins/libjwt 'v${V}^{}'`). Stay on 1.x: Slurm's auth/slurm uses the 1.x API, which libjwt 3 dropped |

The realm mesh's DNS image is not part of the node image: `dnsImage` in
`pkg/mesh/mesh.go` pins `coredns/coredns:<version>`. Bump it on its own, check the
release notes for Corefile or `SIGUSR1` reload changes, and update the tag in
`DESIGN.md`, `docs/content/architecture/docker-resources.md` and
`docs/content/getting-started/installation.md`.

The ompi-builder stage of the `Dockerfile` patches `ompi/mca/pml/ob1/pml_ob1_recvfrag.c`
of Open MPI (a fragment for a communicator that ob1 has not added yet, which crashes
`MPI_Init`). A bump of `OMPI_VERSION` keeps the patch while the new version lacks the fix,
and drops it, with its comment, once the release has it; the build fails when the two
conditions that the patch changes are not there exactly twice.

The monitoring stack's images are not part of the node image either: `GrafanaImage`,
`PrometheusImage`, `LokiImage` and `AlloyImage` in `internal/observability/observability.go`
pin `grafana/grafana`, `prom/prometheus`, `grafana/loki` and `grafana/alloy`. Bump each
one on its own, in a commit of its own, and read its release notes for changes to what
sind generates or relies on: Alloy's configuration syntax and components
(`internal/observability/alloy.go`, golden file `testdata/sind.alloy`), Prometheus's flags and
remote-write receiver, Loki's configuration, and Grafana's environment variables,
provisioning, bundled datasource plugins, anonymous access and dashboard JSON. Keep
Grafana on the standard image (not `-slim`) and no variant suffix on any of them. A bump
changes the stack's fingerprint, so existing stacks are recreated at the next monitored
create. The monitoring integration test, `TestMonitoring` in
`pkg/cluster/monitoring_integration_test.go`, is the real check (CI, as it needs Docker);
`.github/workflows/ci.yml` pulls the images that `go run ./tools/images` prints from
Google's mirror, and `.github/scripts/image-updates.sh` reads the four
`<Name>Image = "<image>"` lines, so keep that form.
Update the tag in `DESIGN.md` (the Monitoring Stack table),
`docs/content/architecture/docker-resources.md` and the offline preload list in
`docs/content/getting-started/installation.md`, and Grafana's also in the
`sind get monitoring -o json` samples of `DESIGN.md` and
`docs/content/usage/diagnostics.md`. When the major or minor version changes, also
update the series under "Supported Versions" in `DESIGN.md`, which a grep for the old
tag does not find.

sind discovers the Slurm version from the image at runtime (`slurmctld -V` in an
ephemeral container, see `internal/slurm/version.go`), so a bump needs no Go code changes,
only the files below. With Docker, `docker run --rm <new image> slurmctld -V` must print
`slurm <X.Y.Z>`.

## Steps

1. **Pick the version.** Slurm tags on GitHub look like `slurm-25-11-8-1`, which means
   version `25.11.8`:
   `git ls-remote --tags https://github.com/SchedMD/slurm 'slurm-25-11-*'`.
   Bump each entry within its release line. Add a release line only when an issue
   asks for it: insert it as the first entry, since that one becomes `latest` (and, at
   the next sind release, `vX.Y.Z`, the release binaries' default image), and
   review the generated `slurm.conf` and `cgroup.conf` (`internal/slurm/config.go`) and the
   Dockerfile's `configure` flags against its `RELEASE_NOTES.md`. Dropping a line
   removes its entry; its published tags stay but are no longer rebuilt. Adding or
   dropping a line also updates the release lines listed in `README.md` and under
   "Supported Versions" in `DESIGN.md`. slurmrestd builds only from 26.05 on, with
   Rocky's llhttp (25.11 knows only the nodejs http-parser): dropping 25.11 removes the
   `"slurm 25."*` case of the Dockerfile's build check and the 26.05 notes on the `api`
   node in `DESIGN.md` and `docs/content/`.
2. **Checksum the exact tarball the Dockerfile downloads:** `curl -fsSL <url> | sha256sum`.
   GitHub's auto-generated source archives differ from SchedMD's tarballs, so never use
   them. If the host is unreachable (cloud sessions may block `download.schedmd.com`),
   stop and tell the maintainer. Never guess or drop the checksum.
3. **Cross-check the new pin against a source that does not share the download host,**
   so a tarball replaced upstream at bump time is not pinned as genuine:
   - UCX, PMIx, PRRTE, Open MPI: the `sha256` of the same version in Spack's recipe,
     `https://raw.githubusercontent.com/spack/spack-packages/develop/repos/spack_repo/builtin/packages/<ucx|pmix|prrte|openmpi>/package.py`,
     or, if Spack lacks the version, another distribution's recorded checksum (Fedora
     dist-git `sources`, a conda-forge recipe).
   - Slurm: Spack builds from GitHub archives, so compare the extracted tarball with the
     `slurm-X-Y-Z-1` tag of `https://github.com/SchedMD/slurm` (generated files such as
     `configure` and `Makefile.in` may differ), and with the checksum SchedMD's download
     page or a distribution lists.
   - libjwt: confirm the commit from `git ls-remote` on the GitHub tag page, and with
     `git verify-tag` if the tag is signed.
   - Never use the `digest` the GitHub releases API reports for an asset: GitHub computes
     it from the uploaded file, so it follows a replaced asset.
   - Name the source that matched in the commit body. If none matches, stop and tell the
     maintainer.
4. **Edit:**
   - Slurm: the `version` and `sha256` of the release line's `SLURM_RELEASES` entry
     in `docker-bake.hcl`, and the tag table under "Official images" in
     `docs/content/container-images/building-images.md`. The Dockerfile needs no change.
   - Other components: both `ARG <NAME>_VERSION=` lines in `Dockerfile` (the builder
     stage and the final stage that sets the image labels) and the component's
     `ADD --checksum=sha256:` line. `docker-bake.hcl` does not list them. When the
     major or minor version changes, also update the component's series under
     "Supported Versions" in `DESIGN.md`, which a grep for the old full version does
     not find.
   - every other occurrence of the old version: `grep -rn '<old>' --exclude-dir=.git .`
     The grep is the list. For Slurm it finds `DESIGN.md`, pages under `docs/content/`,
     the web UI's demo
     (`internal/ui/demo/`) and tests in `cmd/sind`, `pkg/cluster`, `internal/slurm` and
     `internal/ui`. For Slurm, grep for the release line too (e.g.
     `grep -rnE '26\.05\.[0-9]+' --exclude-dir=.git .`): it finds a version that an
     earlier bump left behind, which the grep for the old version misses.
   - `docker buildx bake --print` shows the resulting targets, build args and tags.
5. **Check:** `go mod download && make test` and `make lint-docs`.
6. **Commit:** `build(image): bump slurm to X.Y.Z` with bullets for the version, the
   checksum and the source that confirmed it, and the docs/test references, plus
   `Closes #N` if there is an issue. Precedent: commit `53347ed` (from before
   `SLURM_RELEASES`).
7. **PR to `next`.** Link the release notes
   (`https://github.com/SchedMD/slurm/releases/tag/slurm-X-Y-Z-1`). The CI Integration
   Test builds the image of every release line from its tarball, on linux/amd64 and
   linux/arm64, and runs the integration suite against each. That is the real verification, since cloud sessions have no Docker.
