// SPDX-License-Identifier: LGPL-3.0-or-later

package config

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestParse_MinimalYAML(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantName string
	}{
		{
			name:     "kind only",
			input:    "kind: Cluster",
			wantName: "default",
		},
		{
			name:     "kind with explicit name",
			input:    "kind: Cluster\nname: dev",
			wantName: "dev",
		},
		{
			name:     "kind with explicit default name",
			input:    "kind: Cluster\nname: default",
			wantName: "default",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			require.NoError(t, err)
			assert.Equal(t, "Cluster", cfg.Kind)
			assert.Equal(t, tt.wantName, cfg.Name)
		})
	}
}

func TestParse_WithDefaults(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantImage string
		wantCPUs  int
		wantMem   string
		wantTmp   string
	}{
		{
			name: "all defaults specified",
			input: `kind: Cluster
defaults:
  image: ghcr.io/gsi-hpc/sind-node:25.11.2
  cpus: 4
  memory: 8g
  tmpSize: 2g`,
			wantImage: "ghcr.io/gsi-hpc/sind-node:25.11.2",
			wantCPUs:  4,
			wantMem:   "8g",
			wantTmp:   "2g",
		},
		{
			name: "partial defaults",
			input: `kind: Cluster
defaults:
  image: custom:latest`,
			wantImage: "custom:latest",
		},
		{
			name:  "no defaults section",
			input: "kind: Cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			require.NoError(t, err)
			if tt.wantImage != "" {
				assert.Equal(t, tt.wantImage, cfg.Defaults.Image)
			}
			if tt.wantCPUs != 0 {
				assert.Equal(t, tt.wantCPUs, cfg.Defaults.CPUs)
			}
			if tt.wantMem != "" {
				assert.Equal(t, tt.wantMem, cfg.Defaults.Memory)
			}
			if tt.wantTmp != "" {
				assert.Equal(t, tt.wantTmp, cfg.Defaults.TmpSize)
			}
		})
	}
}

func TestParse_NodesFullForm(t *testing.T) {
	input := `kind: Cluster
nodes:
  - role: controller
    cpus: 2
    memory: 4g
    tmpSize: 2g
    backupController: true
  - role: submitter
  - role: worker
    count: 3
    cpus: 4
    memory: 8g
  - role: worker
    count: 2
    managed: false`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 4)

	// controller
	assert.Equal(t, RoleController, cfg.Nodes[0].Role)
	assert.Equal(t, 2, cfg.Nodes[0].CPUs)
	assert.Equal(t, "4g", cfg.Nodes[0].Memory)
	assert.Equal(t, "2g", cfg.Nodes[0].TmpSize)
	assert.True(t, cfg.Nodes[0].BackupController)

	// submitter
	assert.Equal(t, RoleSubmitter, cfg.Nodes[1].Role)

	// managed worker
	assert.Equal(t, RoleWorker, cfg.Nodes[2].Role)
	assert.Equal(t, 3, cfg.Nodes[2].Count)
	assert.Equal(t, 4, cfg.Nodes[2].CPUs)
	assert.Equal(t, "8g", cfg.Nodes[2].Memory)
	assert.Nil(t, cfg.Nodes[2].Managed)

	// unmanaged worker
	assert.Equal(t, RoleWorker, cfg.Nodes[3].Role)
	assert.Equal(t, 2, cfg.Nodes[3].Count)
	require.NotNil(t, cfg.Nodes[3].Managed)
	assert.False(t, *cfg.Nodes[3].Managed)
}

func TestParse_NodesShorthand(t *testing.T) {
	input := `kind: Cluster
nodes:
  - controller
  - submitter
  - worker: 3`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 3)

	assert.Equal(t, RoleController, cfg.Nodes[0].Role)
	assert.Equal(t, 0, cfg.Nodes[0].Count)

	assert.Equal(t, RoleSubmitter, cfg.Nodes[1].Role)

	assert.Equal(t, RoleWorker, cfg.Nodes[2].Role)
	assert.Equal(t, 3, cfg.Nodes[2].Count)
}

func TestNode_UnmarshalYAMLWithoutParse(t *testing.T) {
	// A caller that decodes a Cluster itself skips checkSyntax.
	for _, tc := range []struct{ input, want string }{
		{"nodes: [{}]\n", `line 1: a node object needs "role: NAME"`},
		{"nodes: [{worker: 1, cpus: 2}]\n", `line 1: a node object needs "role: NAME"`},
		{"nodes: [[worker]]\n", `line 1: a node is a role, an object or "ROLE: COUNT", not a list`},
	} {
		var c Cluster
		assert.ErrorContains(t, yaml.Unmarshal([]byte(tc.input), &c), tc.want, tc.input)
	}
	var c Cluster
	require.NoError(t, yaml.Unmarshal([]byte("nodes: [controller, {worker: 2}, {role: db}]\n"), &c))
	assert.Equal(t, []Node{{Role: RoleController}, {Role: RoleWorker, Count: 2}, {Role: RoleDB}}, c.Nodes)
}

func TestParse_NodesMixed(t *testing.T) {
	input := `kind: Cluster
nodes:
  - controller
  - role: worker
    count: 3
    cpus: 4
  - worker: 2`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 3)

	assert.Equal(t, RoleController, cfg.Nodes[0].Role)

	assert.Equal(t, RoleWorker, cfg.Nodes[1].Role)
	assert.Equal(t, 3, cfg.Nodes[1].Count)
	assert.Equal(t, 4, cfg.Nodes[1].CPUs)

	assert.Equal(t, RoleWorker, cfg.Nodes[2].Role)
	assert.Equal(t, 2, cfg.Nodes[2].Count)
}

func TestParse_Storage(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantType      StorageType
		wantHostPath  string
		wantMountPath string
	}{
		{
			name: "volume type",
			input: `kind: Cluster
storage:
  dataStorage:
    type: volume`,
			wantType: StorageVolume,
		},
		{
			name: "hostPath type",
			input: `kind: Cluster
storage:
  dataStorage:
    type: hostPath
    hostPath: ./data
    mountPath: /data`,
			wantType:      StorageHostPath,
			wantHostPath:  "./data",
			wantMountPath: "/data",
		},
		{
			name:  "no storage section",
			input: "kind: Cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			require.NoError(t, err)
			if tt.wantType != StorageType("") {
				assert.Equal(t, tt.wantType, cfg.Storage.DataStorage.Type)
			}
			if tt.wantHostPath != "" {
				assert.Equal(t, tt.wantHostPath, cfg.Storage.DataStorage.HostPath)
			}
			if tt.wantMountPath != "" {
				assert.Equal(t, tt.wantMountPath, cfg.Storage.DataStorage.MountPath)
			}
		})
	}
}

