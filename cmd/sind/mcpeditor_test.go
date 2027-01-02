// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readMCPConfig returns the servers of an editor configuration and the
// file's other top-level members.
func readMCPConfig(t *testing.T, path, key string) (servers map[string]map[string]any, rest map[string]any) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &rest))
	raw, err := json.Marshal(rest[key])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &servers))
	delete(rest, key)
	return servers, rest
}

// backups returns the backups of the configuration file at path.
func backups(t *testing.T, path string) []string {
	t.Helper()
	matches, err := filepath.Glob(path + ".*.bak")
	require.NoError(t, err)
	return matches
}

func TestMCPEnable_KeepsTheRestOfTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	orig := `{"globalShortcut":"Ctrl+Space","preferences":{"x":1},` +
		`"mcpServers":{"other":{"command":"x","cwd":"/w","disabled":true,"autoApprove":["t"]}}}`
	require.NoError(t, os.WriteFile(path, []byte(orig), 0o644))

	stdout, stderr, err := executeCommand("mcp", "claude", "enable", "--config-path", path)
	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)

	exe, err := os.Executable()
	require.NoError(t, err)
	servers, rest := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{"globalShortcut": "Ctrl+Space", "preferences": map[string]any{"x": float64(1)}}, rest)
	assert.Equal(t, map[string]map[string]any{
		"other": {"command": "x", "cwd": "/w", "disabled": true, "autoApprove": []any{"t"}},
		"sind":  {"command": exe, "args": []any{"mcp", "start"}},
	}, servers)

	require.Len(t, backups(t, path), 1)
	backup, err := os.ReadFile(backups(t, path)[0])
	require.NoError(t, err)
	assert.Equal(t, orig, string(backup))

	// Enabled again, the file does not change and gets no new backup.
	_, _, err = executeCommand("mcp", "claude", "enable", "--config-path", path)
	require.NoError(t, err)
	assert.Len(t, backups(t, path), 1)
}

func TestMCPEnable_VSCodeWorkspaceWithComments(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir(".vscode", 0o755))
	path := filepath.Join(".vscode", "mcp.json")
	require.NoError(t, os.WriteFile(path, []byte("{\n  // servers of this workspace\n  \"servers\": {},\n}\n"), 0o644))

	_, _, err := executeCommand("mcp", "vscode", "enable", "--workspace", "--server-name", "slurm")
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "// servers of this workspace")
	assert.Contains(t, string(data), "\"slurm\": {\n      \"type\": \"stdio\",")

	stdout, _, err := executeCommand("mcp", "vscode", "list", "--workspace")
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	assert.Equal(t, "NAME   COMMAND\nslurm  "+exe+" mcp start\n", stdout)

	_, _, err = executeCommand("mcp", "vscode", "disable", "--workspace", "--server-name", "slurm")
	require.NoError(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "{\n  // servers of this workspace\n  \"servers\": {},\n}\n", string(data))
}

func TestMCPEnable_Environment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	_, _, err := executeCommand("--realm", "ci", "mcp", "cursor", "enable", "--config-path", path,
		"--env", "PATH=/opt/bin", "--env", "SIND_REALM=ci", "--log-level", "debug")
	require.NoError(t, err)

	servers, _ := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, "stdio", servers["sind"]["type"])
	assert.Equal(t, []any{"mcp", "start", "--log-level", "debug"}, servers["sind"]["args"])
	assert.Equal(t, map[string]any{"PATH": "/opt/bin", "SIND_REALM": "ci"}, servers["sind"]["env"])
	assert.Empty(t, backups(t, path), "a new file needs no backup")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Run again, enable keeps the environment, and the flags change what
	// they name; the arguments are the flags' alone.
	_, _, err = executeCommand("--realm", "dev", "mcp", "cursor", "enable", "--config-path", path, "--env", "TOKEN=t")
	require.NoError(t, err)
	servers, _ = readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{"PATH": "/opt/bin", "SIND_REALM": "dev", "TOKEN": "t"}, servers["sind"]["env"])
	assert.Equal(t, []any{"mcp", "start"}, servers["sind"]["args"])
}

