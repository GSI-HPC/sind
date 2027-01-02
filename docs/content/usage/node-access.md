---
weight: 320
title: "Node Access"
description: "SSH, interactive shells, and command execution"
toc: true
---

{{< tour-link 2 >}}

## ssh

{{< ways >}}
{{< cli >}}

```bash
sind ssh [SSH_OPTIONS] [USER@]NODE [-- COMMAND [ARGS...]]
```

{{< /cli >}}
{{< ui >}}

The web UI has no terminal. Open the cluster, then the **Connect** tab. It shows the commands that open a shell on a node, run a command and use `ssh`. Press **Copy** next to one, and run it in your terminal.

{{< uishot "cluster-connect" >}}

{{< /ui >}}
{{< /ways >}}

SSH into a specific node. SSH options, before or after `NODE`, are passed through to the underlying SSH command. A remote command must follow `--`: `NODE` is the only other argument before it, so `sind ssh worker-0 hostname`, which `ssh` would run as a command, is a usage error. sind's own flags, such as `--realm`, go before `ssh`.

```bash
# Interactive shell
sind ssh controller
sind ssh worker-0.dev

# Run a command
sind ssh worker-0 -- hostname
sind ssh -t worker-0 -- top

# Verbose SSH
sind ssh -v worker-0

# As a cluster user
sind ssh alice@worker-0
```

Internally, `sind ssh` executes SSH via the mesh SSH container:

```bash
docker exec -i [-t] sind-ssh ssh [SSH_OPTIONS] -- <node>.<cluster>.<realm>.sind [COMMAND...]
```

The relay container is `<realm>-ssh`. `-t` is only passed when both stdin and stdout are terminals: through a pseudo-terminal, the output would get CRLF line endings and the remote stderr would arrive on stdout. Output that you capture or redirect, as in `v=$(sind ssh worker-0 -- hostname)` or `sind ssh worker-0 -- cat /etc/hosts > hosts`, therefore comes through unchanged, also in an interactive shell.

Since `ssh` runs in the relay container, the ports and files that SSH options name are the relay's: `-L`, `-R` and `-D` forward ports of the relay container, which your machine cannot reach, and `-i`, `-F` or `-E` name files in it. To forward a port to your machine, run your own `ssh` with the [exported SSH config](#user-ssh-client-integration):

```bash
# localhost:8080 on your machine to port 80 of the controller
ssh -F "$(sind get ssh-config)" -L 8080:localhost:80 controller.default.sind.sind
```

Shell completion is available for both `sind ssh` and `sind exec` — press Tab to complete node and cluster names. Load it with `source <(sind completion bash)`, or the `zsh`, `fish` or `powershell` variant; `sind completion <shell> --help` shows how to install it permanently.

## enter

```bash
sind enter [CLUSTER] [--user USER]
```

Opens an interactive shell on the cluster's submitter node. If no submitter is configured, it connects to the controller instead. The working directory inside the container is the data mount, `/data` unless the cluster config sets another `mountPath`.

```bash
sind enter          # default cluster
sind enter dev      # dev cluster
```

