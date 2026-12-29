// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nodeInspectJSON returns mock docker inspect output for a container with the given IP on the given network.
func nodeInspectJSON(name, ip, network string) string {
	return fmt.Sprintf(`[{"Id":"id","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{}},"NetworkSettings":{"Networks":{"%s":{"IPAddress":"%s"}}}}]`, name, network, ip)
}

func TestGetSSHConfig_Output(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	stdout, _, err := executeCommand("get", "ssh-config")
	require.NoError(t, err)
	assert.Equal(t, "/xdg/state/sind/sind/ssh_config\n", stdout)
}

func TestGetSSHConfig_CustomRealm(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	stdout, _, err := executeCommand("--realm", "ci-42", "get", "ssh-config")
	require.NoError(t, err)
	assert.Equal(t, "/xdg/state/sind/ci-42/ssh_config\n", stdout)
}

func TestGetSSHConfig_XDGFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/user")
	stdout, _, err := executeCommand("get", "ssh-config")
	require.NoError(t, err)
	assert.Equal(t, "/home/user/.local/state/sind/sind/ssh_config\n", stdout)
}

func TestGetClusters_Output(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller,sind.slurm.version=25.11.0",
		},
		testutil.PsEntry{
			ID: "c", Names: "sind-dev-db", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=db,sind.slurm.version=25.11.0",
		},
		testutil.PsEntry{
			ID: "d", Names: "sind-dev-api", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=api,sind.slurm.version=25.11.0",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-dev-worker-0", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=worker,sind.slurm.version=25.11.0",
		},
	), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "clusters")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, []string{"NAME", "NODES", "(S/C/D/A/W)", "SLURM", "STATUS"}, strings.Fields(lines[0]))
	assert.Equal(t, []string{"dev", "4", "(0/1/1/1/1)", "25.11.0", "running"}, strings.Fields(lines[1]))
	assert.Contains(t, stdout, "NAME")
	assert.Contains(t, stdout, "dev")
	assert.Contains(t, stdout, "25.11.0")
	assert.Contains(t, stdout, "running")
}

func TestGetClusters_UnknownSlurmVersion(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller,sind.managed=false",
		},
	), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "clusters")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, []string{"dev", "1", "(0/1/0/0/0)", "-", "running"}, strings.Fields(lines[1]))
}

// TestGetClusters_EscapesLabels checks that a label holding a terminal
// control sequence, as an untrusted image can set it, is printed escaped.
func TestGetClusters_EscapesLabels(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "evil",
			Labels: "sind.cluster=dev,sind.role=controller,sind.slurm.version=25.11.0\x1b]52;c;cm0gLXJmIH4K\x07",
		},
	), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "clusters")
	require.NoError(t, err)
	assert.NotContains(t, stdout, "\x1b")
	assert.NotContains(t, stdout, "\x07")
	assert.Contains(t, stdout, `25.11.0\x1b]52;c;cm0gLXJmIH4K\x07`)
}

func TestCell(t *testing.T) {
	assert.Equal(t, "plain", cell("plain"))
	assert.Equal(t, `a\tb\nc\x1b[2J\u202e`, cell("a\tb\nc\x1b[2J\u202e"))
	assert.Equal(t, "worker", cell(config.RoleWorker))
	assert.Equal(t, "-", cell(""), "an empty cell keeps its column")
}

func TestGetNodes_Output(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-dev-worker-0", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=worker",
		},
	), "", nil)
	m.AddResult(nodeInspectJSON("sind-dev-controller", "10.0.0.2", "sind-dev-net"), "", nil)
	m.AddResult(nodeInspectJSON("sind-dev-worker-0", "10.0.0.3", "sind-dev-net"), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "nodes", "dev")
	require.NoError(t, err)
	assert.Contains(t, stdout, "CONTAINER")
	assert.Contains(t, stdout, "FQDN")
	assert.Contains(t, stdout, "IP")
	assert.Contains(t, stdout, "sind-dev-controller")
	assert.Contains(t, stdout, "controller.dev.sind.sind")
	assert.Contains(t, stdout, "10.0.0.2")
	assert.Contains(t, stdout, "sind-dev-worker-0")
	assert.NotContains(t, stdout, "CLUSTER")
}

// TestGetNodes_ClusterNotFound checks that a cluster that does not exist is
// an error in both formats, as it is for get cluster, so that a typo such as
// get nodes worker-0 (meant get node) is not an empty list.
func TestGetNodes_ClusterNotFound(t *testing.T) {
	for _, args := range [][]string{{"get", "nodes", "dev"}, {"get", "nodes", "dev", "-o", "json"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var m mock.Executor
			m.AddResult("", "", nil)
			m.AddResult("", "Error: No such network: sind-dev-net\n", testutil.ExitCode1(t))

			stdout, _, err := executeWithMock(&m, args...)

			require.Error(t, err)
			assert.ErrorContains(t, err, `cluster "dev" not found in realm "sind"`)
			assert.Empty(t, stdout)
		})
	}
}

// TestGetNodes_ClusterWithoutNodes checks that a cluster whose network is
// left without containers, as after a create that was killed, lists no
// nodes and says so on stderr, as get nodes does for the realm.
func TestGetNodes_ClusterWithoutNodes(t *testing.T) {
	m := &mock.Executor{OnCall: func(args []string, _ string) mock.Result {
		if args[0] == "network" && args[1] == "inspect" {
			return mock.Result{Stdout: `[{"Id":"n1","Name":"ci-dev-net","Driver":"bridge"}]`}
		}
		return mock.Result{}
	}}

	stdout, stderr, err := executeWithMock(m, "--realm", "ci", "get", "nodes", "dev")

	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(stdout, "\n"), "only the header")
	assert.Equal(t, "No nodes found in cluster \"dev\" in realm \"ci\".\n", stderr)

	_, stderr, err = executeWithMock(m, "--realm", "ci", "get", "nodes", "dev", "-o", "json")
	require.NoError(t, err)
	assert.Empty(t, stderr)
}