// TestMCPEnable_ToolVariables checks that enable writes the variables the
// tools read when their values are ones the tools take.
func TestMCPEnable_ToolVariables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	_, _, err := executeCommand("mcp", "cursor", "enable", "--config-path", path,
		"--env", "SIND_PULL=true", "--env", "SIND_WAIT=5m", "--env", "SIND_OUTPUT=json", "--env", "SIND_VERBOSE=2",
		"--env", "SIND_CLUSTER=dev", "--env", "SIND_PROGRESS=bogus")
	require.NoError(t, err)
	servers, _ := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{
		"SIND_PULL": "true", "SIND_WAIT": "5m", "SIND_OUTPUT": "json", "SIND_VERBOSE": "2",
		"SIND_CLUSTER": "dev", "SIND_PROGRESS": "bogus",
	}, servers["sind"]["env"], "mcp start sets SIND_PROGRESS for its tools")
}

// TestMCPEnable_KeepsTheEntrysSettings checks that enable, run again as
// after sind moved, keeps the realm and environment of the entry and the
// settings sind does not write.
func TestMCPEnable_KeepsTheEntrysSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude_desktop_config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"sind":{"command":"/old/sind","args":["mcp","start"],`+
		`"env":{"SIND_REALM":"ci","FOO":"bar"},"disabled":true,"autoApprove":["sind_get_clusters"]}}}`), 0o600))

	_, _, err := executeCommand("mcp", "claude", "enable", "--config-path", path)
	require.NoError(t, err)

	exe, err := os.Executable()
	require.NoError(t, err)
	servers, _ := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{
		"command":     exe,
		"args":        []any{"mcp", "start"},
		"env":         map[string]any{"SIND_REALM": "ci", "FOO": "bar"},
		"disabled":    true,
		"autoApprove": []any{"sind_get_clusters"},
	}, servers["sind"])
}

// TestMCPEnable_EmptyVariables checks that enable writes an empty --env
// value unchecked, as the tools take it as unset, so that it clears a
// variable the entry keeps.
func TestMCPEnable_EmptyVariables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"sind":{"command":"/old/sind","args":["mcp","start"],`+
		`"env":{"SIND_WAIT":"5m","SIND_CLUSTER":"dev"}}}}`), 0o600))

	_, _, err := executeCommand("mcp", "cursor", "enable", "--config-path", path,
		"--env", "SIND_WAIT=", "--env", "SIND_PULL=", "--env", "SIND_OUTPUT=", "--env", "SIND_VERBOSE=",
		"--env", "SIND_CLUSTER=", "--env", "SIND_REALM=")
	require.NoError(t, err)
	servers, _ := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{
		"SIND_WAIT": "", "SIND_PULL": "", "SIND_OUTPUT": "", "SIND_VERBOSE": "",
		"SIND_CLUSTER": "", "SIND_REALM": "",
	}, servers["sind"]["env"])

	// An empty SIND_REALM names the default realm.
	_, _, err = executeCommand("--realm", "sind", "mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_REALM=")
	require.NoError(t, err)
	servers, _ = readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, "sind", servers["sind"]["env"].(map[string]any)["SIND_REALM"])
	_, _, err = executeCommand("--realm", "ci", "mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_REALM=")
	require.ErrorContains(t, err, "--realm ci and --env SIND_REALM= name different realms")
	assert.True(t, cobratree.IsUsage(err))
}