The shell runs as root. On a cluster that shares a directory of your machine, it runs as [your user](#your-user) instead.

## exec

```bash
sind exec [CLUSTER] [--user USER] -- COMMAND [ARGS...]
```

Runs a command on the submitter (or controller). The `--` separator is required. With a terminal at both ends, the command gets a pseudo-terminal, as with `ssh`, so `sind exec -- top` and `sind exec -- srun --pty bash` work; with redirected input or output it runs without one. The working directory inside the container is the data mount and the user is the same as for `enter`.

```bash
sind exec -- sinfo
sind exec -- srun hostname
sind exec dev -- sbatch job.sh
```

## Cluster users

A cluster with [users]({{< relref "/configuration/cluster-config#users-section" >}}) can be used as any of them:

```bash
sind enter --user alice               # shell as alice, in /home/alice
sind exec -u alice -- sbatch job.sh   # command as alice, in /home/alice
sind ssh alice@worker-0               # SSH as alice (ssh -l alice)
ssh -l alice controller               # with the exported ssh_config and host DNS
```

`--user`, or `-u`, runs `docker exec -u USER` in the user's home directory, `/home/USER`, which every node shares. `USER@NODE` passes `-l USER` to SSH. `--user root` runs as root in the data mount. A user name that is not valid exits `2`; one that the cluster does not have fails in docker.

With [identity]({{< relref "/configuration/cluster-config#identity-section" >}}) `nssSlurm`, managed workers do not have the users, and with `clientIds` only the submitter (or, without one, the controller) has them, plus the controllers with `controllerUsers`. Unmanaged nodes have them in every mode. SSH as a user works only to the nodes that have the user. `enter` and `exec` run on the submitter or the controller, which have the users in every mode.

## Exit status

`sind ssh`, `sind enter` and `sind exec` exit with the status of what they run: the remote command, the shell, or the command. They print no error of their own when it fails, since it has written its own.

```bash
sind exec -- sh -c 'exit 3'; echo $?   # 3
sind ssh worker-0 -- false; echo $?    # 1
```

`ssh` exits `255` when it cannot connect. A command line that sind rejects, such as `sind exec` without `--`, exits `2`. See [Exit Status]({{< relref "/usage/exit-status" >}}).

## Interrupted sessions

`sind ssh`, `sind enter` and `sind exec` run through `docker exec`, and Docker has no way to stop what `docker exec` started: Ctrl-C, `timeout` or a closed terminal ends the local `docker` process only. The command runs on in the node, and for `sind ssh` so does the `ssh` in the relay container, until it ends. A command that reads its standard input gets its end and can stop then; any other one runs to its end. `sind logs NODE SERVICE --follow` is different: sind ends its `journalctl` in the node with the local `docker`. Bound a long command in the node itself:

```bash
sind exec -- timeout 60 srun hostname
sind ssh worker-0 -- timeout 60 ./long-job
```

## Data mount

All nodes of a cluster share the directory `/data`, or the `mountPath` of the cluster config, and `sind enter` and `sind exec` start in it. By default it is a Docker volume, which goes away with the cluster: without your choice, no node writes to the files of your machine. In the volume, root and every [cluster user]({{< relref "/configuration/cluster-config#users-section" >}}) can create files.

Use the `--data` flag of `sind create cluster`, or `SIND_DATA`, to share a directory of your machine instead:

| Flag value | Behavior |
|------------|----------|
| `--data volume` (default) | Use a Docker-managed volume |
| `--data .` | Bind-mount the working directory as `/data` |
| `--data /path/to/dir` | Bind-mount the given directory as `/data` |

The directory must exist on the Docker host, which sind expects to be the machine it runs on; `sind create cluster` fails if it does not. The nodes mount it read-write, and jobs write there as [your user](#your-user). `sind create cluster` names the directory in a `Note:` on stderr. When it is `/` or your home directory, it prints a warning instead: it usually means the command ran there by accident.

```bash
# Share the working directory
sind create cluster --data .

# Share the working directory of each create in this shell
export SIND_DATA=.
sind create cluster
```

### Your user

Docker does not map user IDs between a node and a shared directory: a file that root writes there belongs to root on your machine too. So a cluster that shares a directory gets a user with your name, uid and gid, and `sind enter` and `sind exec` run as this user by default. The files that your jobs write in `/data` are then yours:

```bash
sind create cluster --data .
sind exec -- sbatch --wrap hostname   # slurm-1.out belongs to you
sind exec -u root -- dnf install -y gcc-c++   # root, for administration
```

- Use `-u root` for commands that need root, such as `scontrol update`, `systemctl` or `dnf`. Root can change each file in the shared directory, and so can a job that root submits. `sind ssh` also logs in as root.
- The user is called `hostuser` when your name cannot be the name of a cluster user, for example because it has capital letters or the image has an account of this name.
- A user in the config with your uid takes the place of this user.
- See [Share a directory with care]({{< relref "/security#share-a-directory-with-care" >}}) for what a job can do there.
- When you run sind as root, or as another account with a uid below 1000, there is no such user, and the default is root.
- With a Docker volume as `/data`, the default is root.

{{< callout type="info" >}}
`sind ssh` connects via SSH and starts in the user's home directory, not in the data mount. The data mount is still accessible — just `cd /data`. Use `sind enter` or `sind exec` to land in it directly. With `--user alice`, they start in the home directory of alice instead.
{{< /callout >}}

## Command routing

| Command | Target node |
|---------|-------------|
| `sind ssh <node>` | Explicit node |
| `sind enter [cluster]` | Submitter if exists, otherwise the controller in control |
| `sind exec [cluster]` | Submitter if exists, otherwise the controller in control |

On an [unmanaged cluster]({{< relref "/guides/unmanaged-cluster" >}}), sind does not know which controller is in control: without a submitter, `enter` and `exec` target `controller` if it runs, otherwise `controller-backup`.

## User SSH client integration

sind automatically exports SSH configuration per realm to `$XDG_STATE_HOME/sind/<realm>/` (defaulting to `~/.local/state/sind/<realm>/`, which is also used when `XDG_STATE_HOME` is a relative path):

| File | Description |
|------|-------------|
| `ssh_config` | SSH config snippet, with a `Host` block for each node of the realm |
| `id_ed25519` | Private key |
| `known_hosts` | Host keys |
| `lock` | Advisory lock that serializes your commands that create and delete clusters and workers, `sind connect container` and `disconnect container`, and `sind power on`, `reboot` and `cycle`, in the realm; the [realm lock]({{< relref "/configuration/realms#advisory-locking" >}}) on the Docker daemon serializes them with other users' |

The SSH files are updated on every create/delete operation, also on a delete that fails partway, and by a `sind power on`, `reboot` or `cycle` that started nodes, and removed when the last cluster in a realm is deleted; the directory stays, as it holds the `lock` file. Each file is replaced whole, through a temporary file that is renamed into place, the key and `known_hosts` before `ssh_config`, so an `ssh` that runs meanwhile never reads a truncated file or a `Host` block without its key. Only your own sind commands update them: in a realm that you share with another user of the Docker daemon, that user's creates and deletes do not reach your files.

To find the path for your current realm:

```bash
sind get ssh-config
```

Add to the **top** of your `~/.ssh/config` (before any `Host` or `Match` blocks) for a single realm:

```
Include ~/.local/state/sind/sind/ssh_config
```

Or include all realms at once using a wildcard:

```
Include ~/.local/state/sind/*/ssh_config
```

For the default realm `sind`, the generated SSH config also expands the short names of nodes, `<node>` in the `default` cluster and `<node>.<cluster>`, with hostname canonicalization. Other realms get no such directives; use full names such as `controller.dev.ci.sind` there.

```bash
ssh controller                        # → controller.default.sind.sind
ssh controller.dev                    # → controller.dev.sind.sind
ssh controller.default.sind.sind      # full FQDN
scp file.txt worker-0.dev.sind.sind:/tmp/
ssh -L 8080:localhost:80 controller   # port forwarding to your machine
```

The config authenticates to the nodes with sind's key only (`IdentitiesOnly yes`). ssh does not offer them the keys of your ssh-agent, which it would otherwise try first: with six or more of them, the nodes' sshd would end the connection before sind's key got its turn.

The `Include` relies on these OpenSSH behaviours:

- An `Include` after a `Host` or `Match` line belongs to that block and applies only to the hosts it matches, hence its place at the top.
- ssh uses the first value it gets for each option, so the settings for the nodes take precedence over later ones, such as those of a `Host *` block.
- Short names use hostname canonicalization (`CanonicalizeHostname`), only for names shaped like a node's: `controller`, `controller-backup`, `db`, `api`, `submitter` and `worker-*`, alone or followed by `.<cluster>`. For them, ssh looks up `<name>.default.sind.sind` and then `<name>.sind.sind` in the host's DNS and reads the config again for the name it found (see below). Other host names are not looked up.
- ssh puts a host name into a `ProxyCommand` as it was given, and runs the command in a shell. The relay's `ProxyCommand` is therefore set only in the `Host` block of each node, with the node's name written into it, so a host name with shell syntax in it, such as one from a git submodule URL, never reaches a shell (the pattern of CVE-2023-51385; OpenSSH 9.6 and later also refuse such names on the command line). sind rewrites the file whenever it creates or deletes a cluster or a worker in the realm.

{{< callout type="warning" >}}
While a node of that name exists, `ssh controller`, `ssh db` or `ssh db.lab` (with a cluster named `lab`) connect to the sind node, as root, even when your network has a host of that name. Reach such a host by its full name, or include the default realm's `ssh_config` only while you need it.
{{< /callout >}}

Short names need [host DNS resolution]({{< relref "/architecture/networking#host-dns-resolution" >}}) of `*.<realm>.sind`: OpenSSH keeps a canonical name only if the host's resolver finds it, and otherwise falls back to the bare name, which no `Host` block of the exported config matches (`Could not resolve hostname controller`). sind sets up host DNS only with systemd-resolved and the polkit authorization that `sind doctor` checks. Without it, use full names such as `controller.default.sind.sind`, which the relay resolves, or `sind ssh`.
