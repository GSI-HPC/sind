// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeLabels(t *testing.T) {
	labels := nodeLabels(mesh.DefaultRealm, "dev", config.RoleController, true, "25.11.0", "", 1)

	assert.Equal(t, docker.Labels{
		"sind.realm":                              mesh.DefaultRealm,
		"sind.cluster":                            "dev",
		"sind.role":                               "controller",
		"sind.managed":                            "true",
		"sind.slurm.version":                      "25.11.0",
		"sind.data.hostpath":                      "",
		"com.docker.compose.project":              "sind-dev",
		"com.docker.compose.service":              "controller",
		"com.docker.compose.container-number":     "1",
		"com.docker.compose.oneoff":               "False",
		"com.docker.compose.config-hash":          "",
		"com.docker.compose.project.config_files": "",
	}, labels)
}

func TestNodeLabels_NoSlurmVersion(t *testing.T) {
	labels := nodeLabels(mesh.DefaultRealm, "dev", config.RoleWorker, false, "", "", 3)

	assert.Equal(t, docker.Labels{
		"sind.realm":                              mesh.DefaultRealm,
		"sind.cluster":                            "dev",
		"sind.role":                               "worker",
		"sind.managed":                            "false",
		"sind.slurm.version":                      "",
		"sind.data.hostpath":                      "",
		"com.docker.compose.project":              "sind-dev",
		"com.docker.compose.service":              "worker",
		"com.docker.compose.container-number":     "3",
		"com.docker.compose.oneoff":               "False",
		"com.docker.compose.config-hash":          "",
		"com.docker.compose.project.config_files": "",
	}, labels, "empty slurm version label overrides the image's")
}

func TestNodeLabels_WithDataHostPath(t *testing.T) {
	labels := nodeLabels(mesh.DefaultRealm, "dev", config.RoleController, true, "25.11.0", "/home/user/project", 1)

	assert.Equal(t, "/home/user/project", labels[LabelDataHostPath])
}

func TestNodeLabels_NoDataHostPath(t *testing.T) {
	labels := nodeLabels(mesh.DefaultRealm, "dev", config.RoleController, true, "25.11.0", "", 1)

	hostPath, ok := labels[LabelDataHostPath]
	assert.True(t, ok, "set empty in volume mode, so that an image label cannot show through")
	assert.Empty(t, hostPath)
}

func TestIsManaged(t *testing.T) {
	assert.True(t, isManaged(docker.Labels{LabelManaged: "true"}))
	assert.False(t, isManaged(docker.Labels{LabelManaged: "false"}))
	assert.True(t, isManaged(docker.Labels{LabelRole: "worker"}), "created before the label existed")
	assert.True(t, isManaged(nil))
}

func defaultRunConfig() nodeRunConfig {
	return nodeRunConfig{
		Realm:           mesh.DefaultRealm,
		ClusterName:     "dev",
		ShortName:       "controller",
		Role:            "controller",
		Image:           "ghcr.io/gsi-hpc/sind-node:25.11",
		CPUs:            2,
		Memory:          "2g",
		TmpSize:         "1g",
		SlurmVersion:    "25.11.0",
		DNSIP:           "172.18.0.2",
		Managed:         true,
		ContainerNumber: 1,
	}
}

func TestBuildRunArgs_Basic(t *testing.T) {
	cfg := defaultRunConfig()
	args := buildRunArgs(cfg)

	// Container name
	name, ok := testutil.ArgValue(args, "--name")
	assert.True(t, ok, "--name flag present")
	assert.Equal(t, "sind-dev-controller", name)

	// Hostname
	hostname, ok := testutil.ArgValue(args, "--hostname")
	assert.True(t, ok, "--hostname flag present")
	assert.Equal(t, "controller", hostname)

	// The image runs the node entrypoint, which ends by starting systemd
	assert.Equal(t, []string{"--entrypoint", "/bin/sh", "ghcr.io/gsi-hpc/sind-node:25.11", "-c", nodeEntrypoint},
		args[len(args)-5:])

	// Labels
	labels := testutil.ArgValues(args, "--label")
	assert.Contains(t, labels, "sind.realm="+mesh.DefaultRealm)
	assert.Contains(t, labels, "sind.cluster=dev")
	assert.Contains(t, labels, "sind.role=controller")
	assert.Contains(t, labels, "sind.managed=true")
	assert.Contains(t, labels, "sind.slurm.version=25.11.0")
	assert.Contains(t, labels, "com.docker.compose.project=sind-dev")
	assert.Contains(t, labels, "com.docker.compose.service=controller")
	assert.Contains(t, labels, "com.docker.compose.container-number=1")
	assert.Contains(t, labels, "com.docker.compose.oneoff=False")
	assert.Contains(t, labels, "com.docker.compose.config-hash=")
	assert.Contains(t, labels, "com.docker.compose.project.config_files=")
}