func TestGetNodes_AllClusters(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-prod-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=prod,sind.role=controller",
		},
	), "", nil)
	m.AddResult(nodeInspectJSON("sind-dev-controller", "10.0.0.2", "sind-dev-net"), "", nil)
	m.AddResult(nodeInspectJSON("sind-prod-controller", "10.1.0.2", "sind-prod-net"), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "nodes")
	require.NoError(t, err)
	assert.Contains(t, stdout, "CONTAINER")
	assert.Contains(t, stdout, "CLUSTER")
	assert.Contains(t, stdout, "FQDN")
	assert.Contains(t, stdout, "sind-dev-controller")
	assert.Contains(t, stdout, "dev")
	assert.Contains(t, stdout, "sind-prod-controller")
	assert.Contains(t, stdout, "prod")
}

// TestGetNodes_WarnsWithoutIPs checks that a listing whose IPs could not be
// read says so on stderr without -v: it printed empty IPs and nothing else.
func TestGetNodes_WarnsWithoutIPs(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller",
		},
	), "", nil)
	m.AddResult("", "daemon busy\x1b[2J", testutil.ExitCode1(t))

	stdout, stderr, err := executeWithMock(&m, "get", "nodes")

	require.NoError(t, err)
	assert.Contains(t, stdout, "sind-dev-controller")
	assert.Equal(t, "Warning: listing the nodes without their IPs: exit status 1: daemon busy\\x1b[2J\n", stderr)
}

func TestGetMungeKey_Removed(t *testing.T) {
	_, _, err := executeCommand("get", "munge-key")
	assert.Error(t, err)
}

func TestGetAuthKey_Output(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(testutil.PsEntry{
		ID: "a", Names: "sind-dev-controller", State: "running",
		Image: "img:1", Labels: "sind.cluster=dev,sind.role=controller",
	}), "", nil)
	m.AddResult(testutil.TarArchive("munge.key", "secret-key"), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "auth-key", "dev")
	require.NoError(t, err)
	assert.Equal(t, "c2VjcmV0LWtleQ==\n", stdout)
}

func TestGetAuthKey_TypeJWT(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running",
			Image: "img:1", Labels: "sind.cluster=dev,sind.role=controller",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-dev-api", State: "running",
			Image: "img:1", Labels: "sind.cluster=dev,sind.role=api",
		},
	), "", nil)
	m.AddResult(testutil.TarArchive("jwt_hs256.key", "jwt-key"), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "auth-key", "dev", "--type", "jwt", "-o", "json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"type": "jwt", "key": "and0LWtleQ=="}`, stdout)
	assert.Equal(t, []string{"cp", "sind-dev-api:/etc/slurm/jwt_hs256.key", "-"}, m.Calls[1].Args)
}

func TestGetAuthKey_TypeMissing(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(testutil.PsEntry{
		ID: "a", Names: "sind-dev-controller", State: "running",
		Image: "img:1", Labels: "sind.cluster=dev,sind.role=controller",
	}), "", nil)

	_, _, err := executeWithMock(&m, "get", "auth-key", "dev", "--type", "jwt")
	require.EqualError(t, err, `cluster "dev" has no JWT key: sind sets up JWT only for a cluster with a managed api node`)
	assert.False(t, cobratree.IsUsage(err))
}

func TestGetAuthKey_TypeCompletion(t *testing.T) {
	stdout, _, err := executeCommand("__complete", "get", "auth-key", "--type", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"munge", "slurm", "jwt", ":4"}, strings.Fields(stdout)[:4])
}

func TestGetDNS_Output(t *testing.T) {
	corefile := "sind.sind:53 {\n    hosts {\n" +
		"        172.18.0.2 controller.dev.sind.sind\n" +
		"        172.18.0.3 worker-0.dev.sind.sind\n" +
		"        fallthrough\n    }\n    reload\n    log\n    errors\n}\n\n" +
		".:53 {\n    forward . /etc/resolv.conf\n    log\n    errors\n}\n"

	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // DNS container exists
	m.AddResult(testutil.TarArchive("Corefile", corefile), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "dns")
	require.NoError(t, err)
	assert.Contains(t, stdout, "HOSTNAME")
	assert.Contains(t, stdout, "IP")
	assert.Contains(t, stdout, "controller.dev.sind.sind")
	assert.Contains(t, stdout, "172.18.0.2")
	assert.Contains(t, stdout, "worker-0.dev.sind.sind")
	assert.Contains(t, stdout, "172.18.0.3")
}

func TestGetDNS_Empty(t *testing.T) {
	corefile := "sind.sind:53 {\n    hosts {\n" +
		"        fallthrough\n    }\n    reload\n    log\n    errors\n}\n\n" +
		".:53 {\n    forward . /etc/resolv.conf\n    log\n    errors\n}\n"

	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // DNS container exists
	m.AddResult(testutil.TarArchive("Corefile", corefile), "", nil)

	stdout, stderr, err := executeWithMock(&m, "get", "dns")
	require.NoError(t, err)
	assert.Contains(t, stdout, "HOSTNAME")
	assert.NotContains(t, stdout, "sind.sind")
	assert.Equal(t, "No DNS records found in realm \"sind\".\n", stderr)
}

func TestGetDNS_Error(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("container not found"))

	_, _, err := executeWithMock(&m, "get", "dns")
	assert.Error(t, err)
}

// --- JSON output ---