func TestParse_StorageCVMFS(t *testing.T) {
	cfg, err := Parse([]byte("kind: Cluster\nstorage:\n  cvmfs: true\n"))
	require.NoError(t, err)
	assert.True(t, cfg.Storage.CVMFS)

	cfg, err = Parse([]byte("kind: Cluster\n"))
	require.NoError(t, err)
	assert.False(t, cfg.Storage.CVMFS)

	_, err = Parse([]byte("kind: Cluster\nstorage:\n  cvmfs:\n    - sft.cern.ch\n"))
	assert.Error(t, err)
}

func TestDataStorage_UsesHostPath(t *testing.T) {
	tests := []struct {
		name string
		ds   DataStorage
		want bool
	}{
		{"empty", DataStorage{}, false},
		{"volume", DataStorage{Type: StorageVolume}, false},
		{"volume ignores hostPath", DataStorage{Type: StorageVolume, HostPath: "/data"}, false},
		{"hostPath", DataStorage{Type: StorageHostPath, HostPath: "/data"}, true},
		{"hostPath without type", DataStorage{HostPath: "/data"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.ds.UsesHostPath())
		})
	}
}

func TestValidate_DataStorage(t *testing.T) {
	tests := []struct {
		name    string
		ds      DataStorage
		wantErr string
	}{
		{name: "empty", ds: DataStorage{}},
		{name: "volume", ds: DataStorage{Type: StorageVolume, MountPath: "/scratch"}},
		{name: "hostPath", ds: DataStorage{Type: StorageHostPath, HostPath: "./data"}},
		{name: "hostPath without type", ds: DataStorage{HostPath: "/srv/data"}},
		{name: "unknown type", ds: DataStorage{Type: "bind"}, wantErr: `storage.dataStorage.type must be "volume" or "hostPath", got "bind"`},
		{name: "hostPath type without path", ds: DataStorage{Type: StorageHostPath}, wantErr: "storage.dataStorage.hostPath is required"},
		{name: "relative mountPath", ds: DataStorage{MountPath: "data"}, wantErr: "storage.dataStorage.mountPath must be absolute"},
		{name: "mountPath with a comma", ds: DataStorage{MountPath: "/data,2"}, wantErr: "storage.dataStorage.mountPath must not contain a comma"},
		{name: "mountPath with a colon", ds: DataStorage{MountPath: "/da:ta"}},
		{name: "mountPath /", ds: DataStorage{MountPath: "/"}, wantErr: `storage.dataStorage.mountPath must not be /, got "/"`},
		{name: "mountPath // ", ds: DataStorage{Type: StorageHostPath, HostPath: "/srv", MountPath: "//."}, wantErr: `storage.dataStorage.mountPath must not be /, got "//."`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Cluster{Kind: "Cluster", Name: DefaultClusterName, Storage: Storage{DataStorage: tt.ds}}
			cfg.ApplyDefaults()
			err := cfg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestValidate_DataMountPath(t *testing.T) {
	tests := []struct {
		name      string
		mountPath string
		cluster   func(*Cluster)
		wantErr   string
	}{
		{name: "default"},
		{name: "own path", mountPath: "/scratch"},
		{name: "config", mountPath: "/etc/slurm", wantErr: "storage.dataStorage.mountPath /etc/slurm is where the nodes mount the Slurm configuration"},
		{name: "munge key", mountPath: "/etc/munge/", wantErr: "storage.dataStorage.mountPath /etc/munge/ is where the nodes mount the munge key"},
		{name: "no munge with clientIds", mountPath: "/etc/munge", cluster: func(c *Cluster) {
			c.Identity.Mode = IdentityClientIDs
			c.Nodes = append(c.Nodes, Node{Role: RoleSubmitter})
		}},
		{name: "tmp", mountPath: "/tmp", wantErr: "is where the nodes mount a tmpfs"},
		{name: "run", mountPath: "/run", wantErr: "is where the nodes mount a tmpfs"},
		{name: "run lock", mountPath: "/run//lock", wantErr: "is where the nodes mount a tmpfs"},
		{name: "home without users", mountPath: "/home"},
		{name: "home with users", mountPath: "/home", cluster: func(c *Cluster) { c.Users = []User{{Name: "alice"}} },
			wantErr: "storage.dataStorage.mountPath /home is where the nodes mount the users' home directories"},
		{name: "home of a user", mountPath: "/home/alice/", cluster: func(c *Cluster) {
			c.Users = []User{{Name: "alice"}}
			c.Storage.DataStorage.HostPath = "/srv"
		},
			wantErr: `storage.dataStorage.mountPath /home/alice/ is in the home directory of user "alice"`},
		{name: "below the home of the second user, hostPath", mountPath: "/home/bob/src/x", cluster: func(c *Cluster) {
			c.Users = []User{{Name: "alice"}, {Name: "bob"}}
			c.Storage.DataStorage.Type = StorageHostPath
			c.Storage.DataStorage.HostPath = "/srv/x"
		}, wantErr: `is in the home directory of user "bob"`},
		{name: "volume in the home of a user", mountPath: "/home/alice/data", cluster: func(c *Cluster) {
			c.Users = []User{{Name: "alice"}}
			c.Storage.DataStorage.Type = StorageVolume
		}},
		{name: "home of nobody", mountPath: "/home/alice2", cluster: func(c *Cluster) { c.Users = []User{{Name: "alice"}} }},
		{name: "home of a user without users", mountPath: "/home/alice"},
		{name: "cvmfs without storage.cvmfs", mountPath: "/cvmfs"},
		{name: "cvmfs", mountPath: "/cvmfs", cluster: func(c *Cluster) { c.Storage.CVMFS = true }, wantErr: "is where the nodes mount CVMFS"},
		{name: "state without a backup controller", mountPath: "/var/spool/slurmctld"},
		{name: "state", mountPath: "/var/spool/slurmctld", cluster: func(c *Cluster) { c.Nodes[0].BackupController = true },
			wantErr: "is where the nodes mount the controllers' shared state"},
		{name: "journal without monitoring", mountPath: "/var/log/journal"},
		{name: "journal", mountPath: "/var/log/journal/", cluster: func(c *Cluster) { c.Monitoring = true },
			wantErr: "storage.dataStorage.mountPath /var/log/journal/ is where the nodes mount their journal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Cluster{
				Kind:    "Cluster",
				Name:    DefaultClusterName,
				Nodes:   []Node{{Role: RoleController}, {Role: RoleWorker}},
				Storage: Storage{DataStorage: DataStorage{MountPath: tt.mountPath}},
			}
			if tt.cluster != nil {
				tt.cluster(cfg)
			}
			cfg.ApplyDefaults()
			err := cfg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckCapabilities(t *testing.T) {
	require.NoError(t, CheckCapabilities("capAdd", []string{"SYS_ADMIN", "ALL"}))
	require.NoError(t, CheckCapabilities("capAdd", nil))
	require.EqualError(t, CheckCapabilities("--cap-add", []string{"SYS_ADMIN", "BOGUS"}), `unknown capability "BOGUS" in --cap-add`)
}

func TestCheckDevices(t *testing.T) {
	require.NoError(t, CheckDevices("devices", []string{"/dev/fuse", "/dev/sda:/dev/xvda:rwm"}))
	require.EqualError(t, CheckDevices("devices", []string{"/dev/fuse", "fuse:/dev/fuse"}), `device "fuse:/dev/fuse" in devices: host path must be absolute`)
}

func TestApplyDefaults_MinimalConfig(t *testing.T) {
	cfg := &Cluster{Kind: "Cluster", Name: "default"}
	cfg.ApplyDefaults()

	require.Len(t, cfg.Nodes, 2)
	assert.Equal(t, RoleController, cfg.Nodes[0].Role)
	assert.Equal(t, RoleWorker, cfg.Nodes[1].Role)
}

func TestApplyDefaults_InheritsGlobalDefaults(t *testing.T) {
	cfg := &Cluster{
		Kind: "Cluster",
		Name: "default",
		Defaults: Defaults{
			Image:   "custom:latest",
			CPUs:    4,
			Memory:  "8g",
			TmpSize: "2g",
		},
		Nodes: []Node{
			{Role: RoleController},
			{Role: RoleWorker},
		},
	}
	cfg.ApplyDefaults()

	for _, n := range cfg.Nodes {
		assert.Equal(t, "custom:latest", n.Image, "node %s", n.Role)
		assert.Equal(t, 4, n.CPUs, "node %s", n.Role)
		assert.Equal(t, "8g", n.Memory, "node %s", n.Role)
		assert.Equal(t, "2g", n.TmpSize, "node %s", n.Role)
	}
}

func TestApplyDefaults_NodeOverridesGlobal(t *testing.T) {
	cfg := &Cluster{
		Kind: "Cluster",
		Name: "default",
		Defaults: Defaults{
			Image:  "default:latest",
			CPUs:   2,
			Memory: "4g",
		},
		Nodes: []Node{
			{Role: RoleController, CPUs: 8},
			{Role: RoleWorker, Image: "special:latest"},
		},
	}
	cfg.ApplyDefaults()

	// controller: overrides CPUs, inherits rest
	assert.Equal(t, "default:latest", cfg.Nodes[0].Image)
	assert.Equal(t, 8, cfg.Nodes[0].CPUs)
	assert.Equal(t, "4g", cfg.Nodes[0].Memory)

	// worker: overrides image, inherits rest
	assert.Equal(t, "special:latest", cfg.Nodes[1].Image)
	assert.Equal(t, 2, cfg.Nodes[1].CPUs)
	assert.Equal(t, "4g", cfg.Nodes[1].Memory)
}

func TestApplyDefaults_BuiltinDefaults(t *testing.T) {
	cfg := &Cluster{
		Kind: "Cluster",
		Name: "default",
		Nodes: []Node{
			{Role: RoleController},
			{Role: RoleWorker},
		},
	}
	cfg.ApplyDefaults()

	for _, n := range cfg.Nodes {
		assert.Equal(t, "ghcr.io/gsi-hpc/sind-node:latest", n.Image, "node %s", n.Role)
		assert.Equal(t, 1, n.CPUs, "node %s", n.Role)
		assert.Equal(t, "512m", n.Memory, "node %s", n.Role)
		assert.Equal(t, "256m", n.TmpSize, "node %s", n.Role)
	}
}

func TestValidate_Valid(t *testing.T) {
	tests := []struct {
		name  string
		nodes []Node
	}{
		{
			name: "controller and worker",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleWorker},
			},
		},
		{
			name: "controller, submitter, and worker",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleSubmitter},
				{Role: RoleWorker},
			},
		},
		{
			name: "all roles",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleDB},
				{Role: RoleAPI},
				{Role: RoleSubmitter},
				{Role: RoleWorker},
			},
		},
		{
			name: "unmanaged api in a managed cluster",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleAPI, Managed: new(false)},
				{Role: RoleWorker},
			},
		},
		{
			name: "managed: true on api",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleAPI, Managed: new(true)},
				{Role: RoleWorker},
			},
		},
		{
			name: "api in an unmanaged cluster",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleAPI},
				{Role: RoleWorker},
			},
		},
		{
			name: "unmanaged db in a managed cluster",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleDB, Managed: new(false)},
				{Role: RoleWorker},
			},
		},
		{
			name: "managed: true on db",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleDB, Managed: new(true)},
				{Role: RoleWorker},
			},
		},
		{
			name: "unmanaged db in an unmanaged cluster",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleDB, Managed: new(false)},
				{Role: RoleWorker},
			},
		},
		{
			name: "db in an unmanaged cluster",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleDB},
				{Role: RoleWorker},
			},
		},
		{
			name: "controller with backupController",
			nodes: []Node{
				{Role: RoleController, BackupController: true},
				{Role: RoleWorker},
			},
		},
		{
			name: "managed true on controller",
			nodes: []Node{
				{Role: RoleController, Managed: new(true)},
				{Role: RoleWorker, Managed: new(true)},
			},
		},
		{
			name: "unmanaged controller",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleSubmitter},
				{Role: RoleWorker, Count: 2},
			},
		},
		{
			name: "unmanaged controller with explicitly unmanaged worker",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleWorker, Managed: new(false)},
			},
		},
		{
			name: "unmanaged controller with backupController",
			nodes: []Node{
				{Role: RoleController, Managed: new(false), BackupController: true},
				{Role: RoleWorker},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Cluster{
				Kind:  "Cluster",
				Name:  "default",
				Nodes: tt.nodes,
			}
			require.NoError(t, cfg.Validate())
		})
	}
}