func TestBuildRunArgs_ComputeNode(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.ShortName = "worker-0"
	cfg.Role = "worker"
	cfg.Managed = false
	args := buildRunArgs(cfg)

	name, _ := testutil.ArgValue(args, "--name")
	assert.Equal(t, "sind-dev-worker-0", name)

	hostname, _ := testutil.ArgValue(args, "--hostname")
	assert.Equal(t, "worker-0", hostname)

	labels := testutil.ArgValues(args, "--label")
	assert.Contains(t, labels, "sind.role=worker")
	assert.Contains(t, labels, "sind.managed=false")
}

func TestBuildRunArgs_NoSlurmVersion(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.SlurmVersion = ""
	args := buildRunArgs(cfg)

	// An empty label overrides the one the sind-node image carries.
	labels := testutil.ArgValues(args, "--label")
	assert.Contains(t, labels, "sind.cluster=dev")
	assert.Contains(t, labels, "sind.role=controller")
	assert.Contains(t, labels, "sind.slurm.version=")
}

func TestBuildRunArgs_Network(t *testing.T) {
	cfg := defaultRunConfig()
	args := buildRunArgs(cfg)

	network, ok := testutil.ArgValue(args, "--network")
	assert.True(t, ok, "--network flag present")
	assert.Equal(t, "name=sind-dev-net,gw-priority=1", network, "cluster network first in name resolution")
	assert.Equal(t, []string{"name=sind-dev-net,gw-priority=1"}, testutil.ArgValues(args, "--network"), "no mesh without MeshNetwork")

	cfg.MeshNetwork = "sind-mesh"
	assert.Equal(t, []string{"name=sind-dev-net,gw-priority=1", "sind-mesh"}, testutil.ArgValues(buildRunArgs(cfg), "--network"),
		"the cluster network stays the network mode, the mesh joins next to it")

	dns, ok := testutil.ArgValue(args, "--dns")
	assert.True(t, ok, "--dns flag present")
	assert.Equal(t, "172.18.0.2", dns)

	search, ok := testutil.ArgValue(args, "--dns-search")
	assert.True(t, ok, "--dns-search flag present")
	assert.Equal(t, "dev.sind.sind", search)
}

func TestBuildRunArgs_Network_NoDNSIP(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DNSIP = ""
	args := buildRunArgs(cfg)

	_, ok := testutil.ArgValue(args, "--dns")
	assert.False(t, ok, "--dns flag absent when DNSIP empty")

	_, ok = testutil.ArgValue(args, "--dns-search")
	assert.True(t, ok, "--dns-search still present")
}

func TestBuildRunArgs_Mounts(t *testing.T) {
	tests := []struct {
		name     string
		role     config.Role
		wantConf string
	}{
		{
			name:     "controller gets rw config",
			role:     config.RoleController,
			wantConf: "sind-dev-config:/etc/slurm:rw",
		},
		{
			name:     "worker gets ro config",
			role:     config.RoleWorker,
			wantConf: "sind-dev-config:/etc/slurm:ro",
		},
		{
			name:     "submitter gets ro config",
			role:     config.RoleSubmitter,
			wantConf: "sind-dev-config:/etc/slurm:ro",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultRunConfig()
			cfg.Role = tt.role
			cfg.ShortName = string(tt.role)
			args := buildRunArgs(cfg)

			volumes := testutil.ArgValues(args, "-v")
			assert.Contains(t, volumes, tt.wantConf)
			assert.Contains(t, volumes, "sind-dev-munge:/etc/munge:ro")
			assert.Contains(t, testutil.ArgValues(args, "--mount"), "type=volume,source=sind-dev-data,target=/data")
		})
	}
}

func TestBuildRunArgs_Mounts_SharedState(t *testing.T) {
	cfg := defaultRunConfig()
	assert.NotContains(t, testutil.ArgValues(buildRunArgs(cfg), "-v"), "sind-dev-state:/var/spool/slurmctld:rw")

	cfg.SharedState = true
	assert.Contains(t, testutil.ArgValues(buildRunArgs(cfg), "-v"), "sind-dev-state:/var/spool/slurmctld:rw")
}

func TestBuildRunArgs_Mounts_HostPath(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DataHostPath = "/home/user/data"
	cfg.DataMountPath = "/shared"
	args := buildRunArgs(cfg)

	assert.Equal(t, []string{"type=bind,source=/home/user/data,target=/shared"}, testutil.ArgValues(args, "--mount"),
		"--mount, which fails on a missing source that -v would create as root")
	for _, v := range testutil.ArgValues(args, "-v") {
		assert.NotContains(t, v, "sind-dev-data")
		assert.NotContains(t, v, "/home/user/data")
	}
}

