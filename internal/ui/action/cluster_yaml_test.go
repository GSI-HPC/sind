// SPDX-License-Identifier: LGPL-3.0-or-later

package action

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// volume is the data storage of a YAML config that needs no directory.
const volume = "storage:\n  dataStorage:\n    type: volume\n"

// yamlForm is a form in which the user edits the YAML.
func yamlForm(text string, kv ...string) Form {
	return form(append([]string{"yaml_on", "1", "yaml", text, "name", "ignored", "w0-count", "x"}, kv...)...)
}

func TestBuildCreateCluster_YAML(t *testing.T) {
	cmd, err := build(t, "create-cluster", yamlForm("kind: Cluster\nname: lab # my lab\nnodes:\n  - role: controller\n    backupController: true\n  - db\n  - worker: 3\n  - role: worker\n    cpus: 4\n"+
		"storage:\n  dataStorage:\n    hostPath: /scratch/missing-lab\n", "pull", "on", "wait", "0"))
	require.NoError(t, err)
	require.Empty(t, cmd.Problems)

	assert.Equal(t, "sind create cluster --config /state/sind/ui/configs/sind/lab.yaml --pull --wait 0", cmd.Display)
	assert.Contains(t, cmd.Config.Content, "name: lab # my lab\n", "the YAML as the user wrote it")
	var shorts []string
	for _, n := range cmd.Nodes {
		shorts = append(shorts, n.Short)
	}
	assert.Equal(t, []string{"controller", "controller-backup", "db", "worker-0", "worker-1", "worker-2", "worker-3"}, shorts)
	assert.Equal(t, "7 containers, 10 CPUs, 3.5 GiB of memory.", cmd.Summary)
	assert.Equal(t, []string{"/scratch/missing-lab"}, cmd.Dirs, "a missing directory is created")
}

func TestBuildCreateCluster_YAMLWithoutFinalNewline(t *testing.T) {
	cmd, err := build(t, "create-cluster", yamlForm("kind: Cluster\nname: lab"))
	require.NoError(t, err)
	assert.Equal(t, "kind: Cluster\nname: lab", cmd.Config.Content, "the file as the user wrote it")
	lines := strings.Split(cmd.Script, "\n")
	tag := strings.TrimSuffix(strings.TrimPrefix(lines[2], `(umask 077 && cat >"$cfg") <<'`), "'")
	assert.Equal(t, []string{"kind: Cluster", "name: lab", tag}, lines[3:6], "the tag ends the here-document on a line of its own")
}

func TestBuildCreateCluster_YAMLLineEnds(t *testing.T) {
	cmd, err := build(t, "create-cluster", yamlForm("kind: Cluster\r\nname: lab\r\n"))
	require.NoError(t, err)
	assert.Equal(t, "kind: Cluster\nname: lab\n", cmd.Config.Content)
	assert.Len(t, cmd.Nodes, 2, "sind's default nodes: a controller and a worker")
}