func TestValidate_Constraints(t *testing.T) {
	tests := []struct {
		name    string
		nodes   []Node
		wantErr string
	}{
		{
			name: "missing controller",
			nodes: []Node{
				{Role: RoleWorker},
			},
			wantErr: "exactly one controller",
		},
		{
			name: "multiple controllers",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleController},
				{Role: RoleWorker},
			},
			wantErr: "exactly one controller",
		},
		{
			name: "no worker",
			nodes: []Node{
				{Role: RoleController},
			},
			wantErr: "at least one worker",
		},
		{
			name:    "empty nodes",
			nodes:   []Node{},
			wantErr: "exactly one controller",
		},
		{
			name: "multiple dbs",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleDB},
				{Role: RoleDB},
				{Role: RoleWorker},
			},
			wantErr: "at most one db node allowed, got 2",
		},
		{
			name: "count on db",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleDB, Count: 2},
				{Role: RoleWorker},
			},
			wantErr: "count is only valid for worker",
		},
		{
			name: "multiple apis",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleAPI},
				{Role: RoleAPI},
				{Role: RoleWorker},
			},
			wantErr: "at most one api node allowed, got 2",
		},
		{
			name: "count on api",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleAPI, Count: 2},
				{Role: RoleWorker},
			},
			wantErr: "count is only valid for worker",
		},
		{
			name: "backupController on api",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleAPI, BackupController: true},
				{Role: RoleWorker},
			},
			wantErr: "backupController is only valid for controller",
		},
		{
			name: "managed api under unmanaged controller",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleAPI, Managed: new(true)},
				{Role: RoleWorker},
			},
			wantErr: "api managed: true requires a managed controller",
		},
		{
			name: "managed db under unmanaged controller",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleDB, Managed: new(true)},
				{Role: RoleWorker},
			},
			wantErr: "db managed: true requires a managed controller",
		},
		{
			name: "backupController on db",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleDB, BackupController: true},
				{Role: RoleWorker},
			},
			wantErr: "backupController is only valid for controller",
		},
		{
			name: "multiple submitters",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleSubmitter},
				{Role: RoleSubmitter},
				{Role: RoleWorker},
			},
			wantErr: "at most one submitter",
		},
		{
			name: "count on controller",
			nodes: []Node{
				{Role: RoleController, Count: 2},
				{Role: RoleWorker},
			},
			wantErr: "count is only valid for worker",
		},
		{
			name: "count on submitter",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleSubmitter, Count: 2},
				{Role: RoleWorker},
			},
			wantErr: "count is only valid for worker",
		},
		{
			name: "invalid role",
			nodes: []Node{
				{Role: RoleController},
				{Role: "compute"},
				{Role: RoleWorker},
			},
			wantErr: `invalid role "compute", must be one of: controller, db, api, submitter, worker`,
		},
		{
			name: "managed false on submitter",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleSubmitter, Managed: new(false)},
				{Role: RoleWorker},
			},
			wantErr: `managed is only valid for controller, db, api and worker nodes, not "submitter"`,
		},
		{
			name: "managed true on submitter",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleSubmitter, Managed: new(true)},
				{Role: RoleWorker},
			},
			wantErr: `managed is only valid for controller, db, api and worker nodes, not "submitter"`,
		},
		{
			name: "managed worker under unmanaged controller",
			nodes: []Node{
				{Role: RoleController, Managed: new(false)},
				{Role: RoleWorker, Managed: new(false)},
				{Role: RoleWorker, Managed: new(true)},
			},
			wantErr: "worker managed: true requires a managed controller",
		},
		{
			name: "negative count",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleWorker, Count: -1},
			},
			wantErr: "count must not be negative",
		},
		{
			name: "negative cpus",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleWorker, CPUs: -2},
			},
			wantErr: "cpus must not be negative, got -2",
		},
		{
			name: "backupController on worker",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleWorker, BackupController: true},
			},
			wantErr: "backupController is only valid for controller",
		},
		{
			name: "backupController on submitter",
			nodes: []Node{
				{Role: RoleController},
				{Role: RoleSubmitter, BackupController: true},
				{Role: RoleWorker},
			},
			wantErr: "backupController is only valid for controller",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Cluster{
				Kind:  "Cluster",
				Name:  "default",
				Nodes: tt.nodes,
			}
			require.ErrorContains(t, cfg.Validate(), tt.wantErr)
		})
	}
}