// TestBuildRunArgs_Mounts_HostPathQuoted checks that a path with a comma or a
// quote is CSV-quoted, as Docker reads a --mount value as a CSV record.
func TestBuildRunArgs_Mounts_HostPathQuoted(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DataHostPath = `/srv/run,2024/"x"`
	cfg.DataMountPath = "/my data"
	args := buildRunArgs(cfg)

	mount := testutil.ArgValues(args, "--mount")
	require.Len(t, mount, 1)
	assert.Equal(t, `type=bind,"source=/srv/run,2024/""x""",target=/my data`, mount[0])

	fields, err := csv.NewReader(strings.NewReader(mount[0])).Read()
	require.NoError(t, err)
	assert.Equal(t, []string{"type=bind", `source=/srv/run,2024/"x"`, "target=/my data"}, fields)
}

func TestBuildRunArgs_Mounts_DefaultDataPath(t *testing.T) {
	cfg := defaultRunConfig()
	args := buildRunArgs(cfg)

	assert.Contains(t, testutil.ArgValues(args, "--mount"), "type=volume,source=sind-dev-data,target=/data")
}

func TestBuildRunArgs_Mounts_HostPathDefaultMount(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DataHostPath = "/home/user/data"
	// DataMountPath left empty — should default to /data
	args := buildRunArgs(cfg)

	assert.Equal(t, []string{"type=bind,source=/home/user/data,target=/data"}, testutil.ArgValues(args, "--mount"))
}

func TestBuildRunArgs_Mounts_CustomMountPath(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DataMountPath = "/shared"
	// DataHostPath left empty — should use docker volume
	args := buildRunArgs(cfg)

	assert.Equal(t, []string{"type=volume,source=sind-dev-data,target=/shared"}, testutil.ArgValues(args, "--mount"))
}

// mountsBesideData returns the --mount values of args other than that of
// cluster dev's data volume.
func mountsBesideData(args []string) []string {
	return slices.DeleteFunc(testutil.ArgValues(args, "--mount"), func(m string) bool {
		return strings.HasPrefix(m, "type=volume,source=sind-dev-data,")
	})
}

// TestBuildRunArgs_Mounts_VolumeColon checks that a data mount point with a
// colon reaches Docker whole: -v would split it.
func TestBuildRunArgs_Mounts_VolumeColon(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DataMountPath = "/data:2024"
	args := buildRunArgs(cfg)

	assert.Equal(t, []string{"type=volume,source=sind-dev-data,target=/data:2024"}, testutil.ArgValues(args, "--mount"))
	for _, v := range testutil.ArgValues(args, "-v") {
		assert.NotContains(t, v, "sind-dev-data")
	}
}

func TestBuildRunArgs_DataMountPathLabel(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.DataMountPath = "/shared"

	assert.Contains(t, testutil.ArgValues(buildRunArgs(cfg), "--label"), LabelDataMountPath+"=/shared")
}

func TestBuildRunArgs_DataMountPathLabelForDefault(t *testing.T) {
	for _, mountPath := range []string{"", DefaultDataMountPath} {
		cfg := defaultRunConfig()
		cfg.DataMountPath = mountPath

		assert.Contains(t, testutil.ArgValues(buildRunArgs(cfg), "--label"), LabelDataMountPath+"=/data")
	}
}

// TestBuildRunArgs_ReadBackLabelsAlwaysSet checks that a node of a cluster
// that records nothing in them (volume mode, no CVMFS, no users, identity
// local) still gets every label sind reads back: Docker merges the image's
// labels into the container's, so a label left out could come from the
// image, e.g. sind.data.hostpath=/ for sind create worker to bind-mount.
func TestBuildRunArgs_ReadBackLabelsAlwaysSet(t *testing.T) {
	cfg := defaultRunConfig()
	labels := map[string]string{}
	for _, l := range testutil.ArgValues(buildRunArgs(cfg), "--label") {
		k, v, _ := strings.Cut(l, "=")
		labels[k] = v
	}

	for key, want := range map[string]string{
		LabelSlurmVersion:  "25.11.0",
		LabelDataHostPath:  "",
		LabelDataMountPath: DefaultDataMountPath,
		LabelCVMFS:         "",
		LabelUsers:         "",
		LabelGroups:        "",
		LabelIdentity:      string(config.IdentityLocal),
	} {
		got, ok := labels[key]
		if assert.True(t, ok, "label %s set", key) {
			assert.Equal(t, want, got, key)
		}
	}
}