// TestMCPEnable_KeepsAnEnvironmentOfOtherTypes checks that an entry whose
// fields enable cannot all read keeps its environment, with a value that
// is no string as its JSON text.
func TestMCPEnable_KeepsAnEnvironmentOfOtherTypes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"sind":{"type":"stdio","command":"/old/sind",`+
		`"args":["mcp","start",1],"env":{"SIND_REALM":"ci","PORT":8080}}}}`), 0o600))

	_, _, err := executeCommand("mcp", "cursor", "enable", "--config-path", path)
	require.NoError(t, err)

	servers, _ := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{"SIND_REALM": "ci", "PORT": "8080"}, servers["sind"]["env"])
	assert.Equal(t, []any{"mcp", "start"}, servers["sind"]["args"])
}

// TestMCPEnable_RealmFromEnvironment checks that enable records the realm
// in effect, which an exported SIND_REALM sets as --realm does, unless
// --env names one.
func TestMCPEnable_RealmFromEnvironment(t *testing.T) {
	t.Setenv("SIND_REALM", "ci")
	path := filepath.Join(t.TempDir(), "mcp.json")
	_, _, err := executeCommand("mcp", "cursor", "enable", "--config-path", path)
	require.NoError(t, err)
	servers, _ := readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{"SIND_REALM": "ci"}, servers["sind"]["env"])

	path = filepath.Join(t.TempDir(), "mcp.json")
	_, _, err = executeCommand("mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_REALM=dev")
	require.NoError(t, err)
	servers, _ = readMCPConfig(t, path, "mcpServers")
	assert.Equal(t, map[string]any{"SIND_REALM": "dev"}, servers["sind"]["env"])

	t.Setenv("SIND_REALM", "Bad_Realm")
	_, _, err = executeCommand("mcp", "cursor", "enable", "--config-path", path)
	require.ErrorContains(t, err, `SIND_REALM: invalid realm name "Bad_Realm"`)
	assert.False(t, cobratree.IsUsage(err), "the environment is no command line")
}

func TestMCPEnable_UsageErrors(t *testing.T) {
	// An empty --config-path must not fall through to the default files.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	path := filepath.Join(t.TempDir(), "mcp.json")
	tests := []struct {
		args    []string
		wantErr string
	}{
		{
			[]string{"--realm", "ci", "mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_REALM=dev"},
			"--realm ci and --env SIND_REALM=dev name different realms",
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--workspace"},
			"--config-path and --workspace are mutually exclusive",
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_REALM=Bad_Realm"},
			`--env SIND_REALM: invalid realm name "Bad_Realm"`,
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_CLUSTER=Dev"},
			`--env SIND_CLUSTER: invalid cluster name "Dev"`,
		},
		// The values the tools would refuse, failing every call.
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_PULL=maybe"},
			`--env SIND_PULL: invalid SIND_PULL value "maybe": want true or false`,
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_MCP_HOST_ACCESS=maybe"},
			`--env SIND_MCP_HOST_ACCESS: invalid SIND_MCP_HOST_ACCESS value "maybe": want true or false`,
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_WAIT=5"},
			`--env SIND_WAIT: invalid SIND_WAIT value "5": want a duration with a unit`,
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_WAIT=-1m"},
			"--env SIND_WAIT: SIND_WAIT must not be negative, got -1m",
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_OUTPUT=yaml"},
			`--env SIND_OUTPUT: invalid SIND_OUTPUT value "yaml": want human or json`,
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_VERBOSE=high"},
			`--env SIND_VERBOSE: invalid SIND_VERBOSE value "high": want a number, such as 2 for -vv`,
		},
		{
			// The first variable, by name, that fails.
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--env", "SIND_WAIT=x", "--env", "SIND_PULL=x"},
			"--env SIND_PULL: ",
		},
		{
			[]string{"mcp", "cursor", "enable", "--config-path", path, "--log-level", "bogus"},
			`invalid --log-level value "bogus": want debug, info, warn or error`,
		},
		{[]string{"mcp", "cursor", "enable", "--config-path", path, "--server-name", ""}, "--server-name must not be empty"},
		{[]string{"mcp", "cursor", "disable", "--config-path", path, "--server-name", ""}, "--server-name must not be empty"},
		{[]string{"mcp", "cursor", "enable", "--config-path", ""}, "--config-path must not be empty: give a file, or leave the flag out for the default one"},
		{[]string{"mcp", "cursor", "list", "--config-path", ""}, "--config-path must not be empty"},
		{[]string{"mcp", "claude", "enable", "--workspace"}, "unknown flag: --workspace"},
		{[]string{"mcp", "claude", "disable", "extra"}, "accepts no arguments, received 1 (usage: sind mcp claude disable)"},
	}
	for _, tt := range tests {
		t.Run(tt.wantErr, func(t *testing.T) {
			_, _, err := executeCommand(tt.args...)
			require.ErrorContains(t, err, tt.wantErr)
			assert.True(t, cobratree.IsUsage(err))
		})
	}
	_, err := os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist, "nothing is written")
	entries, err := os.ReadDir(home)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is written")
}

func TestMCPEditor_DefaultPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))

	for _, tt := range []struct{ editor, path, key string }{
		{"claude", filepath.Join(home, "config", "Claude", "claude_desktop_config.json"), "mcpServers"},
		{"vscode", filepath.Join(home, "config", "Code", "User", "mcp.json"), "servers"},
		{"cursor", filepath.Join(home, ".cursor", "mcp.json"), "mcpServers"},
	} {
		t.Run(tt.editor, func(t *testing.T) {
			_, _, err := executeCommand("mcp", tt.editor, "enable")
			require.NoError(t, err)
			servers, _ := readMCPConfig(t, tt.path, tt.key)
			assert.Contains(t, servers, "sind")
		})
	}
}

func TestMCPEditor_NoUserConfigDir(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	_, _, err := executeCommand("mcp", "claude", "list")
	require.ErrorContains(t, err, "locating the Claude Desktop configuration: ")
	assert.False(t, cobratree.IsUsage(err))
}

func TestMCPDisable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"other":{},"sind":{}}}`), 0o644))

	_, _, err := executeCommand("mcp", "claude", "disable", "--config-path", path)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.JSONEq(t, `{"mcpServers":{"other":{}}}`, string(data))
	assert.Len(t, backups(t, path), 1)

	_, _, err = executeCommand("mcp", "claude", "disable", "--config-path", path)
	require.EqualError(t, err, `MCP server "sind" is not registered in `+path)
	assert.False(t, cobratree.IsUsage(err))
	assert.Len(t, backups(t, path), 1)
}