func TestGetClusters_JSON(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller,sind.slurm.version=25.11.0",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-dev-worker-0", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=worker,sind.slurm.version=25.11.0",
		},
	), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "clusters", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-clusters", stdout)

	var got []struct {
		Name         string `json:"name"`
		SlurmVersion string `json:"slurm_version"`
		Status       string `json:"status"`
		Nodes        int    `json:"nodes"`
		Controllers  int    `json:"controllers"`
		DBs          int    `json:"dbs"`
		Workers      int    `json:"workers"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got, 1)
	assert.Equal(t, "dev", got[0].Name)
	assert.Equal(t, "25.11.0", got[0].SlurmVersion)
	assert.Equal(t, "running", got[0].Status)
	assert.Equal(t, 2, got[0].Nodes)
	assert.Equal(t, 1, got[0].Controllers)
	assert.Equal(t, 0, got[0].DBs)
	assert.Equal(t, 1, got[0].Workers)
}

func TestGetNetworks_JSON(t *testing.T) {
	var m mock.Executor
	m.AddResult(`{"Name":"sind-mesh","Driver":"bridge"}`+"\n"+`{"Name":"sind-dev-net","Driver":"bridge"}`+"\n", "", nil)
	m.AddResult(`[{"Name":"sind-mesh","IPAM":{"Config":[{"Subnet":"172.19.0.0/16","Gateway":"172.19.0.1"}]}},`+
		`{"Name":"sind-dev-net","IPAM":{"Config":[{"Subnet":"172.18.0.0/16","Gateway":"172.18.0.1"}]}}]`, "", nil)

	stdout, _, err := executeWithMock(&m, "get", "networks", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-networks", stdout)

	var got []cluster.NetworkSummary
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, []cluster.NetworkSummary{
		{Name: "sind-dev-net", Driver: "bridge", Subnet: "172.18.0.0/16", Gateway: "172.18.0.1"},
		{Name: "sind-mesh", Driver: "bridge", Subnet: "172.19.0.0/16", Gateway: "172.19.0.1"},
	}, got)
}

func TestGetVolumes_JSON(t *testing.T) {
	var m mock.Executor
	m.AddResult(`{"Name":"sind-ssh-config","Driver":"local"}`+"\n"+`{"Name":"sind-dev-data","Driver":"local"}`+"\n", "", nil)

	stdout, _, err := executeWithMock(&m, "get", "volumes", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-volumes", stdout)

	var got []cluster.VolumeSummary
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, []cluster.VolumeSummary{
		{Name: "sind-dev-data", Driver: "local"},
		{Name: "sind-ssh-config", Driver: "local"},
	}, got)
}

func TestGetClusters_JSONEmpty(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)

	stdout, _, err := executeWithMock(&m, "get", "clusters", "--output", "json")
	require.NoError(t, err)
	assert.Equal(t, "[]\n", stdout)
}

// --- Realms ---

func TestGetRealms_Output(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "img",
			Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller",
		},
		testutil.PsEntry{
			ID: "b", Names: "ci-42-default-controller", State: "running", Image: "img",
			Labels: "sind.realm=ci-42,sind.cluster=default,sind.role=controller",
		},
	), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "realms")
	require.NoError(t, err)
	assert.Contains(t, stdout, "NAME")
	assert.Contains(t, stdout, "CLUSTERS")
	assert.Contains(t, stdout, "sind")
	assert.Contains(t, stdout, "ci-42")
}

func TestGetRealms_JSON(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "img",
			Labels: "sind.realm=sind,sind.cluster=dev,sind.role=controller",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-prod-controller", State: "running", Image: "img",
			Labels: "sind.realm=sind,sind.cluster=prod,sind.role=controller",
		},
	), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "realms", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-realms", stdout)

	var got []struct {
		Name     string `json:"name"`
		Clusters int    `json:"clusters"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got, 1)
	assert.Equal(t, "sind", got[0].Name)
	assert.Equal(t, 2, got[0].Clusters)
}

func TestGetRealms_Empty(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)

	stdout, _, err := executeWithMock(&m, "get", "realms")
	require.NoError(t, err)
	// Empty output still prints the header row for consistency with the
	// other list commands.
	assert.Contains(t, stdout, "NAME")
	assert.Contains(t, stdout, "CLUSTERS")
}

func TestGetNodes_JSON(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(
		testutil.PsEntry{
			ID: "a", Names: "sind-dev-controller", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=controller",
		},
		testutil.PsEntry{
			ID: "b", Names: "sind-dev-worker-0", State: "running", Image: "sind-node:25.11",
			Labels: "sind.cluster=dev,sind.role=worker",
		},
	), "", nil)
	m.AddResult(nodeInspectJSON("sind-dev-controller", "10.0.0.2", "sind-dev-net"), "", nil)
	m.AddResult(nodeInspectJSON("sind-dev-worker-0", "10.0.0.3", "sind-dev-net"), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "nodes", "dev", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-nodes", stdout)

	var got []struct {
		Container string `json:"container"`
		Cluster   string `json:"cluster"`
		Role      string `json:"role"`
		FQDN      string `json:"fqdn"`
		IP        string `json:"ip"`
		Status    string `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "sind-dev-controller", got[0].Container)
	assert.Equal(t, "dev", got[0].Cluster)
	assert.Equal(t, "controller", got[0].Role)
	assert.Equal(t, "controller.dev.sind.sind", got[0].FQDN)
	assert.Equal(t, "10.0.0.2", got[0].IP)
	assert.Equal(t, "running", got[0].Status)
	assert.Equal(t, "sind-dev-worker-0", got[1].Container)
}

func TestGetDNS_JSON(t *testing.T) {
	corefile := "sind.sind:53 {\n    hosts {\n" +
		"        172.18.0.2 controller.dev.sind.sind\n" +
		"        172.18.0.3 worker-0.dev.sind.sind\n" +
		"        fallthrough\n    }\n    reload\n    log\n    errors\n}\n\n" +
		".:53 {\n    forward . /etc/resolv.conf\n    log\n    errors\n}\n"

	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // DNS container exists
	m.AddResult(testutil.TarArchive("Corefile", corefile), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "dns", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-dns", stdout)

	var got []mesh.DNSRecord
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "controller.dev.sind.sind", got[0].Hostname)
	assert.Equal(t, "172.18.0.2", got[0].IP)
}

func TestGetAuthKey_JSON(t *testing.T) {
	var m mock.Executor
	m.AddResult(testutil.NDJSON(testutil.PsEntry{
		ID: "a", Names: "sind-dev-controller", State: "running",
		Image: "img:1", Labels: "sind.cluster=dev,sind.role=controller",
	}), "", nil)
	m.AddResult(testutil.TarArchive("munge.key", "secret-key"), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "auth-key", "dev", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-auth-key", stdout)
	assert.JSONEq(t, `{"type": "munge", "key": "c2VjcmV0LWtleQ=="}`, stdout)
}

func TestGetSSHConfig_JSON(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	stdout, _, err := executeCommand("get", "ssh-config", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-ssh-config", stdout)

	var got struct {
		Path string `json:"path"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, "/xdg/state/sind/sind/ssh_config", got.Path)
}

// --- Mesh ---