func TestBuildRunArgs_CVMFS(t *testing.T) {
	tests := []struct {
		backend   config.StorageType
		wantMount string
	}{
		{config.StorageVolume, "type=volume,volume-driver=cvmfs,source=cvmfs,target=/cvmfs,readonly"},
		{config.StorageHostPath, "type=bind,source=/cvmfs,target=/cvmfs,readonly,bind-propagation=rslave"},
	}
	for _, tt := range tests {
		t.Run(string(tt.backend), func(t *testing.T) {
			cfg := defaultRunConfig()
			cfg.CVMFS = tt.backend
			args := buildRunArgs(cfg)

			assert.Equal(t, []string{tt.wantMount}, mountsBesideData(args))
			assert.Contains(t, testutil.ArgValues(args, "--label"), LabelCVMFS+"="+string(tt.backend))
		})
	}
}

func TestBuildRunArgs_NoCVMFS(t *testing.T) {
	args := buildRunArgs(defaultRunConfig())

	assert.Empty(t, mountsBesideData(args))
	assert.Contains(t, testutil.ArgValues(args, "--label"), LabelCVMFS+"=")
}

func TestDataMountPath(t *testing.T) {
	assert.Equal(t, DefaultDataMountPath, dataMountPath(nil))
	assert.Equal(t, "/shared", dataMountPath(docker.Labels{LabelDataMountPath: "/shared"}))
}

func TestBuildRunArgs_Resources(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.CPUs = 4
	cfg.Memory = "8g"
	cfg.TmpSize = "2g"
	args := buildRunArgs(cfg)

	cpus, ok := testutil.ArgValue(args, "--cpus")
	assert.True(t, ok)
	assert.Equal(t, "4", cpus)

	memory, ok := testutil.ArgValue(args, "--memory")
	assert.True(t, ok)
	assert.Equal(t, "8g", memory)

	// No swap, and /dev/shm half the memory.
	swap, ok := testutil.ArgValue(args, "--memory-swap")
	assert.True(t, ok)
	assert.Equal(t, "8g", swap)
	shm, ok := testutil.ArgValue(args, "--shm-size")
	assert.True(t, ok)
	assert.Equal(t, "4096m", shm)

	tmpfs := testutil.ArgValues(args, "--tmpfs")
	assert.Contains(t, tmpfs, "/tmp:rw,nosuid,nodev,size=2g")
	assert.Contains(t, tmpfs, "/run:exec,mode=755,size=64m")
	assert.Contains(t, tmpfs, "/run/lock")
}

func TestBuildRunArgs_ShmSize(t *testing.T) {
	for memory, want := range map[string]string{"512m": "256m", "1g": "512m", "7m": "3m"} {
		cfg := defaultRunConfig()
		cfg.Memory = memory
		shm, ok := testutil.ArgValue(buildRunArgs(cfg), "--shm-size")
		assert.True(t, ok, memory)
		assert.Equal(t, want, shm, memory)
	}

	// A memory value sind cannot read leaves /dev/shm at Docker's default;
	// Docker rejects or reads --memory itself.
	cfg := defaultRunConfig()
	cfg.Memory = "lots"
	_, ok := testutil.ArgValue(buildRunArgs(cfg), "--shm-size")
	assert.False(t, ok)
}

func TestBuildRunArgs_SecurityOpts(t *testing.T) {
	cfg := defaultRunConfig()
	args := buildRunArgs(cfg)

	secOpts := testutil.ArgValues(args, "--security-opt")
	assert.Contains(t, secOpts, "writable-cgroups=true")
	assert.Contains(t, secOpts, "label=disable")

	// Private cgroup namespace for systemd
	cgroupns, ok := testutil.ArgValue(args, "--cgroupns")
	assert.True(t, ok)
	assert.Equal(t, "private", cgroupns)
}

func TestBuildRunArgs_NeverPulls(t *testing.T) {
	cfg := defaultRunConfig()
	args := buildRunArgs(cfg)

	_, ok := testutil.ArgValue(args, "--pull")
	assert.False(t, ok, "--pull flag absent by default")
}

func TestBuildRunArgs_DefaultCluster(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.ClusterName = "default"
	args := buildRunArgs(cfg)

	name, _ := testutil.ArgValue(args, "--name")
	assert.Equal(t, "sind-default-controller", name)

	network, _ := testutil.ArgValue(args, "--network")
	assert.Equal(t, "name=sind-default-net,gw-priority=1", network)

	search, _ := testutil.ArgValue(args, "--dns-search")
	assert.Equal(t, "default.sind.sind", search)
}

// --- createNode ---

