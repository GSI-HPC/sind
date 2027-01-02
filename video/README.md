# The sind tour

Nine short videos about sind for the docs site: an overview of the idea, and
eight parts that show sind at work. The
[avatars](https://github.com/dennisklein/avatars) library draws, voices and
renders them; this directory is an avatars project. The tour is a high-level
overview. Tutorials and guides in depth are something else: give them other
names and another place on the site.

| Video | Shows |
| --- | --- |
| `tour` | what sind is for, and its terms: node, cluster, mesh, realm |
| `tour-1-first-cluster` | install, create, run jobs, delete |
| `tour-2-reach-your-nodes` | `sind ssh`, plain ssh, port forwards, host DNS, node sets |
| `tour-3-break-things` | `sind power`, logs, controller failover |
| `tour-4-slurm-services` | accounts and users, the REST API, MPI, monitoring |
| `tour-5-your-own-setup` | images, config, workers, unmanaged clusters |
| `tour-6-web-ui` | `sind ui` |
| `tour-7-automate` | CI, realms, kind, progress for scripts |
| `tour-8-ai-assistant` | the MCP server |

The docs show them on `docs/content/tour.md` and on the landing page
(`docs/layouts/_partials/tour.html`). `docs/data/tour.yaml` names the parts,
and a page with the details links to its part with `{{< tour-link N >}}`.

## How a video is made

```text
record/record.sh                          (a host with Docker)
  ├─ recordings/NAME.json ─► NAME.cast    commands, run for real in a terminal
  └─ captures/NAME.json ──► NAME/*.jpg    pages of the running sind ui and Grafana
                                 │
script.json (narration) ────────┤
index.html  (scenes) ───────────┴─► avatars ci ─► docs/static/videos/ID.webm, .jpg, .vtt
                                                   docs/data/videos/ID.json
```

The Tour workflow (`.github/workflows/tour.yml`) does all of it on GitHub
runners. It runs for a pull request that changes `video/`, whose videos are
then artifacts of the run (`tour-video-ID`), and for the Deploy docs workflow.
Recordings and renders stay in the Actions cache: a render is made again when
its video changed, the recordings when `record/` or one of the lists changed,
or when a sind release is published, because part 1 installs it. (mise
installs no release of the last 24 hours by default; the list of that recording
turns this off.)
Nothing that these steps make is committed.

`record/record.sh` runs the scenario once, in the order of the script, with the
cluster configs of `record/scenario/`. `record/setup-host.sh` prepares a runner
for it; it changes system settings, so do not run it on your own machine. A
change of sind alone does not record again. When an output or a page that the
tour shows changes, also change a file in `record/` or the list, so that the
pull request records it, and look at its videos.

## Change a video

The avatars guides cover [the scenes and the
acting](https://github.com/dennisklein/avatars/blob/v0.2.1/docs/authoring.md),
[the narration](https://github.com/dennisklein/avatars/blob/v0.2.1/docs/voice.md)
and [the commands](https://github.com/dennisklein/avatars/blob/v0.2.1/docs/pipeline.md).
Claude Code gets the library's skills from `.claude/settings.json`.

```bash
cd video
npm ci
npx avatars voice-setup                  # once: the voice model, about 350 MB
npx avatars voice tour-3-break-things    # after a change of script.json
npx avatars check tour-3-break-things    # errors, text that is too fast to read, monotony
npx avatars render tour-3-break-things --draft
```

Without Docker, take the recordings of a run of the Tour workflow: unpack its
artifact `tour-recordings` into `video/episodes/`. The lists in `captures/` also
run against `sind ui --demo`, with the URL that it prints in `SIND_UI_URL`,
except the ones that name `ha` or Grafana.

- Every terminal output and every page comes from a real run. `docs/content/tour.md`
  names the scenes that do not.
- Leave enough time to read: `avatars check` measures it. Give a line a pause
  with `read`, or show less.
- Keep "tour" in the names: `series: "sind tour"`, "part N" in the intro, and
  TOUR N on the poster. Keep the middle of the overview's poster free for the play
  button, and its bottom for the controls. The overview shows the posters of the parts
  (`episodes/tour/covers/` has a copy of each, because the renderer follows no symlinks).
- `lexicon.json` has the pronunciation of `sind`; words of Slurm and Linux are
  in the packs of the library.
- The voice is AI-generated. The player says so, and `docs/content/tour.md` too.

## Update avatars

Run `npm install 'github:dennisklein/avatars#vX.Y.Z'` in `video/` (after an edit of
`package.json` alone, npm keeps the old commit in the lock file), and set the same version
in `.github/workflows/tour.yml` (the commit of the tag), `docs/go.mod`
(`hugo mod get github.com/dennisklein/avatars@vX.Y.Z` in `docs/`) and
`.claude/settings.json`. Every video is then rendered again.