func TestParse_Errors(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name:    "empty input",
			input:   "",
			wantErr: "empty configuration",
		},
		{
			name:    "invalid YAML",
			input:   "{{invalid",
			wantErr: "line 1: did not find expected ',' or '}'",
		},
		{
			name:    "explicit tag that does not fit",
			input:   "kind: Cluster\nname: !!int x",
			wantErr: "cannot decode !!str `x` as a !!int",
		},
		{
			name:    "missing kind",
			input:   "name: dev",
			wantErr: `kind is required: add "kind: Cluster"`,
		},
		{
			name:    "wrong kind",
			input:   "kind: Pod",
			wantErr: `kind must be "Cluster"`,
		},
		{
			name: "node is neither string nor object",
			input: `kind: Cluster
nodes:
  - [1, 2]`,
			wantErr: "nodes[0]: expected an object, got a list",
		},
		{
			name: "node full form with invalid field type",
			input: `kind: Cluster
nodes:
  - role: controller
    cpus: not-a-number`,
			wantErr: "line 4: nodes[0].cpus: expected a whole number, got a string",
		},
		{
			name: "shorthand node with multiple keys",
			input: `kind: Cluster
nodes:
  - worker: 3
    memory: 4g`,
			wantErr: `nodes[0]: a node object needs "role: NAME"`,
		},
		{
			name: "shorthand node with non-integer count",
			input: `kind: Cluster
nodes:
  - worker: abc`,
			wantErr: "nodes[0].worker: expected a whole number, got a string",
		},
		{
			name:    "unknown top-level field",
			input:   "kind: Cluster\nunknownField: value",
			wantErr: "line 2: unknownField: unknown key (valid: kind, name,",
		},
		{
			name: "unknown node field",
			input: `kind: Cluster
nodes:
  - role: controller
    unknownField: value`,
			wantErr: "nodes[0].unknownField: unknown key (valid: role, count,",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestParse_ShorthandZeroCount(t *testing.T) {
	input := `kind: Cluster
nodes:
  - controller
  - worker: 0`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 2)
	assert.Equal(t, RoleWorker, cfg.Nodes[1].Role)
	assert.Equal(t, 0, cfg.Nodes[1].Count)
}