func TestCreateNode(t *testing.T) {
	var m mock.Executor
	m.AddResult("abc123\n", "", nil) // CreateContainer
	m.AddResult("", "", nil)         // StartContainer

	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	cfg := defaultRunConfig()

	id, err := createNode(t.Context(), c, mgr, cfg)
	require.NoError(t, err)
	assert.Equal(t, docker.ContainerID("abc123"), id)

	// No docker network connect: the node joins the mesh on create.
	require.Len(t, m.Calls, 2)

	// CreateContainer: first arg is "create", then the image and its entrypoint arguments
	assert.Equal(t, "create", m.Calls[0].Args[0])
	assert.Equal(t, []string{"name=sind-dev-net,gw-priority=1", "sind-mesh"}, testutil.ArgValues(m.Calls[0].Args, "--network"))
	assert.Equal(t, []string{"ghcr.io/gsi-hpc/sind-node:25.11", "-c", nodeEntrypoint}, m.Calls[0].Args[len(m.Calls[0].Args)-3:])

	// StartContainer
	assert.Equal(t, []string{"start", "sind-dev-controller"}, m.Calls[1].Args)
}

func TestCreateNode_CreateError(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("image not found"))

	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	cfg := defaultRunConfig()

	_, err := createNode(t.Context(), c, mgr, cfg)
	assert.ErrorContains(t, err, "creating container")
	assert.Len(t, m.Calls, 1)
}

func TestCreateNode_StartError(t *testing.T) {
	var m mock.Executor
	m.AddResult("abc123\n", "", nil)                // CreateContainer
	m.AddResult("", "", fmt.Errorf("start failed")) // StartContainer

	c := docker.NewClient(&m)
	mgr := mesh.NewManager(c, mesh.DefaultRealm)
	cfg := defaultRunConfig()

	_, err := createNode(t.Context(), c, mgr, cfg)
	assert.ErrorContains(t, err, "starting container")
	assert.Len(t, m.Calls, 2)
}

// --- nodeRunConfigs ---

func TestNodeRunConfigs_Minimal(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "172.18.0.2", "25.11.0", "")

	require.Len(t, configs, 2)
	assert.Equal(t, "controller", configs[0].ShortName)
	assert.Equal(t, config.RoleController, configs[0].Role)
	assert.True(t, configs[0].Managed, "controller defaults to managed")
	assert.Equal(t, "worker-0", configs[1].ShortName)
	assert.Equal(t, config.RoleWorker, configs[1].Role)
	assert.True(t, configs[1].Managed, "worker defaults to managed")
	// Shared fields
	for _, c := range configs {
		assert.Equal(t, "dev", c.ClusterName)
		assert.Equal(t, "img:1", c.Image)
		assert.Equal(t, "172.18.0.2", c.DNSIP)
		assert.Equal(t, "25.11.0", c.SlurmVersion)
	}
}

func TestNodeRunConfigs_MultiComputeGroups(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 2, Image: "img:1", CPUs: 4, Memory: "8g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 4)
	assert.Equal(t, "worker-0", configs[1].ShortName)
	assert.Equal(t, 4, configs[1].CPUs)
	assert.Equal(t, "worker-1", configs[2].ShortName)
	assert.Equal(t, 4, configs[2].CPUs)
	assert.Equal(t, "worker-2", configs[3].ShortName)
	assert.Equal(t, 2, configs[3].CPUs)
	// The compose container number of a worker is its index, from 1, over
	// all worker groups.
	for i, rc := range configs[1:] {
		assert.Equal(t, i+1, rc.ContainerNumber, rc.ShortName)
	}
}

func TestNodeRunConfigs_WithSubmitter(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleSubmitter, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 3)
	assert.Equal(t, "controller", configs[0].ShortName)
	assert.Equal(t, "submitter", configs[1].ShortName)
	assert.True(t, configs[1].Managed, "submitter of a managed cluster")
	assert.Equal(t, "worker-0", configs[2].ShortName)
}

func TestNodeRunConfigs_WithDB(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController},
			{Role: config.RoleDB, Image: "img:1", CPUs: 2, Memory: "1g", TmpSize: "1g"},
			{Role: config.RoleWorker},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "10.0.0.2", "25.11.10", "")

	require.Len(t, configs, 3)
	db := configs[1]
	assert.Equal(t, "db", db.ShortName)
	assert.Equal(t, config.RoleDB, db.Role)
	assert.Equal(t, "img:1", db.Image)
	assert.Equal(t, 2, db.CPUs)
	assert.Equal(t, "1g", db.Memory)
	assert.Equal(t, "25.11.10", db.SlurmVersion)
	assert.Equal(t, 1, db.ContainerNumber)
	assert.True(t, db.Managed, "db of a managed cluster")
	assert.False(t, db.SharedState)
}

