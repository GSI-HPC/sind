# CLAUDE.md

sind (Slurm in Docker) is a Go CLI and library that creates and manages containerized
Slurm clusters, inspired by kind. `DESIGN.md` is the authoritative design document
(CLI surface, config schema, networking, naming); `docs/content/` is the Hugo docs site.
Personal, uncommitted instructions belong in `CLAUDE.local.md` (gitignored).

## Branches and PRs

- Feature and fix PRs target `next`. `main` only moves at release, when the maintainer
  updates it from `next` and pushes a tag `vX.Y.Z`. The Release workflow builds and
  attests the binaries into a draft release (`.goreleaser.yaml`), which the maintainer
  publishes. Then the maintainer starts the Deploy docs workflow once: part 1 of the
  tour is recorded again, because it installs the latest release.
- The release prep PR also sets `softwareVersion` and `datePublished` of `codemeta.json`
  to the new release; the Release workflow fails for a tag that `softwareVersion` does
  not name.
- Exception: changes that only take effect on the default branch (e.g.
  `.github/dependabot.yml`) target `main`.
- Update a feature branch by rebasing it onto its PR target (never merge the target in),
  then `git push --force-with-lease`.
- Never push to `main`/`next`, create tags or releases, or merge PRs.
- Ask the maintainer before commenting on issues or PRs, and never @-mention anyone.
- `.claude/skills/steward` has the PR/CI routine; `.claude/skills/update-image-deps`
  finds and applies pending Slurm and other image-dependency updates,
  `.claude/skills/bump-image-deps` covers a single bump.

## Commands

```bash
make build                   # ./sind-<os>-<arch>
make lint                    # golangci-lint v2 (.golangci.yml, gosec, gofmt + goimports)
go mod download && make test # unit tests, -race, sandboxed with firejail
make test-integration        # needs Docker; SIND_TEST_IMAGE overrides sind-node:latest
go vet -tags integration ./... # compile-check integration tests without Docker
make check-coverage          # go-test-coverage thresholds (.testcoverage.yml)
make lint-docs               # markdownlint-cli2 on docs/content
make check-docs              # Hugo build of docs/ (shortcodes, templates, relref), then its links and anchors
make check-ui                # Chromium opens each docs shot on the sind ui demo, starts a run, then 8 tabs at once; a page fault fails
make test-js                 # node --test on internal/ui/jstest: the page scripts of sind ui
make lint-ci                 # actionlint on .github/workflows, shellcheck on *.sh, image-updates.sh test
make audit-ci                # zizmor on the workflows and dependabot.yml (.github/zizmor.yml)
make check-citation          # cffconvert on CITATION.cff; codemeta.json must agree with it
FUZZTIME=1m make fuzz        # every fuzz target, one after the other (default 30s each)
make mutation                # mutation score of MUTATION_PACKAGES (gremlins; minutes, no gate)
make check-models            # TLC on the TLA+ models in spec/tla (needs Java)
goreleaser release --snapshot --clean # release binaries and checksums.txt into dist/
```

- `make test` runs inside firejail with systemctl, docker, ssh, resolvectl and polkit
  tools blacklisted; a unit test that forgets to inject a mock fails instead of touching
  the host. Prime the module cache first because firejail breaks DNS.
- Coverage: every file under `pkg/` and `internal/` must stay at 100%, except the
  os/exec wrappers `pkg/cmdexec/{exec,stream}.go` that only integration tests reach;
  other packages 50%, total 80%.
- Cloud sessions have no Docker daemon and may lack firejail
  (`apt-get install -y firejail`); integration tests then only run in CI.
- If golangci-lint fails with "the Go language version ... used to build golangci-lint
  is lower than the targeted Go version", rebuild the version that the Lint job of
  `.github/workflows/ci.yml` pins with the toolchain that `go.mod` selects (its
  `toolchain` line), from the repository root:
  `GOTOOLCHAIN=$(go env GOVERSION) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@<version>`.

## Code conventions

- Every Go file starts with `// SPDX-License-Identifier: LGPL-3.0-or-later`.
- `cmd/sind` stays thin (arg parsing, flags, output); logic lives in `pkg/cluster`.
- Every external command goes through `cmdexec.Executor`, except `dockerExec` and
  `dockerExecTied` in `cmd/sind/ssh.go`, which hand the terminal to `docker exec`/`docker
  logs` through os/exec (tested with the fake docker driven by `SIND_TEST_DOCKER_*`), and
  the browser opener of `sind ui`, which go-clikit's `launch.Detached` starts; unit tests use
  `internal/mock.Executor` (FIFO `AddResult` or `OnCall` dispatcher for concurrent code).