func TestParse_Pipeline(t *testing.T) {
	input := `kind: Cluster
name: test
defaults:
  image: custom:latest
  cpus: 4
nodes:
  - controller
  - submitter
  - worker: 3`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)

	cfg.ApplyDefaults()
	require.NoError(t, cfg.Validate())

	assert.Equal(t, "test", cfg.Name)
	require.Len(t, cfg.Nodes, 3)
	assert.Equal(t, RoleController, cfg.Nodes[0].Role)
	assert.Equal(t, "custom:latest", cfg.Nodes[0].Image)
	assert.Equal(t, 4, cfg.Nodes[0].CPUs)
	assert.Equal(t, "512m", cfg.Nodes[0].Memory)
	assert.Equal(t, RoleSubmitter, cfg.Nodes[1].Role)
	assert.Equal(t, RoleWorker, cfg.Nodes[2].Role)
	assert.Equal(t, 3, cfg.Nodes[2].Count)
}

func TestParse_Realm(t *testing.T) {
	t.Run("omitted defaults to empty", func(t *testing.T) {
		cfg, err := Parse([]byte("kind: Cluster"))
		require.NoError(t, err)
		assert.Equal(t, "", cfg.Realm)
	})

	t.Run("explicit realm", func(t *testing.T) {
		cfg, err := Parse([]byte("kind: Cluster\nrealm: myrealm"))
		require.NoError(t, err)
		assert.Equal(t, "myrealm", cfg.Realm)
	})

	t.Run("realm with name", func(t *testing.T) {
		cfg, err := Parse([]byte("kind: Cluster\nname: dev\nrealm: testrealm"))
		require.NoError(t, err)
		assert.Equal(t, "dev", cfg.Name)
		assert.Equal(t, "testrealm", cfg.Realm)
	})
}

// --- Section type ---

func TestSection_UnmarshalYAML(t *testing.T) {
	var s Section
	require.NoError(t, yaml.Unmarshal([]byte("|\n  SchedulerType=sched/backfill\n"), &s))
	assert.Equal(t, "SchedulerType=sched/backfill\n", s.Content)
	assert.Nil(t, s.Fragments)

	s = Section{}
	require.NoError(t, yaml.Unmarshal([]byte("{scheduling: a, resources: b}"), &s))
	assert.Empty(t, s.Content)
	assert.Equal(t, map[string]string{"scheduling": "a", "resources": "b"}, s.Fragments)

	s = Section{}
	require.NoError(t, yaml.Unmarshal([]byte("~"), &s))
	assert.True(t, s.IsEmpty())
}

func TestSection_MarshalYAML(t *testing.T) {
	out, err := yaml.Marshal(Slurm{
		Main:   Section{Content: "SelectType=select/cons_tres\nMaxJobCount=100\n"},
		Cgroup: Section{Fragments: map[string]string{"b": "x=1", "a": "y=2"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "main: |\n    SelectType=select/cons_tres\n    MaxJobCount=100\ncgroup:\n    a: y=2\n    b: x=1\n", string(out))

	var back Slurm
	require.NoError(t, yaml.Unmarshal(out, &back))
	assert.Equal(t, "SelectType=select/cons_tres\nMaxJobCount=100\n", back.Main.Content)
	assert.Equal(t, map[string]string{"a": "y=2", "b": "x=1"}, back.Cgroup.Fragments)
}

// A block scalar whose first line starts with a tab does not parse.
func TestSection_MarshalYAML_LeadingTab(t *testing.T) {
	slurm := Slurm{
		Main:   Section{Content: "\tSelectType=select/cons_tres\nMaxJobCount=100\n"},
		Cgroup: Section{Fragments: map[string]string{"a": "\tx=1\n", "b": "\ty=2"}},
	}
	out, err := yaml.Marshal(slurm)
	require.NoError(t, err)
	assert.Equal(t, "main: \"\\tSelectType=select/cons_tres\\nMaxJobCount=100\\n\"\ncgroup:\n    a: \"\\tx=1\\n\"\n    b: \"\\ty=2\"\n", string(out))

	var back Slurm
	require.NoError(t, yaml.Unmarshal(out, &back))
	assert.Equal(t, slurm, back)
}

func TestSection_IsEmpty(t *testing.T) {
	assert.True(t, Section{}.IsEmpty())
	assert.False(t, Section{Content: "x"}.IsEmpty())
	assert.False(t, Section{Fragments: map[string]string{"a": "b"}}.IsEmpty())
}

func TestSection_IsMap(t *testing.T) {
	assert.False(t, Section{}.IsMap())
	assert.False(t, Section{Content: "x"}.IsMap())
	assert.True(t, Section{Fragments: map[string]string{"a": "b"}}.IsMap())
}

func TestSection_FragmentNames(t *testing.T) {
	s := Section{Fragments: map[string]string{
		"zebra":  "z",
		"alpha":  "a",
		"middle": "m",
	}}
	assert.Equal(t, []string{"alpha", "middle", "zebra"}, s.FragmentNames())
}

func TestSection_FragmentNamesEmpty(t *testing.T) {
	assert.Empty(t, Section{}.FragmentNames())
	assert.Empty(t, Section{Content: "x"}.FragmentNames())
}

// --- Parse Slurm sections ---

func TestParse_Slurm(t *testing.T) {
	t.Run("main string form", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  main: |
    SchedulerType=sched/backfill`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		assert.Contains(t, cfg.Slurm.Main.Content, "SchedulerType=sched/backfill")
	})

	t.Run("main map form", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  main:
    scheduling: |
      SchedulerType=sched/backfill
    resources: |
      SelectType=select/cons_tres`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		require.Len(t, cfg.Slurm.Main.Fragments, 2)
		assert.Contains(t, cfg.Slurm.Main.Fragments["scheduling"], "SchedulerType=sched/backfill")
		assert.Contains(t, cfg.Slurm.Main.Fragments["resources"], "SelectType=select/cons_tres")
	})

	t.Run("cgroup string form", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  cgroup: |
    ConstrainCores=yes`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		assert.Contains(t, cfg.Slurm.Cgroup.Content, "ConstrainCores=yes")
	})

	t.Run("gres map form", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  gres:
    gpu: |
      Name=gpu Type=tesla File=/dev/nvidia0`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		require.Len(t, cfg.Slurm.Gres.Fragments, 1)
		assert.Contains(t, cfg.Slurm.Gres.Fragments["gpu"], "Name=gpu")
	})

	t.Run("multiple sections", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  main: |
    SchedulerType=sched/backfill
  cgroup: |
    ConstrainCores=yes
  plugstack:
    pbs: |
      optional /usr/lib/slurm/spank_pbs.so`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		assert.NotEmpty(t, cfg.Slurm.Main.Content)
		assert.NotEmpty(t, cfg.Slurm.Cgroup.Content)
		require.Len(t, cfg.Slurm.Plugstack.Fragments, 1)
	})

	t.Run("slurmdbd string form", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  slurmdbd: |
    ArchiveEvents=yes`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		assert.Contains(t, cfg.Slurm.Slurmdbd.Content, "ArchiveEvents=yes")
	})

	t.Run("slurmdbd map form", func(t *testing.T) {
		input := `kind: Cluster
slurm:
  slurmdbd:
    archive: |
      ArchiveEvents=yes`

		cfg, err := Parse([]byte(input))
		require.NoError(t, err)
		require.Len(t, cfg.Slurm.Slurmdbd.Fragments, 1)
		assert.Contains(t, cfg.Slurm.Slurmdbd.Fragments["archive"], "ArchiveEvents=yes")
	})

	t.Run("no slurm section", func(t *testing.T) {
		cfg, err := Parse([]byte("kind: Cluster"))
		require.NoError(t, err)
		assert.True(t, cfg.Slurm.Main.IsEmpty())
		assert.True(t, cfg.Slurm.Cgroup.IsEmpty())
		assert.True(t, cfg.Slurm.Gres.IsEmpty())
		assert.True(t, cfg.Slurm.Topology.IsEmpty())
		assert.True(t, cfg.Slurm.Plugstack.IsEmpty())
		assert.True(t, cfg.Slurm.Slurmdbd.IsEmpty())
	})
}

