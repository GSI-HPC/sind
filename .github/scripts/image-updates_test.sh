#!/usr/bin/env bash
# SPDX-License-Identifier: LGPL-3.0-or-later
#
# Tests of image-updates.sh on a tree of pins of its own, with a fake git
# whose tags are one release newer than each pin.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/image-updates.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# tree DIR: the files that hold the pins.
tree() {
  mkdir -p "$1/pkg/mesh" "$1/internal/observability"
  cat >"$1/docker-bake.hcl" <<'HCL'
variable "SLURM_RELEASES" {
  default = [
    {
      version = "25.05.3"
      sha256  = "0"
    },
    {
      version = "25.11.1"
      sha256  = "0"
    },
  ]
}
HCL
  cat >"$1/Dockerfile" <<'DOCKERFILE'
ARG UCX_VERSION=1.19.0
ARG PMIX_VERSION=5.0.9
ARG PRRTE_VERSION=3.0.12
ARG OMPI_VERSION=5.0.8
ARG LIBJWT_VERSION=1.18.4
DOCKERFILE
  cat >"$1/pkg/mesh/mesh.go" <<'GO'
const dnsImage = "coredns/coredns:1.12.4"
GO
  cat >"$1/internal/observability/observability.go" <<'GO'
	AlloyImage = "grafana/alloy:v1.10.2"
	PrometheusImage = "prom/prometheus:v3.5.0"
	LokiImage = "grafana/loki:3.5.5"
	GrafanaImage = "grafana/grafana:12.1.1"
GO
}

# The fake git answers git ls-remote --tags URL with the tags of its repository.
mkdir "$tmp/bin"
cat >"$tmp/bin/git" <<'SH'
#!/usr/bin/env bash
case "$3" in
  */SchedMD/slurm) tags="slurm-25-05-3-1 slurm-25-05-4-1 slurm-25-11-1-1" ;;
  */openucx/ucx) tags="v1.19.0" ;;
  */openpmix/openpmix) tags="v5.0.9 v6.0.0" ;;
  */openpmix/prrte) tags="v3.0.12" ;;
  */open-mpi/ompi) tags="v5.0.8" ;;
  */benmcollins/libjwt) tags="v1.18.4 v3.2.0" ;;
  */coredns/coredns) tags="v1.12.4" ;;
  */grafana/alloy) tags="v1.10.2" ;;
  */prometheus/prometheus) tags="v3.5.0" ;;
  */grafana/loki) tags="v3.5.5" ;;
  */grafana/grafana) tags="v12.1.1" ;;
  *) exit 2 ;;
esac
for tag in $tags; do printf '0000\trefs/tags/%s\n' "$tag"; done
SH
chmod +x "$tmp/bin/git"
export PATH="$tmp/bin:$PATH" GITHUB_BASE=https://example.invalid

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# Every pin read: an update in a Slurm line and a new PMIx line; libjwt
# reports no new line.
tree "$tmp/ok"
out=$("$script" "$tmp/ok") || fail "the script failed on a complete tree"
want=$(printf 'update\tslurm\t25.05.3\t25.05.4\nnew-line\tpmix\t5.0.9\t6.0.0')
[[ "$out" == "$want" ]] || fail "output of a complete tree:"$'\n'"$out"$'\n'"want:"$'\n'"$want"

# A pin that cannot be read fails the script, rather than show a new line
# for the version that is pinned.
for broken in "sed -i /LIBJWT/d Dockerfile" \
  "sed -i s/dnsImage/DNSImage/ pkg/mesh/mesh.go" \
  "sed -i /version/d docker-bake.hcl"; do
  rm -rf "$tmp/broken"
  tree "$tmp/broken"
  (cd "$tmp/broken" && $broken)
  if out=$("$script" "$tmp/broken" 2>"$tmp/err"); then
    fail "$broken: the script passed with $out"
  fi
  grep -q "image-updates: no pin found in" "$tmp/err" || fail "$broken: $(cat "$tmp/err")"
  [[ -z "$out" ]] || fail "$broken: output $out"
done
echo "ok   image-updates.sh"