// meshInspectCall answers the inspects of get mesh for a running mesh.
func meshInspectCall(args []string, _ string) mock.Result {
	switch {
	case len(args) == 4 && args[0] == "inspect" && args[1] == "sind-dns":
		return mock.Result{Stdout: `[{"Id":"dns1","Name":"/sind-dns","State":{"Status":"running"},"Config":{"Image":"coredns/coredns:1.15.0","Labels":{}},"NetworkSettings":{"Networks":{"sind-mesh":{"IPAddress":"10.0.0.2"}}}}]`}
	case len(args) == 4 && args[0] == "inspect" && args[1] == "sind-ssh":
		return mock.Result{Stdout: `[{"Id":"ssh1","Name":"/sind-ssh","State":{"Status":"running"},"Config":{"Image":"ghcr.io/gsi-hpc/sind-node:latest","Labels":{}}}]`}
	}
	return mock.Result{Err: fmt.Errorf("unexpected call: %v", args)}
}

func TestGetMesh_Output(t *testing.T) {
	var m mock.Executor
	m.OnCall = meshInspectCall

	stdout, _, err := executeWithMock(&m, "get", "mesh")
	require.NoError(t, err)
	assert.Contains(t, stdout, "PROPERTY")
	assert.Contains(t, stdout, "sind-mesh")
	assert.Contains(t, stdout, "sind-dns")
	assert.Contains(t, stdout, "10.0.0.2")
	assert.Contains(t, stdout, "sind.sind")
	assert.Contains(t, stdout, "coredns/coredns:1.15.0")
	assert.Contains(t, stdout, "sind-ssh")
	assert.Contains(t, stdout, "sind-ssh-config")
	assert.Contains(t, stdout, "ghcr.io/gsi-hpc/sind-node:latest")
}

// TestGetMesh_StoppedDNS checks that an empty value is "-" in the table,
// which printed "dns-ip" and trailing spaces, and "" in the JSON output.
func TestGetMesh_StoppedDNS(t *testing.T) {
	m := &mock.Executor{OnCall: func(args []string, stdin string) mock.Result {
		if len(args) == 4 && args[0] == "inspect" && args[1] == "sind-dns" {
			return mock.Result{Stdout: `[{"Id":"dns1","Name":"/sind-dns","State":{"Status":"exited"},"Config":{"Image":"coredns/coredns:1.15.0","Labels":{}},"NetworkSettings":{"Networks":{}}}]`}
		}
		return meshInspectCall(args, stdin)
	}}

	stdout, _, err := executeWithMock(m, "get", "mesh")
	require.NoError(t, err)
	assert.Contains(t, stdout, "\ndns-ip         -\n")

	stdout, _, err = executeWithMock(m, "get", "mesh", "-o", "json")
	require.NoError(t, err)
	assert.Contains(t, stdout, `"dns_ip": ""`)
}

func TestGetMesh_JSON(t *testing.T) {
	var m mock.Executor
	m.OnCall = meshInspectCall

	stdout, _, err := executeWithMock(&m, "get", "mesh", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-mesh", stdout)

	var got mesh.Info
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, docker.NetworkName("sind-mesh"), got.Network)
	assert.Equal(t, docker.ContainerName("sind-dns"), got.DNSContainer)
	assert.Equal(t, "10.0.0.2", got.DNSIP)
	assert.Equal(t, "sind.sind", got.DNSZone)
	assert.Equal(t, "coredns/coredns:1.15.0", got.DNSImage)
	assert.Equal(t, "ghcr.io/gsi-hpc/sind-node:latest", got.SSHImage)
}

func TestGetMesh_Error(t *testing.T) {
	var m mock.Executor
	// The inspects fail with a non-exit-code-1 error (daemon unreachable).
	m.OnCall = func([]string, string) mock.Result {
		return mock.Result{Err: fmt.Errorf("docker daemon unreachable")}
	}

	_, _, err := executeWithMock(&m, "get", "mesh")
	assert.Error(t, err)
}

// --- CoreDNS config ---

func TestGetCoreDNSConfig_Output(t *testing.T) {
	var m mock.Executor
	m.OnCall = meshInspectCall

	stdout, _, err := executeWithMock(&m, "get", "coredns-config")
	require.NoError(t, err)
	assert.Equal(t, "sind.sind:53 {\n    errors\n    cache 30\n    forward . 10.0.0.2\n}\n", stdout)
}

func TestGetCoreDNSConfig_JSON(t *testing.T) {
	var m mock.Executor
	m.OnCall = meshInspectCall

	stdout, _, err := executeWithMock(&m, "get", "coredns-config", "-o", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-coredns-config", stdout)

	var got mesh.CoreDNSStub
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, "sind.sind", got.Zone)
	assert.Equal(t, "10.0.0.2", got.Server)
	assert.Contains(t, got.Corefile, "forward . 10.0.0.2")
}

func TestGetCoreDNSConfig_Error(t *testing.T) {
	var m mock.Executor
	m.OnCall = func([]string, string) mock.Result {
		return mock.Result{Err: fmt.Errorf("docker daemon unreachable")}
	}

	_, _, err := executeWithMock(&m, "get", "coredns-config")
	assert.Error(t, err)
}

func TestGetCoreDNSConfig_BadOutput(t *testing.T) {
	_, _, err := executeCommand("get", "coredns-config", "-o", "yaml")
	assert.Error(t, err)
}

// --- SSH keys ---

func TestGetSSHPrivateKey_Output(t *testing.T) {
	pemData := "-----BEGIN OPENSSH PRIVATE KEY-----\nfake\n-----END OPENSSH PRIVATE KEY-----\n"
	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // SSH container exists
	m.AddResult(testutil.TarArchive("f", pemData), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "ssh-private-key")
	require.NoError(t, err)
	assert.Equal(t, pemData, stdout)
}