// --- Validate Slurm sections ---

func TestValidate_SlurmSections(t *testing.T) {
	base := func() *Cluster {
		return &Cluster{
			Kind: "Cluster",
			Name: "default",
			Nodes: []Node{
				{Role: "controller"},
				{Role: "worker"},
			},
		}
	}

	t.Run("valid string form", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Main = Section{Content: "SchedulerType=sched/backfill\n"}
		require.NoError(t, cfg.Validate())
	})

	t.Run("valid map form", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Main = Section{Fragments: map[string]string{
			"scheduling": "SchedulerType=sched/backfill\n",
		}}
		require.NoError(t, cfg.Validate())
	})

	t.Run("empty fragment name", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Main = Section{Fragments: map[string]string{
			"": "content",
		}}
		require.ErrorContains(t, cfg.Validate(), "must not be empty")
	})

	t.Run("fragment names", func(t *testing.T) {
		for _, name := range []string{
			"../escape", `a\b`, "my site", "a#b", "%c", "a%cb", "tab\tname", ".hidden", "-x", ".", "..", "naïve", "a:b",
		} {
			cfg := base()
			cfg.Slurm.Cgroup = Section{Fragments: map[string]string{name: "content"}}
			require.EqualError(t, cfg.Validate(), fmt.Sprintf(
				"slurm cgroup fragment name %q may hold only ASCII letters, digits, '_', '.' and '-', and must not begin with '.' or '-'", name), name)
		}
		for _, name := range []string{"scheduling", "00-site", "gpu.a100", "_x", "Site_1-b"} {
			cfg := base()
			cfg.Slurm.Main = Section{Fragments: map[string]string{name: "MaxJobCount=100\n"}}
			require.NoError(t, cfg.Validate(), name)
		}
	})

	t.Run("both forms", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Topology = Section{Content: "SwitchName=s0 Nodes=worker-0\n", Fragments: map[string]string{"a": "SwitchName=s1\n"}}
		require.EqualError(t, cfg.Validate(), "slurm topology has both content and fragments: a section is a string or a map of fragments")
	})

	t.Run("first bad fragment in name order", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Main = Section{Fragments: map[string]string{
			"a": "SchedulerType=sched/backfill\n", "b": "", "c": "", "d": "", "e": "", "f": "", "g": "", "h": "",
		}}
		for range 20 {
			require.EqualError(t, cfg.Validate(), `slurm main fragment "b" must not be empty`)
		}
	})

	t.Run("empty fragment content", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Gres = Section{Fragments: map[string]string{
			"gpu": "",
		}}
		require.ErrorContains(t, cfg.Validate(), "must not be empty")
	})

	t.Run("all sections valid", func(t *testing.T) {
		cfg := base()
		cfg.Slurm.Main = Section{Content: "SchedulerType=sched/backfill\n"}
		cfg.Slurm.Cgroup = Section{Content: "ConstrainCores=yes\n"}
		cfg.Slurm.Gres = Section{Content: "Name=gpu Type=tesla\n"}
		cfg.Slurm.Topology = Section{Fragments: map[string]string{
			"switches": "SwitchName=s0 Nodes=worker-[0-3]\n",
		}}
		cfg.Slurm.Plugstack = Section{Fragments: map[string]string{
			"pbs": "optional /usr/lib/slurm/spank_pbs.so\n",
		}}
		require.NoError(t, cfg.Validate())
	})
}

func TestValidate_BackupControllerSlurmMain(t *testing.T) {
	base := func(main Section) *Cluster {
		return &Cluster{
			Kind: "Cluster",
			Name: "default",
			Nodes: []Node{
				{Role: RoleController, BackupController: true},
				{Role: RoleWorker},
			},
			Slurm: Slurm{Main: main},
		}
	}

	for _, key := range []string{"SlurmctldHost", "ControlMachine", "BackupController", "BackupAddr", "StateSaveLocation"} {
		t.Run("rejects "+key, func(t *testing.T) {
			require.ErrorContains(t, base(Section{Content: key + "=x\n"}).Validate(), "must not set "+key)
		})
	}

	t.Run("rejects key in fragment", func(t *testing.T) {
		require.ErrorContains(t, base(Section{Fragments: map[string]string{"ha": "  slurmctldhost=x\n"}}).Validate(), "must not set SlurmctldHost")
	})

	t.Run("allows SlurmctldTimeout", func(t *testing.T) {
		require.NoError(t, base(Section{Content: "SlurmctldTimeout=60\n"}).Validate())
	})

	t.Run("allows keys without backup controller", func(t *testing.T) {
		cfg := base(Section{Content: "StateSaveLocation=/data/state\n"})
		cfg.Nodes[0].BackupController = false
		require.NoError(t, cfg.Validate())
	})
}