func TestNodeRunConfigs_WithAPI(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController},
			{Role: config.RoleAPI, Image: "img:1", CPUs: 2, Memory: "1g", TmpSize: "1g"},
			{Role: config.RoleWorker},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "10.0.0.2", "26.05.7", "")

	require.Len(t, configs, 3)
	api := configs[1]
	assert.Equal(t, "api", api.ShortName)
	assert.Equal(t, config.RoleAPI, api.Role)
	assert.Equal(t, "img:1", api.Image)
	assert.Equal(t, 2, api.CPUs)
	assert.Equal(t, "26.05.7", api.SlurmVersion)
	assert.Equal(t, 1, api.ContainerNumber)
	assert.True(t, api.Managed, "api of a managed cluster")
	assert.False(t, api.SharedState)
	assert.Empty(t, api.StoragePass)
}

func TestNodeRunConfigs_UnmanagedAPI(t *testing.T) {
	inManaged := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController},
			{Role: config.RoleAPI, Managed: new(false)},
			{Role: config.RoleWorker},
		},
	}
	configs := nodeRunConfigs(inManaged, mesh.DefaultRealm, "", "26.05.7", "")
	require.Len(t, configs, 3)
	assert.True(t, configs[0].Managed, "controller")
	assert.Equal(t, "api", configs[1].ShortName)
	assert.False(t, configs[1].Managed, "api with managed: false")
	assert.True(t, configs[2].Managed, "worker")

	inUnmanaged := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Managed: new(false)},
			{Role: config.RoleAPI},
			{Role: config.RoleWorker},
		},
	}
	configs = nodeRunConfigs(inUnmanaged, mesh.DefaultRealm, "", "", "")
	require.Len(t, configs, 3)
	assert.False(t, configs[1].Managed, "bare api node in an unmanaged cluster")
}

func TestNodeRunConfigs_UnmanagedDBInManagedCluster(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController},
			{Role: config.RoleDB, Managed: new(false)},
			{Role: config.RoleSubmitter},
			{Role: config.RoleWorker},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "25.11.10", "")

	require.Len(t, configs, 4)
	assert.True(t, configs[0].Managed, "controller")
	assert.Equal(t, "db", configs[1].ShortName)
	assert.False(t, configs[1].Managed, "db with managed: false")
	assert.True(t, configs[2].Managed, "submitter")
	assert.True(t, configs[3].Managed, "worker")
}

func TestNodeRunConfigs_UnmanagedDB(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Managed: new(false)},
			{Role: config.RoleDB},
			{Role: config.RoleWorker},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 3)
	assert.Equal(t, "db", configs[1].ShortName)
	assert.False(t, configs[1].Managed, "bare db node in an unmanaged cluster")
}

func TestNodeRunConfigs_ComputeDefaultCount(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 2)
	assert.Equal(t, "worker-0", configs[1].ShortName)
}

func TestNodeRunConfigs_UnmanagedCompute(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
			{Role: config.RoleWorker, Count: 2, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g",
				Managed: new(false)},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 4)
	assert.False(t, configs[1].Managed, "worker-0 unmanaged")
	assert.False(t, configs[2].Managed, "worker-1 unmanaged")
	assert.True(t, configs[3].Managed, "worker-2 managed")
}

func TestNodeRunConfigs_UnmanagedController(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Managed: new(false), BackupController: true},
			{Role: config.RoleSubmitter},
			{Role: config.RoleWorker, Count: 2},
			{Role: config.RoleWorker, Managed: new(false)},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 6)
	for _, c := range configs {
		assert.False(t, c.Managed, "%s unmanaged", c.ShortName)
	}
	assert.Equal(t, "controller-backup", configs[1].ShortName)
	assert.True(t, configs[1].SharedState, "backup still shares the state volume")
}

func TestNodeRunConfigs_BackupController(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, BackupController: true, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g",
				CapAdd: []string{"SYS_ADMIN"}, Devices: []string{"/dev/fuse"}},
			{Role: config.RoleWorker, Count: 1, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "172.18.0.2", "25.11.0", "")

	require.Len(t, configs, 3)
	primary, backup := configs[0], configs[1]
	assert.Equal(t, "controller", primary.ShortName)
	assert.Equal(t, 1, primary.ContainerNumber)
	assert.True(t, primary.SharedState)
	assert.Equal(t, "controller-backup", backup.ShortName)
	assert.Equal(t, 2, backup.ContainerNumber)
	assert.Equal(t, config.RoleController, backup.Role)

	// Apart from name and container number the two controllers are
	// identical: resources, volumes, caps, devices, security options.
	backup.ShortName = primary.ShortName
	backup.ContainerNumber = primary.ContainerNumber
	assert.Equal(t, primary, backup)

	assert.Equal(t, "worker-0", configs[2].ShortName)
	assert.False(t, configs[2].SharedState)
}