func TestGetSSHPrivateKey_JSON(t *testing.T) {
	pemData := "-----BEGIN OPENSSH PRIVATE KEY-----\nfake\n-----END OPENSSH PRIVATE KEY-----\n"
	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // SSH container exists
	m.AddResult(testutil.TarArchive("f", pemData), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "ssh-private-key", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-ssh-private-key", stdout)

	var got struct {
		PrivateKey string `json:"private_key"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, pemData, got.PrivateKey)
}

func TestGetSSHPublicKey_Output(t *testing.T) {
	pubKey := "ssh-ed25519 AAAA... comment\n"
	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // SSH container exists
	m.AddResult(testutil.TarArchive("f", pubKey), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "ssh-public-key")
	require.NoError(t, err)
	assert.Equal(t, pubKey, stdout)
}

func TestGetSSHPublicKey_JSON(t *testing.T) {
	pubKey := "ssh-ed25519 AAAA... comment\n"
	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // SSH container exists
	m.AddResult(testutil.TarArchive("f", pubKey), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "ssh-public-key", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-ssh-public-key", stdout)

	var got struct {
		PublicKey string `json:"public_key"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, pubKey, got.PublicKey)
}

func TestGetSSHKnownHosts_Output(t *testing.T) {
	hosts := "host1 ssh-ed25519 AAAA...\nhost2 ssh-ed25519 BBBB...\n"
	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // SSH container exists
	m.AddResult(testutil.TarArchive("f", hosts), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "ssh-known-hosts")
	require.NoError(t, err)
	assert.Equal(t, hosts, stdout)
}

func TestGetSSHKnownHosts_JSON(t *testing.T) {
	hosts := "host1 ssh-ed25519 AAAA...\nhost2 ssh-ed25519 BBBB...\n"
	var m mock.Executor
	m.AddResult("[{}]\n", "", nil) // SSH container exists
	m.AddResult(testutil.TarArchive("f", hosts), "", nil)

	stdout, _, err := executeWithMock(&m, "get", "ssh-known-hosts", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-ssh-known-hosts", stdout)

	var got struct {
		KnownHosts string `json:"known_hosts"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, hosts, got.KnownHosts)
}

func TestGetSSHPrivateKey_Error(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "Error\n", fmt.Errorf("exit status 1"))

	_, _, err := executeWithMock(&m, "get", "ssh-private-key")
	assert.Error(t, err)
}

// --- Cluster (status) ---

func TestCheckmark(t *testing.T) {
	assert.Equal(t, "\u2713", checkmark(true))
	assert.Equal(t, "\u2717", checkmark(false))
}

func TestFormatState(t *testing.T) {
	tests := []struct {
		name  string
		nodes []*cluster.NodeStatus
		state cluster.State
		want  string
	}{
		{
			"all running",
			[]*cluster.NodeStatus{
				{Health: &cluster.NodeHealth{State: "running"}},
				{Health: &cluster.NodeHealth{State: "running"}},
			},
			cluster.StateRunning,
			"running (2/0/0/2)",
		},
		{
			"mixed",
			[]*cluster.NodeStatus{
				{Health: &cluster.NodeHealth{State: "running"}},
				{Health: &cluster.NodeHealth{State: "stopped"}},
			},
			cluster.StateMixed,
			"mixed (1/1/0/2)",
		},
		{
			"empty",
			nil,
			cluster.StateEmpty,
			"empty (0/0/0/0)",
		},
		{
			"paused",
			[]*cluster.NodeStatus{
				{Health: &cluster.NodeHealth{State: "paused"}},
			},
			cluster.StatePaused,
			"paused (0/0/1/1)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &cluster.Status{State: tt.state, Nodes: tt.nodes}
			assert.Equal(t, tt.want, formatState(s))
		})
	}
}

func TestFormatServices(t *testing.T) {
	assert.Equal(t, "", formatServices(nil))
	assert.Equal(t, "slurmctld \u2713", formatServices(cluster.ServiceHealth{"slurmctld": true}))
	assert.Equal(t, "slurmd \u2717", formatServices(cluster.ServiceHealth{"slurmd": false}))
}

func TestFormatServices_Multiple(t *testing.T) {
	services := cluster.ServiceHealth{"slurmctld": true, "slurmd": false}
	got := formatServices(services)
	assert.Equal(t, "slurmctld \u2713 slurmd \u2717", got)
}

// --- Node (single) ---

func TestGetNode_RejectsFQDN(t *testing.T) {
	_, _, err := executeCommand("get", "node", "worker-0.dev.sind.sind")
	require.ErrorContains(t, err, "NODE[.CLUSTER]")
	assert.Contains(t, err.Error(), "worker-0.dev.sind.sind")
}

// TestGetNode_ClusterNamedSind checks that NODE.CLUSTER for a cluster named
// "sind" is not taken for an FQDN, although it ends in ".sind".
func TestGetNode_ClusterNamedSind(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "Error: No such container: sind-sind-controller\n", testutil.ExitCode1(t))
	m.AddResult(`{"Names":"sind-sind-worker-0","Labels":"sind.role=worker"}`+"\n", "", nil)

	_, _, err := executeWithMock(&m, "get", "node", "controller.sind")
	require.EqualError(t, err, `node "controller" not found in cluster "sind"`)
	require.Len(t, m.Calls, 2)
	assert.Contains(t, m.Calls[0].Args, "sind-sind-controller")
}

// TestGetNode_NotFound covers the typo/unknown-node case: docker inspect
// fails with exit status 1. The command must surface a clean
// "node %q not found in cluster %q" error rather than leak the raw docker
// exit status.
func TestGetNode_NotFound(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "Error: No such container: sind-dev-ghost\n", testutil.ExitCode1(t))
	m.AddResult(`{"Names":"sind-dev-controller","Labels":"sind.role=controller"}`+"\n", "", nil)

	_, _, err := executeWithMock(&m, "get", "node", "ghost.dev")
	require.ErrorContains(t, err, `node "ghost" not found in cluster "dev"`)
	assert.NotContains(t, err.Error(), "exit status")
}

// TestGetNode_ClusterNotFound checks that a node of a missing cluster is
// reported as a missing cluster, with the realm, as logs and ssh do.
func TestGetNode_ClusterNotFound(t *testing.T) {
	m := &mock.Executor{OnCall: func(args []string, _ string) mock.Result {
		if args[0] == "inspect" {
			return mock.Result{Stderr: "Error: No such container: sind-nope-worker-0\n", Err: testutil.ExitCode1(t)}
		}
		return mock.Result{}
	}}

	_, _, err := executeWithMock(m, "get", "node", "worker-0.nope")
	require.EqualError(t, err, `cluster "nope" not found in realm "sind"`)
	assert.ErrorIs(t, err, cluster.ErrClusterNotFound)
}

// TestGetNode_NotFoundRace checks the fallback when the node exists by the
// time the cluster is listed: it is still reported as not found.
func TestGetNode_NotFoundRace(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "Error: No such container: sind-dev-ghost\n", testutil.ExitCode1(t))
	m.AddResult(`{"Names":"sind-dev-ghost","Labels":"sind.role=worker"}`+"\n", "", nil)

	_, _, err := executeWithMock(&m, "get", "node", "ghost.dev")
	require.EqualError(t, err, `node "ghost" not found in cluster "dev"`)
}

// nodeHealthMock answers get node for a running controller of cluster dev
// whose services are all active, with no backup controller.
func nodeHealthMock(t *testing.T) *mock.Executor {
	t.Helper()
	inspectWithLabels := `[{"Id":"abc","Name":"/sind-dev-controller","State":{"Status":"running"},"Config":{"Labels":{"sind.role":"controller","sind.cluster":"dev"}},"NetworkSettings":{"Networks":{"sind-dev-net":{"IPAddress":"10.0.0.2"}}}}]`
	return &mock.Executor{
		OnCall: func(args []string, _ string) mock.Result {
			if len(args) >= 2 && args[0] == "inspect" && args[1] == "sind-dev-controller-backup" {
				return mock.Result{Stderr: "Error: No such object: sind-dev-controller-backup\n", Err: testutil.ExitCode1(t)}
			}
			if len(args) >= 2 && args[0] == "inspect" {
				return mock.Result{Stdout: inspectWithLabels}
			}
			// probe.Snapshot fuses munge/sshd into a single call; emit one
			// "active" line per requested unit.
			if len(args) >= 4 && args[2] == "systemctl" && args[3] == "is-active" {
				var b strings.Builder
				for range args[4:] {
					b.WriteString("active\n")
				}
				return mock.Result{Stdout: b.String()}
			}
			if len(args) >= 3 && args[2] == "scontrol" {
				return mock.Result{Stdout: "Slurmctld(primary) at controller is UP\n"}
			}
			return mock.Result{Err: fmt.Errorf("unexpected: %v", args)}
		},
	}
}

func TestGetNode_Output(t *testing.T) {
	m := nodeHealthMock(t)

	stdout, _, err := executeWithMock(m, "get", "node", "controller.dev")
	require.NoError(t, err)
	assert.Contains(t, stdout, "CONTAINER")
	assert.Contains(t, stdout, "FQDN")
	assert.Contains(t, stdout, "IP")
	assert.Contains(t, stdout, "sind-dev-controller")
	assert.Contains(t, stdout, "controller.dev.sind.sind")
	assert.Contains(t, stdout, "10.0.0.2")
	assert.Contains(t, stdout, "SERVICES")
	assert.Contains(t, stdout, "munge")
	assert.Contains(t, stdout, "sshd")
	assert.Contains(t, stdout, "slurmctld")
	assert.Contains(t, stdout, "\u2713")
	assert.NotContains(t, stdout, "HA")

	var inspects int
	for _, call := range m.Calls {
		if call.Args[0] == "inspect" && call.Args[1] == "sind-dev-controller" {
			inspects++
		}
	}
	assert.Equal(t, 1, inspects, "the node container is inspected once")
}

// TestGetNode_Stopped checks that a node whose container exited is
// "stopped" in get node, in both formats, as it is in get nodes and get
// cluster: get node printed docker's "exited".
func TestGetNode_Stopped(t *testing.T) {
	inspect := `[{"Id":"id","Name":"/sind-dev-worker-0","State":{"Status":"exited"},"Config":{"Labels":{"sind.role":"worker"}},"NetworkSettings":{"Networks":{}}}]`
	for _, tc := range []struct{ format, want string }{
		{"human", "sind-dev-worker-0  worker  worker-0.dev.sind.sind  -   stopped  -\n"},
		{"json", `"status": "stopped"`},
	} {
		t.Run(tc.format, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(inspect, "", nil)

			stdout, _, err := executeWithMock(&m, "get", "node", "worker-0.dev", "-o", tc.format)

			require.NoError(t, err)
			assert.Contains(t, stdout, tc.want)
		})
	}
}

func TestGetNode_JSON(t *testing.T) {
	m := nodeHealthMock(t)

	stdout, _, err := executeWithMock(m, "get", "node", "controller.dev", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-node", stdout)

	var got cluster.NodeDetail
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, "sind-dev-controller", got.Container)
	assert.Equal(t, "dev", got.Cluster)
	assert.Equal(t, config.RoleController, got.Role)
	assert.True(t, got.Managed, "no sind.managed label: created before it existed")
	assert.Equal(t, "controller.dev.sind.sind", got.FQDN)
	assert.Equal(t, "10.0.0.2", got.IP)
	assert.Equal(t, cluster.StateRunning, got.State)
	assert.True(t, got.Services["munge"])
	assert.True(t, got.Services["sshd"])
	assert.True(t, got.Services["slurmctld"])
	assert.Nil(t, got.HA)
	assert.NotContains(t, stdout, `"ha"`)
}

func TestGetNode_JSONUnmanaged(t *testing.T) {
	inspectWithLabels := `[{"Id":"abc","Name":"/sind-dev-worker-0","State":{"Status":"running"},"Config":{"Labels":{"sind.role":"worker","sind.cluster":"dev","sind.managed":"false"}},"NetworkSettings":{"Networks":{"sind-dev-net":{"IPAddress":"10.0.0.3"}}}}]`

	m := &mock.Executor{
		OnCall: func(args []string, _ string) mock.Result {
			if len(args) >= 2 && args[0] == "inspect" {
				return mock.Result{Stdout: inspectWithLabels}
			}
			if len(args) == 6 && args[2] == "systemctl" && args[3] == "is-active" {
				return mock.Result{Stdout: "active\nactive\n"}
			}
			return mock.Result{Err: fmt.Errorf("unexpected: %v", args)}
		},
	}

	stdout, _, err := executeWithMock(m, "get", "node", "worker-0.dev", "--output", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-node_unmanaged", stdout)

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, false, got["managed"])
	assert.Equal(t, map[string]any{"munge": true, "sshd": true}, got["services"])
}

// pairOnCall serves get cluster / get node for a cluster with a controller
// pair where the backup is in control (heartbeat written by index 1).
func pairOnCall(t *testing.T) func([]string, string) mock.Result {
	t.Helper()
	inspectEntry := func(name, role string) string {
		return fmt.Sprintf(`{"Id":"id","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{"sind.role":%q,"sind.cluster":"dev"}},"NetworkSettings":{"Networks":{"sind-dev-net":{"IPAddress":"10.0.0.2"}}}}`, name, role)
	}
	return func(args []string, _ string) mock.Result {
		switch {
		case args[0] == "ps":
			return mock.Result{Stdout: testutil.NDJSON(
				testutil.PsEntry{ID: "a", Names: "sind-dev-controller", State: "running", Image: "img", Labels: "sind.cluster=dev,sind.role=controller"},
				testutil.PsEntry{ID: "b", Names: "sind-dev-controller-backup", State: "running", Image: "img", Labels: "sind.cluster=dev,sind.role=controller"},
				testutil.PsEntry{ID: "c", Names: "sind-dev-worker-0", State: "running", Image: "img", Labels: "sind.cluster=dev,sind.role=worker"},
			)}
		case args[0] == "inspect":
			entries := make([]string, 0, len(args)-1)
			for _, name := range args[1 : len(args)-2] {
				role := "controller"
				if strings.Contains(name, "worker") {
					role = "worker"
				}
				entries = append(entries, inspectEntry(name, role))
			}
			return mock.Result{Stdout: "[" + strings.Join(entries, ",") + "]"}
		case args[0] == "exec" && args[2] == "sh" && strings.Contains(strings.Join(args, " "), "heartbeat"):
			// Written 5s ago by SlurmctldHost index 1 (the backup).
			return mock.Result{Stdout: "1000\n 0 0 0 0 0 0 3 227\n 0 0 0 0 0 0 0 1\n"}
		case args[0] == "exec" && args[2] == "systemctl":
			var b strings.Builder
			for range args[4:] {
				b.WriteString("active\n")
			}
			return mock.Result{Stdout: b.String()}
		case args[0] == "exec" && args[2] == "scontrol":
			return mock.Result{Stdout: "Slurmctld(primary) at controller is UP\nSlurmctld(backup) at controller-backup is UP\n"}
		case args[0] == "exec" && args[1] == "sind-dev-controller" && args[2] == "sinfo":
			return mock.Result{Stdout: "worker-0|idle|0/2/0/2|2048|all*|none\n"}
		case args[0] == "network":
			return mock.Result{Stdout: "[{}]\n"}
		case args[0] == "volume" && args[1] == "ls":
			var vols strings.Builder
			for _, v := range []string{"config", "munge", "data", "state"} {
				vols.WriteString(`{"Name":"sind-dev-` + v + `","Driver":"local","Labels":""}` + "\n")
			}
			return mock.Result{Stdout: vols.String()}
		}
		return mock.Result{Err: fmt.Errorf("unexpected: %v", args)}
	}
}

func TestGetCluster_ControllerPair(t *testing.T) {
	stdout, _, err := executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "cluster", "dev")
	require.NoError(t, err)

	assert.Contains(t, stdout, "/var/spool/slurmctld")
	lines := strings.Split(stdout, "\n")
	var header string
	rows := map[string][]string{}
	for i, l := range lines {
		if l == "NODES" {
			header = lines[i+1]
			for _, r := range lines[i+2:] {
				if f := strings.Fields(r); len(f) > 0 {
					rows[f[0]] = f
				}
			}
		}
	}
	assert.Equal(t, []string{"NAME", "ROLE", "HA", "IP", "STATUS", "SLURM", "SERVICES"}, strings.Fields(header))
	assert.Equal(t, "primary", rows["controller.dev"][2])
	assert.Equal(t, "backup*", rows["controller-backup.dev"][2])
	assert.Equal(t, "-", rows["worker-0.dev"][2], "workers have no HA position")
	assert.Equal(t, "10.0.0.2", rows["worker-0.dev"][3])
	assert.Equal(t, "idle", rows["worker-0.dev"][5], "what slurmctld says about the worker")
	assert.Equal(t, "-", rows["controller.dev"][5], "controllers have no Slurm state")
}

func TestGetCluster_UnknownSlurmVersion(t *testing.T) {
	stdout, _, err := executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "cluster", "dev")
	require.NoError(t, err)
	lines := strings.Split(stdout, "\n")
	assert.Equal(t, []string{"dev", "-", "running", "(3/0/0/3)"}, strings.Fields(lines[1]))
}

func TestGetCluster_ControllerPairJSON(t *testing.T) {
	stdout, _, err := executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "cluster", "dev", "-o", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-cluster_controller-pair", stdout)

	var got cluster.Status
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	require.Len(t, got.Nodes, 3)
	assert.Equal(t, &cluster.HAStatus{Position: "primary"}, got.Nodes[0].Health.HA)
	assert.Equal(t, &cluster.HAStatus{Position: "backup", InControl: true}, got.Nodes[1].Health.HA)
	assert.Nil(t, got.Nodes[2].Health.HA)
}

func TestGetNode_ControllerPair(t *testing.T) {
	stdout, _, err := executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "node", "controller-backup.dev")
	require.NoError(t, err)
	assert.Equal(t, []string{"CONTAINER", "ROLE", "HA", "FQDN", "IP", "STATUS"}, strings.Fields(strings.Split(stdout, "\n")[0]))
	assert.Contains(t, stdout, "backup*")

	stdout, _, err = executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "node", "controller-backup.dev", "-o", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-node_backup-controller", stdout)
	var got cluster.NodeDetail
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, &cluster.HAStatus{Position: "backup", InControl: true}, got.HA)
}

