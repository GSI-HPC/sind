---
weight: 352
title: "MCP Integration"
description: "Using sind with AI assistants via the Model Context Protocol"
webui: none
webuiNote: "The MCP server runs the commands of the CLI. The steps on this page are for the CLI."
---

sind includes a built-in [Model Context Protocol](https://modelcontextprotocol.io/) (MCP) server that exposes its CLI commands as tools for AI assistants. This lets tools like Claude, VS Code Copilot, or Cursor create clusters, check status, manage workers, and control node power states through natural language.

{{< tour-link 8 >}}

## Quick setup

Register sind with your editor:

```bash
# Claude Desktop
sind mcp claude enable

# VS Code
sind mcp vscode enable

# Cursor
sind mcp cursor enable
```

Claude Code has its own command, which registers sind's stdio server under the name `sind` (`claude mcp remove sind` removes it):

```bash
claude mcp add sind -- sind mcp start
```

To unregister:

```bash
sind mcp claude disable
sind mcp vscode disable
sind mcp cursor disable
```

`enable` adds an entry named `sind` that runs `sind mcp start` and changes nothing else in the editor's configuration: its other settings, the other servers, comments and formatting stay. The entry runs sind by the absolute path of the binary you ran `enable` with, so run `enable` again after you move sind or install it somewhere else. Run again, `enable` keeps the entry's environment, its realm among it, with a value that is no string, such as `8080`, as the string `"8080"`, and settings you added such as `disabled` or `autoApprove`; `--env`, `--realm` and `SIND_REALM` change the variables they name, and the command's arguments are those of the flags you give, `--log-level` among them. `disable` removes the entry, and fails if there is none. Before either changes the file, it copies it to `<file>.<YYYYMMDD-HHMMSS>.bak` next to it; a backup is never overwritten. A file that names a server twice is left alone with an error that names it, since your editor reads the last of the two; remove one by hand.

`sind mcp <editor> list` shows the MCP servers registered with that editor, each with its command or URL; when there are none, it says so on stderr with the file it read, `No MCP servers found in "<path>".` `enable` takes `--server-name` (default `sind`), `--log-level`, `--config-path` and `--env KEY=VALUE`, and for VS Code and Cursor `--workspace` to register sind in the workspace settings (`.vscode/mcp.json`, `.cursor/mcp.json`) instead; see `sind mcp <editor> enable --help`. `enable` checks what it writes, as the tools would fail on a value they refuse: `--env SIND_REALM` must be a valid realm name, `--env SIND_CLUSTER` a valid cluster name, `SIND_PULL` `true` or `false`, `SIND_WAIT` a duration such as `5m`, `SIND_OUTPUT` `human` or `json`, `SIND_VERBOSE` a number, and `--log-level` one of `debug`, `info`, `warn` and `error`, and `--server-name` and `--config-path` must not be empty. An empty `--env` value is written unchecked, as sind takes it as unset: `--env SIND_WAIT=` clears a `SIND_WAIT` the entry kept. The editor starts sind with its own environment, not your shell's, so `sind --realm ci mcp claude enable` writes `SIND_REALM=ci` into the entry to serve the realm `ci`, as `sind --realm ci mcp start` does for a server you start yourself. An exported `SIND_REALM` is written the same way, unless `--env SIND_REALM=...` names the realm. `--env SIND_CLUSTER=dev` makes `dev` the cluster of the tool calls that name none; an exported `SIND_CLUSTER` is not written.

## Manual configuration

If you prefer to configure the MCP server manually, add the following to the MCP config of Claude Desktop or Cursor:

```json
{
  "mcpServers": {
    "sind": {
      "command": "sind",
      "args": ["mcp", "start"]
    }
  }
}
```

VS Code's `mcp.json`, the file that `sind mcp vscode enable` writes, keeps its servers under `servers`, each with a `type`:

```json
{
  "servers": {
    "sind": {
      "type": "stdio",
      "command": "sind",
      "args": ["mcp", "start"]
    }
  }
}
```

VS Code calls this format deprecated, and forwards its servers to Copilot. Copilot's own files, `~/.copilot/mcp-config.json` and `.mcp.json` at the root of the workspace, take the `mcpServers` form with `"type": "stdio"` and `"tools": ["*"]` in the entry, which makes all of sind's tools available.

## Available tools

Every sind command is exposed as an MCP tool, except:

- command groups such as `sind get`, which only print help
- `sind help`, `sind completion` and the `sind mcp` commands
- `sind enter` and `sind ssh`, which need an interactive terminal
- `sind ui`, which serves the web UI until you stop it
- `sind get ssh-private-key` and `sind get auth-key`, which print secrets

The tools take the same arguments and flags as the commands, except `-v`, `sind logs --follow`, `--progress` and `--progress-log`, which a tool call cannot use. Flags go in the call's `flags` object; a call that puts a flag in `args` is refused, except for the command after `--` in `sind_exec`. A flag left out of a call is not given, as on the command line: `sind_logs` without `tail` returns the whole log, with `"tail": 0` none, and `sind_create_cluster` without `wait` or `pull` takes [`SIND_WAIT` and `SIND_PULL`]({{< relref "/usage/environment#wait-and-pull" >}}) of the server's environment, as the command does. So does `sind_power_on` without `wait`, which does not wait when `SIND_WAIT` is not set. A tool call has no stdin, so `sind_create_cluster` takes `config` as the path of a file the server can read, not `-`.

Tool calls draw no [progress]({{< relref "/usage/progress" >}}) and name no event log: the server runs them with `SIND_PROGRESS=none` and without `SIND_PROGRESS_LOG`, whatever its own environment says, so a tool's stderr holds what the command writes without progress. A call that comes with a progress token gets the progress of its command as MCP progress notifications: the number of targets that have ended, of how many the command expects, and a line such as `starting: 3/16 done, 1 failed`. A command that counts no targets sends none. A call that creates, deletes, connects, disconnects or powers still appends to the [activity log]({{< relref "/usage/progress#the-activity-log" >}}), like the same command on a shell. Its error lines carry no time stamp, as in `ERRO cluster "dev" not found in realm "sind"`.

Each tool tells the client what it does, so that the client can decide when to ask before calling it: the `get` tools, `sind_logs`, `sind_doctor` and `sind_version` are marked read-only; `sind_power_on`, `sind_power_unfreeze` and `sind_connect_container` only restore or add; `sind_create_*`, `sind_delete_*`, `sind_disconnect_container`, `sind_exec` and the other `sind_power_*` tools are marked destructive. The create tools are destructive because their flags decide what runs on your Docker host (see [Security](#security)).

The `sind_get_*` tools and `sind_doctor` always return JSON: the server runs them with `-o json`, so they take no `-o` flag.

Each tool call returns the command's stdout, stderr and exit status (`exitCode`). A call whose arguments or flags sind rejects exits `2`, a flag in `args` among them, and `sind_exec` returns the exit status of the command it ran. A call whose command exits non-zero is also marked as an error (`isError: true`); see [Exit Status]({{< relref "/usage/exit-status" >}}). Of a stdout or stderr longer than 2 MiB, a call returns the first and the last MiB, with a line `[N bytes truncated]` between them, so give `sind_logs` a `tail` for a long log. A flag the tool does not have fails the validation of the call's input before sind runs, with an error result and no `exitCode`.

A client that cancels a call of a read-only tool or of `sind_exec` gets its answer at once: the server stops the sind process and the docker command it runs. The command `sind_exec` started in the node runs on until it ends, since Docker cannot stop it, so bound a long one with `timeout`, as in `"args": ["--", "timeout", "60", "srun", "hostname"]`. A cancelled call of a tool that changes state stops as Ctrl-C stops sind: it stops waiting for another command's realm lock at once, rolls back a create that has begun, and answers when it has, with exit status `130`. A server that you stop ends its running calls in the same way, and exits when they have ended. With `sind mcp stream`, a client that loses its connection does not cancel its calls, as it can resume the stream: they run on until they end.

To see the full list:

```bash
sind mcp tools
```

This exports the tool definitions to `mcp-tools.json`. The tools follow the naming convention `sind_<command>_<subcommand>`, for example:

| Tool | Description |
|---|---|
| `sind_create_cluster` | Create a Slurm cluster |
| `sind_create_worker` | Add worker nodes to a cluster |
| `sind_delete_cluster` | Delete a cluster |
| `sind_get_cluster` | Show cluster health status |
| `sind_get_nodes` | List the nodes of a cluster, or of every cluster of the realm |
| `sind_get_realms` | List all realms |
| `sind_get_mesh` | Show mesh infrastructure info |
| `sind_get_monitoring` | Show the realm's monitoring stack |
| `sind_power_shutdown` | Gracefully shut down nodes (docker stop) |
| `sind_power_reboot` | Gracefully reboot nodes (shutdown, then on) |
| `sind_exec` | Run a command on the submitter or controller |

## HTTP mode

For multi-client setups, sind can serve MCP over HTTP:

```bash
sind mcp stream --port 8080
```

The stream listens on `127.0.0.1` unless `--host` names another address; an empty `--host` is an error. With `--host 0.0.0.0` the first line it prints ends in `(all interfaces)`, and the URL in it stays `http://localhost:PORT/`, where a client on this machine connects. Every request needs the header `Authorization: Bearer <token>`; without it the stream answers `401 Unauthorized`. Loopback keeps other hosts out, but not the other users of your machine, and every tool runs sind with your Docker access, so the token is what keeps them from creating containers as you.

The token comes from `SIND_MCP_TOKEN`. When that is not set, the stream generates a new random token at every start and writes it, readable only by you, to `mcp-token` in sind's state directory (`$XDG_STATE_HOME/sind`, by default `~/.local/state/sind`). It prints where the token is, never the token itself, and a client configuration to stderr:

```
MCP server listening on http://127.0.0.1:8080/
Bearer token in /home/alice/.local/state/sind/mcp-token (new at every start; set SIND_MCP_TOKEN to keep one)
Client config: {"type": "http", "url": "http://127.0.0.1:8080/", "headers": {"Authorization": "Bearer <token>"}}
```

For example, with Claude Code:

```bash
claude mcp add --transport http sind http://127.0.0.1:8080/ \
  --header "Authorization: Bearer $(cat ~/.local/state/sind/mcp-token)"
```

The file holds the token of one stream: a second stream that runs at the same time, for example for another realm on another port, fails unless you set `SIND_MCP_TOKEN` for it.

Set `SIND_MCP_TOKEN` (printable ASCII, no spaces, at least 16 characters) to keep one token across restarts, for example from a password manager: `SIND_MCP_TOKEN=$(openssl rand -hex 32) sind mcp stream`. The token travels in clear text over HTTP, so pass `--host 0.0.0.0` (all interfaces) only on a network you trust, or put a TLS proxy in front of the stream. A proxy on the same host must send `Host: localhost`: the stream refuses a request from the loopback address for another host name with `403`, which protects it from DNS rebinding. `sind mcp start` (stdio) needs no token: only the program that started it can talk to it.

## Security

The MCP server gives its client root in the nodes, and no more of your machine unless you allow it. An AI client reads what jobs write, and text in a job's output can talk it into a call. So the server refuses a call that opens your machine to nodes:

| Call | Refused |
|---|---|
| `sind_create_cluster` | a host directory, from `data`, a config file or `SIND_DATA`; `capAdd`, `devices` or `securityOpt` in a config file |
| `sind_create_worker` | `cap-add`, `device` or `security-opt`, unless empty. Without them, a new worker gets what the cluster's newest worker has |
| `sind_connect_container` | every call, as it connects nodes with a container that is not sind's |

The refused call says why, so that the client can leave the setting out or ask you. To allow these calls, start the server with `--host-access`, or set `SIND_MCP_HOST_ACCESS=true` in its environment:

```bash
sind mcp claude enable --env SIND_MCP_HOST_ACCESS=true
```

With it, one call amounts to root on your machine: a cluster with `data: "/"`, and then `sind_exec`. Approve a create call only after you read its flags.

Some limits stay in both modes:

- `sind_exec` runs any command as root in a node. In a cluster that you created with a shared directory or more privileges, that includes what you opened.
- The client can create a cluster from any image, and can read any config file that the server can read.
- A client that can run commands on your machine, such as Claude Code, can use `docker` without sind. The server cannot limit that.
- Leaving out `sind get ssh-private-key` and `sind get auth-key` keeps those secrets out of routine tool output, but a client can read them from the nodes with `sind_exec`.

Give an agent the sind tools only where you would let it run sind yourself.