func TestMCPList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{
		"sind":{"command":"/usr/bin/sind","args":["mcp","start"],"env":{"TOKEN":"secret"}},
		"web":{"type":"http","url":"https://example.com/mcp"},
		"evil\u001b]0;x\u0007":{"command":"x"}}}`), 0o644))

	stdout, _, err := executeCommand("mcp", "claude", "list", "--config-path", path)
	require.NoError(t, err)
	assert.Equal(t, "NAME              COMMAND\n"+
		"sind              /usr/bin/sind mcp start\n"+
		"web               https://example.com/mcp\n"+
		`evil\x1b]0;x\x07  x`+"\n", stdout)

	none := filepath.Join(t.TempDir(), "none.json")
	stdout, stderr, err := executeCommand("mcp", "claude", "list", "--config-path", none)
	require.NoError(t, err)
	assert.Equal(t, "NAME  COMMAND\n", stdout)
	assert.Equal(t, "No MCP servers found in \""+none+"\".\n", stderr, "the note names the file, so that a mistyped path shows")
}

// TestMCPEditor_DuplicateServer checks that a file that has a server twice,
// of which an editor reads the last and sind would change the first, is
// left alone with an error that names the server.
func TestMCPEditor_DuplicateServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	orig := `{"mcpServers": {"sind": {"command": "a"}, "sind": {"command": "b"}}}`
	require.NoError(t, os.WriteFile(path, []byte(orig), 0o644))
	for _, sub := range []string{"enable", "disable", "list"} {
		_, _, err := executeCommand("mcp", "claude", sub, "--config-path", path)
		require.EqualError(t, err, "parsing "+path+`: server "sind" is defined more than once in "mcpServers"`, sub)
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, orig, string(data))
}

func TestMCPEditor_LoadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers": [`), 0o644))
	for _, sub := range []string{"enable", "disable", "list"} {
		_, _, err := executeCommand("mcp", "claude", sub, "--config-path", path)
		require.ErrorContains(t, err, "parsing "+path+": ", sub)
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{"mcpServers": [`, string(data))
}