func TestFormatSlurmVersion(t *testing.T) {
	assert.Equal(t, "25.11.10", formatSlurmVersion("25.11.10"))
	assert.Equal(t, "-", formatSlurmVersion(""))
}

func TestFormatHA(t *testing.T) {
	assert.Equal(t, "-", formatHA(nil))
	assert.Equal(t, "primary", formatHA(&cluster.HAStatus{Position: "primary"}))
	assert.Equal(t, "backup*", formatHA(&cluster.HAStatus{Position: "backup", InControl: true}))
}

// --- Integration ---

func TestGetClustersEmpty(t *testing.T) {
	t.Parallel()
	realClient(t)
	realm := "it-empty-" + testID
	stdout, _, err := executeWithRealm(realm, "get", "clusters")
	require.NoError(t, err)
	assert.Contains(t, stdout, "NAME")
}

func TestGetLifecycle(t *testing.T) {
	t.Parallel()
	c := realClient(t)
	ctx := t.Context()
	realm := "it-get-" + testID
	cluster := "cli-get-" + testID

	netName := docker.NetworkName(realm + "-" + cluster + "-net")
	ctrName := docker.ContainerName(realm + "-" + cluster + "-controller")
	volConfig := docker.VolumeName(realm + "-" + cluster + "-config")
	volMunge := docker.VolumeName(realm + "-" + cluster + "-munge")
	volData := docker.VolumeName(realm + "-" + cluster + "-data")

	t.Cleanup(func() {
		bg := context.Background()
		_ = c.KillContainer(bg, ctrName)
		_ = c.RemoveContainer(bg, ctrName)
		_ = c.RemoveVolume(bg, volConfig)
		_ = c.RemoveVolume(bg, volMunge)
		_ = c.RemoveVolume(bg, volData)
		_ = c.RemoveNetwork(bg, netName)
	})

	resourceLabels := docker.Labels{"sind.realm": realm, "sind.cluster": cluster}
	_, err := c.CreateNetwork(ctx, netName, resourceLabels)
	require.NoError(t, err)
	require.NoError(t, c.CreateVolume(ctx, volConfig, resourceLabels))
	require.NoError(t, c.CreateVolume(ctx, volMunge, resourceLabels))
	require.NoError(t, c.CreateVolume(ctx, volData, resourceLabels))

	_, err = c.RunContainer(ctx,
		"--name", string(ctrName),
		"--network", string(netName),
		"--label", "sind.realm="+realm,
		"--label", "sind.cluster="+cluster,
		"--label", "sind.role=controller",
		"--label", "sind.slurm.version=25.11.0",
		"-v", string(volMunge)+":/etc/munge",
		"busybox:latest", "sleep", "120",
	)
	require.NoError(t, err)
	require.NoError(t, c.WriteFile(ctx, ctrName, "/etc/munge/munge.key", "test-munge-key"))

	// get clusters
	stdout, _, err := executeWithRealm(realm, "get", "clusters")
	require.NoError(t, err)
	assert.Contains(t, stdout, cluster)
	assert.Contains(t, stdout, "25.11.0")
	assert.Contains(t, stdout, "running")

	// get nodes
	stdout, _, err = executeWithRealm(realm, "get", "nodes", cluster)
	require.NoError(t, err)
	assert.Contains(t, stdout, string(ctrName))

	// get networks
	stdout, _, err = executeWithRealm(realm, "get", "networks")
	require.NoError(t, err)
	assert.Contains(t, stdout, string(netName))

	// get volumes
	stdout, _, err = executeWithRealm(realm, "get", "volumes")
	require.NoError(t, err)
	assert.Contains(t, stdout, string(volConfig))
	assert.Contains(t, stdout, string(volMunge))
	assert.Contains(t, stdout, string(volData))

	// get auth-key
	stdout, _, err = executeWithRealm(realm, "get", "auth-key", cluster)
	require.NoError(t, err)
	assert.Contains(t, stdout, "dGVzdC1tdW5nZS1rZXk=") // base64("test-munge-key")
}