- Dual-mode tests: `mode_unit_test.go` (`!integration`) and `mode_integration_test.go`
  (`integration`) provide the per-package helpers.
- A package that starts goroutines has a `main_test.go` with `goleak.VerifyTestMain`:
  a goroutine that a test leaves fails the package.
- testify: `require` for fatal checks, `assert` otherwise. Wrap errors with
  `fmt.Errorf("context: %w", err)`. Use strong types for Docker identifiers.
- Follow the "CLI Design Guidelines" in `DESIGN.md` (verb-noun commands, positional
  cluster names, silent mutations, `-o json` on every `get` subcommand).
- Golden files in `cmd/sind/testdata` state the commands, flags and `SIND_*` variables
  (`cli.txt`) and the JSON output of each command that has one (`json/`). After an
  intended change, write them again with `go test ./cmd/sind -update` and review the diff.
- Package map and patterns: `docs/content/contributing/architecture-guide.md`.

## Docs

Keep `DESIGN.md` and `docs/content/` in sync with code changes in the same PR: CLI
flags and output samples, config schema, labels, versions. `next` publishes a preview
docs site; `main` publishes the release docs. `.github/workflows/docs.yml` builds both
into one Pages artifact (`main` at `/`, `next` at `/next/`).

The site uses the [Hextra](https://imfing.github.io/hextra/) theme, a Hugo module pinned
in `docs/go.mod` (`hugo server` in `docs/` fetches it with Go). Use its shortcodes
(`callout`, `tabs`/`tab name="…"`, `cards`); `docs/assets/css/custom.css` holds the
brand colours and fonts, `docs/layouts/landing.html` the home page, and
`docs/data/features.yaml` its feature cards.

Task pages show their steps for the CLI or the web UI, as the reader selects: a
`ways` block with `cli` and `ui` inside, `uishot "NAME"` for a screenshot of a shot in
`tools/screenshots/shots.yaml`, and `webui: none` in the front matter of a page the UI
cannot do. When a change to `sind ui` changes such steps, update them in the same PR.
The docs workflow takes the screenshots (`make docs-shots` locally); never commit them.
The UI Pages job of CI opens the same shots on each pull request (`make check-ui`): a
page that throws an exception, calls `console.error` or has a request that fails, fails it.
See "Documentation" in `docs/content/contributing/conventions.md`.

The sind tour, nine short videos made with the
[avatars](https://github.com/dennisklein/avatars) library, is on `docs/content/tour.md`
and the landing page; `{{< tour-link N >}}` links a page to part N. `video/README.md` has
its sources, and how a change is made. The Tour workflow records its terminals and its
pages of `sind ui` from real runs and renders it, so never commit recordings or videos.
When a change alters a command, an output or a page that the tour shows, update its
video in the same PR. The library's skills come from the plugin in
`.claude/settings.json`.

## Commits

- Conventional Commits `<type>(<scope>): <description>`; types `feat fix docs style
  refactor test chore build ci`. One logical change per commit; bullet-list bodies that
  state what changed and why, no development narrative.
- Close issues with `Closes #N` in the commit body; they close once the commit reaches
  `main`.
- Commits by Claude Code are authored as `Claude <noreply@anthropic.com>` and carry a
  `Co-Authored-By: Claude …` trailer. Keep both; the README AI disclosure relies on them.

## Citation metadata

`CITATION.cff` feeds GitHub's "Cite this repository" and the Zenodo record of each
release (title, abstract, authors, keywords, license; Zenodo takes the version and date
from the release). `codemeta.json` feeds the ESCAPE OSSR and has the same metadata plus
the version and date. `make check-citation` checks that both agree. Do not add
`.zenodo.json`: Zenodo then ignores `CITATION.cff`. Authors are people only.

## sind-action

[GSI-HPC/sind-action](https://github.com/GSI-HPC/sind-action) drives this CLI in CI:
the release assets `sind-linux-amd64`/`sind-linux-arm64` and `checksums.txt` (one
sha256 line per asset), their build provenance attestation (made by the attest step of
`.github/workflows/release.yml` itself, at the release tag, on a GitHub-hosted runner),
the `releases/latest` redirect, `sind version --json` (its `version` field), the root
`-v` flag, `sind doctor`, `sind create cluster [NAME] --config [--pull[=false]] [--wait]`,
`sind get cluster` (`sind status` before v0.9.0), `sind delete cluster --all`, and
`SIND_REALM`. Removing, renaming or moving any of these needs a matching sind-action
change; `cmd/sind/contract_test.go` states the list as tests, so change it with the
list. sind-action sets `SIND_VERBOSITY` for the whole job, and `SIND_VERSION` and
`SIND_VERIFY` for its install step: no `SIND_*` variable of sind may take these names.