func TestNodeRunConfigs_CVMFS(t *testing.T) {
	// Every node mounts CVMFS: controllers of a backup pair, submitter and
	// all workers.
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, BackupController: true},
			{Role: config.RoleSubmitter},
			{Role: config.RoleWorker, Count: 2},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", config.StorageHostPath)

	require.Len(t, configs, 5)
	for _, c := range configs {
		assert.Equal(t, config.StorageHostPath, c.CVMFS, c.ShortName)
	}
}

func TestNodeRunConfigs_NoBackupController(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController},
			{Role: config.RoleWorker, Count: 1},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 2)
	assert.Equal(t, "controller", configs[0].ShortName)
	assert.False(t, configs[0].SharedState)
}

func TestNodeRunConfigs_HostPathStorage(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Storage: config.Storage{
			DataStorage: config.DataStorage{
				Type:      config.StorageHostPath,
				HostPath:  "/data/shared",
				MountPath: "/shared",
			},
		},
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 1)
	assert.Equal(t, "/data/shared", configs[0].DataHostPath)
	assert.Equal(t, "/shared", configs[0].DataMountPath)
}

func TestNodeRunConfigs_RelativeHostPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	cfg := &config.Cluster{
		Name:    "dev",
		Storage: config.Storage{DataStorage: config.DataStorage{HostPath: "data"}},
		Nodes:   []config.Node{{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"}},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 1)
	assert.Equal(t, filepath.Join(dir, "data"), configs[0].DataHostPath,
		"absolute, not a named volume called data")
}

func TestAbsDataHostPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	assert.Equal(t, filepath.Join(dir, "data"), absDataHostPath("./data"))
	assert.Equal(t, "/srv/data", absDataHostPath("/srv/data"))

	// Without a working directory the path stays as it is, for Docker to
	// reject.
	gone := filepath.Join(dir, "gone")
	require.NoError(t, os.Mkdir(gone, 0o755))
	t.Chdir(gone)
	require.NoError(t, os.Remove(gone))
	assert.Equal(t, "data", absDataHostPath("data"))
}

func TestDataPathWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	assert.Equal(t, "every node mounts the root directory / read-write as its data; use --data DIR, --data volume or storage.dataStorage to share less",
		DataPathWarning("/"))
	assert.Equal(t, "every node mounts your home directory "+home+" read-write as its data; use --data DIR, --data volume or storage.dataStorage to share less",
		DataPathWarning(home+"/"))
	assert.Empty(t, DataPathWarning(filepath.Join(home, "project")))
	assert.Empty(t, DataPathWarning("/srv"))

	// Without $HOME only / is caught.
	t.Setenv("HOME", "")
	assert.Empty(t, DataPathWarning(home))
}

func TestNodeRunConfigs_VolumeStorage(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 1)
	assert.Empty(t, configs[0].DataHostPath)
	assert.Empty(t, configs[0].DataMountPath)
}

func TestNodeRunConfigs_VolumeStorageCustomMount(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Storage: config.Storage{
			DataStorage: config.DataStorage{
				MountPath: "/shared",
			},
		},
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

	require.Len(t, configs, 1)
	assert.Empty(t, configs[0].DataHostPath, "volume type uses docker volume, not host path")
	assert.Equal(t, "/shared", configs[0].DataMountPath)
}

func TestNodeRunConfigs_StorageTypeDecidesTheMount(t *testing.T) {
	tests := []struct {
		name         string
		ds           config.DataStorage
		wantHostPath string
	}{
		{"volume ignores hostPath", config.DataStorage{Type: config.StorageVolume, HostPath: "/srv/data"}, ""},
		{"hostPath without type", config.DataStorage{HostPath: "/srv/data"}, "/srv/data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Cluster{
				Name:    "dev",
				Storage: config.Storage{DataStorage: tt.ds},
				Nodes: []config.Node{
					{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g"},
				},
			}

			configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "", "", "")

			require.Len(t, configs, 1)
			assert.Equal(t, tt.wantHostPath, configs[0].DataHostPath)
		})
	}
}

func TestNodeRunConfigs_EmptyNodes(t *testing.T) {
	cfg := &config.Cluster{Name: "dev"}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "172.18.0.2", "25.11.0", "")

	assert.Empty(t, configs)
}

// --- Security fields in buildRunArgs ---