func TestGetSSHConfig_NotYetWritten(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	stdout, stderr, err := executeCommand("get", "ssh-config", "-o", "json")

	require.NoError(t, err)
	assert.Contains(t, stdout, `"exists": false`)
	assert.Empty(t, stderr)

	_, stderr, err = executeCommand("get", "ssh-config")
	require.NoError(t, err)
	assert.Contains(t, stderr, "Note: the file does not exist yet")
}

func TestGetSSHConfig_Exists(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "sind", "sind")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh_config"), nil, 0o644))

	stdout, stderr, err := executeCommand("get", "ssh-config", "-o", "json")

	require.NoError(t, err)
	assert.Contains(t, stdout, `"exists": true`)
	assert.Empty(t, stderr)
}

// TestGetEmptyListings_SaySoOnStderr checks that every get listing that
// lists nothing says so on stderr, as get clusters does, so that a lone
// header is not mistaken for a failure; -o json says nothing.
func TestGetEmptyListings_SaySoOnStderr(t *testing.T) {
	for _, what := range []string{"networks", "volumes", "nodes", "clusters"} {
		t.Run(what, func(t *testing.T) {
			m := &mock.Executor{OnCall: func([]string, string) mock.Result { return mock.Result{} }}

			stdout, stderr, err := executeWithMock(m, "--realm", "ci", "get", what)

			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(stdout, "\n"), "only the header")
			assert.Equal(t, "No "+what+" found in realm \"ci\".\n", stderr)

			_, stderr, err = executeWithMock(m, "--realm", "ci", "get", what, "-o", "json")
			require.NoError(t, err)
			assert.Empty(t, stderr)
		})
	}
}

// get node and get cluster show what slurmctld says about a managed
// worker, in both formats.
func TestGet_SlurmState(t *testing.T) {
	stdout, _, err := executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "node", "worker-0.dev")
	require.NoError(t, err)
	lines := strings.Split(stdout, "\n")
	assert.Equal(t, []string{"CONTAINER", "ROLE", "FQDN", "IP", "STATUS", "SLURM"}, strings.Fields(lines[0]))
	assert.Equal(t, "idle", strings.Fields(lines[1])[5])

	stdout, _, err = executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "node", "worker-0.dev", "-o", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-node_slurm-state", stdout)
	assert.Contains(t, stdout, `"slurm": {
    "state": "idle",
    "registered": true
  }`)

	stdout, _, err = executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "node", "controller.dev")
	require.NoError(t, err)
	assert.NotContains(t, stdout, "SLURM", "controllers have no Slurm state")

	stdout, _, err = executeWithMock(&mock.Executor{OnCall: pairOnCall(t)}, "get", "cluster", "dev", "-o", "json")
	require.NoError(t, err)
	goldenJSON(t, "get-cluster_slurm-state", stdout)
	assert.Equal(t, 1, strings.Count(stdout, `"registered": true`), "the worker's, and no other node's")
}
