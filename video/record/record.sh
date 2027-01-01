#!/usr/bin/env bash
# SPDX-License-Identifier: LGPL-3.0-or-later
#
# Record the terminals and the pages of sind ui that the sind tour shows.
#
# Runs the scenario once, in the order below, on a host that setup-host.sh has
# prepared: `avatars record` runs the commands of a recordings/<name>.json of
# an episode for real, and `avatars capture` takes the stills of a
# captures/<name>.json from a running sind ui. Both write beside their lists.
# The scenario creates clusters in the realms sind and ci, and deletes them at
# the end.
set -euo pipefail

video=$(cd "$(dirname "$0")/.." && pwd)
work="$HOME/sind-demo" # the prompt of the recordings names it
mkdir -p "$work"
cp "$video"/record/scenario/* "$work/"
mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh"

# The commands read no SIND_* variable of the job.
while IFS= read -r name; do unset "$name"; done < <(compgen -e | grep '^SIND_' || true)

ui_pid=
cleanup() {
  [ -z "$ui_pid" ] || kill "$ui_pid" 2>/dev/null || true
  sind delete cluster --all || true
  SIND_REALM=ci sind delete cluster --all || true
}
trap cleanup EXIT

# An episode by its number, and the names of its recordings or captures.
rec() { (cd "$video" && npx avatars record "$(basename episodes/tour-"$1"-*)" "${@:2}"); }
cap() { (cd "$video" && npx avatars capture "$(basename episodes/tour-"$1"-*)" "${@:2}"); }

# The cluster dev: install, create, run jobs, reach its nodes.
rec 1 install
rec 1 doctor
rec 1 config
rec 1 create
rec 1 enter
rec 1 submit
rec 1 history
rec 2 ssh
# Part 2 shows this file. An SSH config of your own stays as it is, and needs the
# line at its top.
include='Include ~/.local/state/sind/*/ssh_config'
[ -e "$HOME/.ssh/config" ] ||
  printf '%s\n' "$include" '' 'Host login' '  User alice' >"$HOME/.ssh/config"
if [ "$(head -n 1 "$HOME/.ssh/config")" != "$include" ]; then
  echo "the first line of ~/.ssh/config must be: $include" >&2
  exit 1
fi
rec 2 config
rec 2 dns
rec 2 forward
rec 5 workers
rec 3 freeze
rec 2 reboot
rec 5 delworkers
rec 4 users

# The cluster ha: its backup controller takes over.
(cd "$work" && sind create cluster --config ha.yaml)
rec 3 cut
timeout 180 bash -c "until sind get cluster ha | grep -q 'backup[*]'; do sleep 2; done"

# The realm ci, with a cluster of its own.
(cd "$work" && SIND_REALM=ci sind create cluster </dev/null)
rec 7 realm
rec 7 plain

# A create that fails, for the web UI: its image does not exist.
if (cd "$work" && sind create cluster --config bench.yaml); then
  echo "the cluster bench should have failed" >&2
  exit 1
fi

# The web UI. The recording ends its sind ui; the captures get another one.
rec 6 start
log=$(mktemp)
(cd "$work" && exec sind ui) >"$log" 2>&1 &
ui_pid=$!
SIND_UI_URL=$(timeout 30 bash -c "until grep -o 'http://127[^ ]*' '$log'; do sleep 0.2; done")
export SIND_UI_URL
cap 3 needs logs
cap 2 connect
cap 4 mon
cap 5 form
cap 6 overview nodes failed find
cap 1 new # creates the cluster lab

rec 1 delete