func TestValidate_UnmanagedSlurmSections(t *testing.T) {
	sections := map[string]func(*Slurm){
		"main":      func(s *Slurm) { s.Main = Section{Content: "SchedulerType=sched/backfill\n"} },
		"cgroup":    func(s *Slurm) { s.Cgroup = Section{Content: "ConstrainCores=yes\n"} },
		"gres":      func(s *Slurm) { s.Gres = Section{Fragments: map[string]string{"gpu": "Name=gpu\n"}} },
		"topology":  func(s *Slurm) { s.Topology = Section{Content: "SwitchName=s0\n"} },
		"plugstack": func(s *Slurm) { s.Plugstack = Section{Content: "optional x.so\n"} },
		"slurmdbd":  func(s *Slurm) { s.Slurmdbd = Section{Content: "ArchiveEvents=yes\n"} },
	}
	for name, set := range sections {
		t.Run("rejects "+name, func(t *testing.T) {
			cfg := &Cluster{
				Kind: "Cluster",
				Name: "default",
				Nodes: []Node{
					{Role: RoleController, Managed: new(false), BackupController: true},
					{Role: RoleWorker},
				},
			}
			set(&cfg.Slurm)
			require.ErrorContains(t, cfg.Validate(), "slurm "+name+" requires a managed controller")
		})
	}
}

func TestCluster_Managed(t *testing.T) {
	c := &Cluster{Nodes: []Node{{Role: RoleController}, {Role: RoleWorker, Managed: new(false)}}}
	assert.True(t, c.Managed(), "controller without managed")
	c.Nodes[0].Managed = new(true)
	assert.True(t, c.Managed(), "managed: true")
	c.Nodes[0].Managed = new(false)
	assert.False(t, c.Managed(), "managed: false")
	assert.True(t, (&Cluster{}).Managed(), "no controller")
}

func TestSection_SetsParameter(t *testing.T) {
	s := Section{Content: "# SlurmctldTimeout=1\nSchedulerType=sched/backfill # SlurmctldTimeout=2\n"}
	assert.False(t, s.SetsParameter("SlurmctldTimeout"))
	assert.True(t, s.SetsParameter("schedulertype"))
	assert.False(t, Section{}.SetsParameter("SlurmctldTimeout"))

	frag := Section{Fragments: map[string]string{"a": "X=1\n", "b": "SlurmctldTimeout=60\n"}}
	assert.True(t, frag.SetsParameter("SlurmctldTimeout"))
}

func TestValidate_SlurmdbdSection(t *testing.T) {
	cfg := &Cluster{
		Kind:  "Cluster",
		Name:  "default",
		Nodes: []Node{{Role: RoleController}, {Role: RoleWorker}},
		Slurm: Slurm{Slurmdbd: Section{Content: "ArchiveEvents=yes\n"}},
	}
	const wantErr = "slurm slurmdbd requires a managed db node: sind writes no slurmdbd.conf for an unmanaged one"
	err := cfg.Validate()
	require.EqualError(t, err, wantErr)

	cfg.Nodes = append(cfg.Nodes, Node{Role: RoleDB, Managed: new(false)})
	require.EqualError(t, cfg.Validate(), wantErr)

	cfg.Nodes[2].Managed = nil
	require.NoError(t, cfg.Validate())

	cfg.Slurm.Slurmdbd = Section{Fragments: map[string]string{"archive": ""}}
	err = cfg.Validate()
	require.EqualError(t, err, `slurm slurmdbd fragment "archive" must not be empty`)
}

func TestCluster_HasManagedDB(t *testing.T) {
	tests := []struct {
		name  string
		nodes []Node
		want  bool
	}{
		{"no db", []Node{{Role: RoleController}, {Role: RoleWorker}}, false},
		{"db", []Node{{Role: RoleController}, {Role: RoleDB}, {Role: RoleWorker}}, true},
		{"managed: true db", []Node{{Role: RoleController}, {Role: RoleDB, Managed: new(true)}, {Role: RoleWorker}}, true},
		{"unmanaged db", []Node{{Role: RoleController}, {Role: RoleDB, Managed: new(false)}, {Role: RoleWorker}}, false},
		{"db in an unmanaged cluster", []Node{{Role: RoleController, Managed: new(false)}, {Role: RoleDB}, {Role: RoleWorker}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Cluster{Nodes: tt.nodes}
			assert.Equal(t, tt.want, c.HasManagedDB())
		})
	}
}

func TestCluster_HasManagedAPI(t *testing.T) {
	tests := []struct {
		name  string
		nodes []Node
		want  bool
	}{
		{"no api", []Node{{Role: RoleController}, {Role: RoleDB}, {Role: RoleWorker}}, false},
		{"api", []Node{{Role: RoleController}, {Role: RoleAPI}, {Role: RoleWorker}}, true},
		{"managed: true api", []Node{{Role: RoleController}, {Role: RoleAPI, Managed: new(true)}, {Role: RoleWorker}}, true},
		{"unmanaged api", []Node{{Role: RoleController}, {Role: RoleAPI, Managed: new(false)}, {Role: RoleWorker}}, false},
		{"api in an unmanaged cluster", []Node{{Role: RoleController, Managed: new(false)}, {Role: RoleAPI}, {Role: RoleWorker}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Cluster{Nodes: tt.nodes}
			assert.Equal(t, tt.want, c.HasManagedAPI())
		})
	}
}

func TestCluster_HasBackupController(t *testing.T) {
	c := &Cluster{Nodes: []Node{{Role: RoleController}, {Role: RoleWorker}}}
	assert.False(t, c.HasBackupController())
	c.Nodes[0].BackupController = true
	assert.True(t, c.HasBackupController())
}

// --- Security fields: capAdd, capDrop, devices, securityOpt ---

func TestParse_SecurityFields(t *testing.T) {
	input := `kind: Cluster
nodes:
  - role: controller
  - role: worker
    count: 3
    capAdd:
      - SYS_ADMIN
    devices:
      - /dev/fuse`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 2)

	assert.Empty(t, cfg.Nodes[0].CapAdd)
	assert.Equal(t, []string{"SYS_ADMIN"}, cfg.Nodes[1].CapAdd)
	assert.Equal(t, []string{"/dev/fuse"}, cfg.Nodes[1].Devices)
}

func TestParse_SecurityFieldsAllFields(t *testing.T) {
	input := `kind: Cluster
nodes:
  - role: controller
  - role: worker
    capAdd:
      - SYS_ADMIN
      - NET_ADMIN
    capDrop:
      - MKNOD
    devices:
      - /dev/fuse
      - /dev/sda:/dev/xvda:rwm
    securityOpt:
      - apparmor=unconfined`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	require.Len(t, cfg.Nodes, 2)

	w := cfg.Nodes[1]
	assert.Equal(t, []string{"SYS_ADMIN", "NET_ADMIN"}, w.CapAdd)
	assert.Equal(t, []string{"MKNOD"}, w.CapDrop)
	assert.Equal(t, []string{"/dev/fuse", "/dev/sda:/dev/xvda:rwm"}, w.Devices)
	assert.Equal(t, []string{"apparmor=unconfined"}, w.SecurityOpt)
}