func TestBuildCreateCluster_YAMLProblems(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		kv         []string
		want       []string
	}{
		{"does not parse", "kind: Cluster\nname: [", nil, []string{"YAML: "}},
		{"empty", " \n", nil, []string{"YAML: paste a cluster config, or open a file of one"}},
		{"other realm", volume + "kind: Cluster\nname: lab\nrealm: ci\n", nil, []string{"Realm: the YAML names realm ci, and this field sind; make them the same, or remove realm from the YAML"}},
		{"same realm", volume + "kind: Cluster\nname: lab\nrealm: ci\n", []string{"realm", "ci"}, nil},
		{"name taken", volume + "kind: Cluster\nname: dev\n", nil, []string{"Name: realm sind has a cluster dev already"}},
		{"bad name", volume + "kind: Cluster\nname: Lab\nnodes: [controller, worker, db]\n", nil, []string{"Name: use lowercase letters, such as lab"}},
		{"long name, managed db", volume + "kind: Cluster\nname: " + strings.Repeat("l", 41) + "\nnodes: [controller, db, worker]\n", nil, []string{"Name: with a managed db node, use at most"}},
		{"long name, unmanaged db", volume + "kind: Cluster\nname: " + strings.Repeat("l", 41) + "\nnodes:\n  - controller\n  - role: db\n    managed: false\n  - worker\n", nil, nil},
		{"config", volume + "kind: Cluster\nname: lab\nnodes: [worker]\n", nil, []string{"Config: exactly one controller required, got 0"}},
		{"file", "kind: Cluster\nname: lab\nstorage:\n  dataStorage:\n    hostPath: /scratch/file\n", nil, []string{"Directory: /scratch/file is not a directory"}},
		{"no data storage", "kind: Cluster\nname: lab\n", nil, []string{"Data storage: set storage.dataStorage, to type: volume or to a hostPath that starts with /; else sind mounts the directory that sind ui runs in"}},
		{"mount path only", "kind: Cluster\nname: lab\nstorage:\n  dataStorage:\n    mountPath: /work\n", nil, []string{"Data storage: set storage.dataStorage"}},
		{"relative host path", "kind: Cluster\nname: lab\nstorage:\n  dataStorage:\n    hostPath: data\n", nil, []string{"Data storage: write storage.dataStorage.hostPath in full, starting with /, not data"}},
		{"host path in home", "kind: Cluster\nname: lab\nstorage:\n  dataStorage:\n    type: hostPath\n    hostPath: ~/lab\n", nil, []string{"Data storage: write storage.dataStorage.hostPath in full, starting with /, not ~/lab"}},
		{"host path missing", "kind: Cluster\nname: lab\nstorage:\n  dataStorage:\n    type: hostPath\n", nil, []string{"Config: storage.dataStorage.hostPath is required"}},
		{"wait", volume + "kind: Cluster\nname: lab\n", []string{"wait", "soon"}, []string{"Wait for ready: write a time"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := build(t, "create-cluster", yamlForm(tc.yaml, tc.kv...))
			require.NoError(t, err)
			var got []string
			for _, p := range cmd.Problems {
				got = append(got, p.Label+": "+p.Text)
				switch p.Label {
				case "Wait for ready":
				case "Realm", "Name":
					assert.Equal(t, strings.ToLower(p.Label), p.Field, "Name and Realm stay beside the YAML")
				default:
					assert.Equal(t, "yaml", p.Field, "a problem of the YAML links to it")
				}
			}
			require.Len(t, got, len(tc.want), "%q", got)
			for i, w := range tc.want {
				assert.Contains(t, got[i], w)
			}
		})
	}
}

func TestBuildCreateCluster_YAMLManyWorkers(t *testing.T) {
	cmd, err := build(t, "create-cluster", yamlForm(volume+fmt.Sprintf("kind: Cluster\nname: lab\nnodes: [controller, worker: %d]\n", maxPlanned+1)))
	require.NoError(t, err)
	assert.Len(t, cmd.Nodes, 1+maxPlanned)
	require.Len(t, cmd.Problems, 1)
	assert.Equal(t, Problem{Field: "yaml", Label: "Workers", Text: "a cluster here has at most 16384 workers"}, cmd.Problems[0])
	assert.Empty(t, cmd.SlurmConf, "no Slurm files that name every worker")
	assert.Empty(t, cmd.After)
}

// A count of a million workers builds no node of it.
func TestBuildCreateCluster_YAMLAMillionWorkers(t *testing.T) {
	var cmd Command
	allocs := testing.AllocsPerRun(1, func() {
		cmd, _ = build(t, "create-cluster", yamlForm("kind: Cluster\nname: lab\nnodes: [controller, worker: 1000000]\n"))
	})
	assert.Len(t, cmd.Nodes, 1+maxPlanned)
	assert.Empty(t, cmd.SlurmConf)
	assert.Less(t, allocs, 500000.0)
}

// The plan warns of a data directory that is the user's home or /, as sind
// create cluster does.
func TestBuildCreateCluster_YAMLWideDataDir(t *testing.T) {
	for dir, want := range map[string]string{
		"/home/ada/": "/home/ada is your home directory. Jobs write their output files there as root. Pick a scratch directory such as /home/ada/sind/lab.",
		"/":          "/ is the root directory of the host: every node mounts the whole host file system read-write, and jobs write there as root. Pick a scratch directory such as /scratch/sind/lab.",
	} {
		cmd, err := build(t, "create-cluster", yamlForm("kind: Cluster\nname: lab\nstorage:\n  dataStorage:\n    hostPath: "+dir+"\n"))
		require.NoError(t, err)
		assert.Empty(t, cmd.Problems)
		assert.Contains(t, cmd.Warns, want)
	}
}