func TestBuildRunArgs_CapAdd(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.CapAdd = []string{"SYS_ADMIN", "NET_ADMIN"}
	args := buildRunArgs(cfg)

	caps := testutil.ArgValues(args, "--cap-add")
	assert.Equal(t, []string{"SYS_ADMIN", "NET_ADMIN"}, caps)
}

func TestBuildRunArgs_CapDrop(t *testing.T) {
	// Every node drops MKNOD and NET_RAW but for what capAdd gives it; a
	// drop would take a capability out of ALL.
	for _, tt := range []struct {
		name               string
		capAdd, drop, want []string
	}{
		{"default", nil, nil, []string{"MKNOD", "NET_RAW"}},
		{"another", nil, []string{"SETFCAP"}, []string{"MKNOD", "NET_RAW", "SETFCAP"}},
		{"listed", nil, []string{"MKNOD"}, []string{"NET_RAW", "MKNOD"}},
		{"all", nil, []string{"ALL"}, []string{"ALL"}},
		{"added", []string{"NET_RAW"}, nil, []string{"MKNOD"}},
		{"all added", []string{"ALL"}, nil, nil},
		{"all added but one", []string{"ALL"}, []string{"NET_RAW"}, []string{"NET_RAW"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultRunConfig()
			cfg.CapAdd, cfg.CapDrop = tt.capAdd, tt.drop

			args := buildRunArgs(cfg)

			assert.Equal(t, tt.want, testutil.ArgValues(args, "--cap-drop"))
			assert.Equal(t, tt.capAdd, testutil.ArgValues(args, "--cap-add"))
		})
	}
}

func TestBuildRunArgs_Devices(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.Devices = []string{"/dev/fuse", "/dev/sda:/dev/xvda:rwm"}
	args := buildRunArgs(cfg)

	devs := testutil.ArgValues(args, "--device")
	assert.Equal(t, []string{"/dev/fuse", "/dev/sda:/dev/xvda:rwm"}, devs)
}

func TestBuildRunArgs_SecurityOptExtra(t *testing.T) {
	cfg := defaultRunConfig()
	cfg.SecurityOpt = []string{"apparmor=unconfined"}
	args := buildRunArgs(cfg)

	secOpts := testutil.ArgValues(args, "--security-opt")
	// Should contain both the built-in opts and the extra one
	assert.Contains(t, secOpts, "writable-cgroups=true")
	assert.Contains(t, secOpts, "label=disable")
	assert.Contains(t, secOpts, "apparmor=unconfined")
}

func TestBuildRunArgs_NoSecurityFieldsByDefault(t *testing.T) {
	cfg := defaultRunConfig()
	args := buildRunArgs(cfg)

	// No --cap-add or --device flags, and the dropped capabilities of every node
	caps := testutil.ArgValues(args, "--cap-add")
	assert.Empty(t, caps)

	drops := testutil.ArgValues(args, "--cap-drop")
	assert.Equal(t, []string{"MKNOD", "NET_RAW"}, drops)

	devs := testutil.ArgValues(args, "--device")
	assert.Empty(t, devs)

	// Only the built-in security opts
	secOpts := testutil.ArgValues(args, "--security-opt")
	assert.Equal(t, []string{"writable-cgroups=true", "label=disable"}, secOpts)
}

// --- Security fields in nodeRunConfigs ---

func TestNodeRunConfigs_SecurityFields(t *testing.T) {
	cfg := &config.Cluster{
		Name: "dev",
		Nodes: []config.Node{
			{Role: config.RoleController, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g",
				CapAdd: []string{"SYS_ADMIN"}, Devices: []string{"/dev/fuse"}},
			{Role: config.RoleWorker, Count: 2, Image: "img:1", CPUs: 2, Memory: "2g", TmpSize: "1g",
				CapAdd: []string{"NET_ADMIN"}, CapDrop: []string{"MKNOD"},
				Devices: []string{"/dev/sda"}, SecurityOpt: []string{"apparmor=unconfined"}},
		},
	}

	configs := nodeRunConfigs(cfg, mesh.DefaultRealm, "172.18.0.2", "25.11.0", "")

	require.Len(t, configs, 3)

	// Controller
	assert.Equal(t, []string{"SYS_ADMIN"}, configs[0].CapAdd)
	assert.Equal(t, []string{"/dev/fuse"}, configs[0].Devices)

	// Workers inherit from their node config
	for _, wc := range configs[1:] {
		assert.Equal(t, []string{"NET_ADMIN"}, wc.CapAdd)
		assert.Equal(t, []string{"MKNOD"}, wc.CapDrop)
		assert.Equal(t, []string{"/dev/sda"}, wc.Devices)
		assert.Equal(t, []string{"apparmor=unconfined"}, wc.SecurityOpt)
	}
}