func TestParse_SecurityFieldsInDefaults(t *testing.T) {
	input := `kind: Cluster
defaults:
  capAdd:
    - SYS_ADMIN
  devices:
    - /dev/fuse
nodes:
  - role: controller
  - role: worker`

	cfg, err := Parse([]byte(input))
	require.NoError(t, err)
	assert.Equal(t, []string{"SYS_ADMIN"}, cfg.Defaults.CapAdd)
	assert.Equal(t, []string{"/dev/fuse"}, cfg.Defaults.Devices)
}

func TestApplyDefaults_SecurityFieldsMerge(t *testing.T) {
	cfg := &Cluster{
		Kind: "Cluster",
		Name: "default",
		Defaults: Defaults{
			CapAdd:  []string{"SYS_ADMIN"},
			Devices: []string{"/dev/fuse"},
		},
		Nodes: []Node{
			{Role: RoleController},
			{Role: RoleWorker, CapAdd: []string{"NET_ADMIN"}, Devices: []string{"/dev/sda"}},
		},
	}
	cfg.ApplyDefaults()

	// Controller inherits defaults only
	assert.Equal(t, []string{"SYS_ADMIN"}, cfg.Nodes[0].CapAdd)
	assert.Equal(t, []string{"/dev/fuse"}, cfg.Nodes[0].Devices)

	// Worker merges defaults + per-node
	assert.Equal(t, []string{"SYS_ADMIN", "NET_ADMIN"}, cfg.Nodes[1].CapAdd)
	assert.Equal(t, []string{"/dev/fuse", "/dev/sda"}, cfg.Nodes[1].Devices)
}

func TestApplyDefaults_SecurityFieldsMergeDeduplicate(t *testing.T) {
	cfg := &Cluster{
		Kind: "Cluster",
		Name: "default",
		Defaults: Defaults{
			CapAdd: []string{"SYS_ADMIN"},
		},
		Nodes: []Node{
			{Role: RoleController},
			{Role: RoleWorker, CapAdd: []string{"SYS_ADMIN", "NET_ADMIN"}},
		},
	}
	cfg.ApplyDefaults()

	// Duplicate SYS_ADMIN from defaults + node should be deduplicated
	assert.Equal(t, []string{"SYS_ADMIN", "NET_ADMIN"}, cfg.Nodes[1].CapAdd)
}

func TestApplyDefaults_SecurityFieldsEmpty(t *testing.T) {
	cfg := &Cluster{
		Kind: "Cluster",
		Name: "default",
		Nodes: []Node{
			{Role: RoleController},
			{Role: RoleWorker},
		},
	}
	cfg.ApplyDefaults()

	// No security fields set — should remain nil
	assert.Nil(t, cfg.Nodes[0].CapAdd)
	assert.Nil(t, cfg.Nodes[0].CapDrop)
	assert.Nil(t, cfg.Nodes[0].Devices)
	assert.Nil(t, cfg.Nodes[0].SecurityOpt)
}

func TestValidate_SecurityFields(t *testing.T) {
	base := func() *Cluster {
		return &Cluster{
			Kind: "Cluster",
			Name: "default",
			Nodes: []Node{
				{Role: "controller"},
				{Role: "worker"},
			},
		}
	}

	t.Run("valid capabilities", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].CapAdd = []string{"SYS_ADMIN", "NET_ADMIN"}
		cfg.Nodes[1].CapDrop = []string{"MKNOD"}
		require.NoError(t, cfg.Validate())
	})

	t.Run("ALL capability", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].CapAdd = []string{"ALL"}
		require.NoError(t, cfg.Validate())
	})

	t.Run("invalid capAdd", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].CapAdd = []string{"INVALID_CAP"}
		require.ErrorContains(t, cfg.Validate(), `unknown capability "INVALID_CAP" in capAdd`)
	})

	t.Run("invalid capDrop", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].CapDrop = []string{"NOT_A_CAP"}
		require.ErrorContains(t, cfg.Validate(), `unknown capability "NOT_A_CAP" in capDrop`)
	})

	t.Run("valid devices", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].Devices = []string{"/dev/fuse", "/dev/sda:/dev/xvda:rwm"}
		require.NoError(t, cfg.Validate())
	})

	t.Run("device path not absolute", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].Devices = []string{"dev/fuse"}
		require.ErrorContains(t, cfg.Validate(), "in devices: host path must be absolute")
	})

	t.Run("valid security opts", func(t *testing.T) {
		cfg := base()
		cfg.Nodes[1].SecurityOpt = []string{"apparmor=unconfined"}
		require.NoError(t, cfg.Validate())
	})
}

func TestValidateAll(t *testing.T) {
	cfg := &Cluster{
		Name: "Bad Name",
		Nodes: []Node{
			{Role: "boss"},
			{Role: RoleSubmitter, Managed: new(true)},
			{Role: RoleWorker, CapAdd: []string{"FLY"}},
		},
	}
	cfg.ApplyDefaults()

	errs := cfg.ValidateAll()
	var texts []string
	for _, err := range errs {
		texts = append(texts, err.Error())
	}
	require.Len(t, texts, 5, "%q", texts)
	assert.Contains(t, texts[0], "Bad Name")
	assert.Contains(t, texts[1], `invalid role "boss"`)
	assert.Contains(t, texts[2], "managed is only valid")
	assert.Contains(t, texts[3], "exactly one controller required")
	assert.Contains(t, texts[4], "FLY")
	assert.Equal(t, errs[0], cfg.Validate(), "Validate returns the first error")
}

// A wrong entry of defaults, which ApplyDefaults gives each node group,
// is one error, not one for each group.
func TestValidateAll_DefaultsListOnce(t *testing.T) {
	cfg := &Cluster{Name: "dev", Nodes: []Node{{Role: RoleController}, {Role: RoleWorker}, {Role: RoleSubmitter}}}
	cfg.Defaults.CapAdd = []string{"FLY"}
	cfg.Defaults.Devices = []string{"dev/fuse"}
	cfg.ApplyDefaults()

	errs := cfg.ValidateAll()
	require.Len(t, errs, 2, "%q", errs)
	assert.ErrorContains(t, errs[0], "FLY")
	assert.ErrorContains(t, errs[1], "dev/fuse")
}

func TestValidateAll_Valid(t *testing.T) {
	cfg := &Cluster{Name: "dev", Nodes: []Node{{Role: RoleController}, {Role: RoleWorker}}}
	cfg.ApplyDefaults()
	assert.Empty(t, cfg.ValidateAll())
	assert.NoError(t, cfg.Validate())
}
