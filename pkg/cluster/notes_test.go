// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"testing"

	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/stretchr/testify/assert"
)

func TestHostAccessNotes(t *testing.T) {
	t.Setenv("HOME", "/home/ada")
	hostPath := func(path string) config.Storage {
		return config.Storage{DataStorage: config.DataStorage{Type: config.StorageHostPath, HostPath: path}}
	}
	for _, tt := range []struct {
		name string
		cfg  config.Cluster
		want []string
	}{
		{"default", config.Cluster{}, nil},
		{"directory", config.Cluster{Storage: hostPath("/srv/lab"), Caller: &config.Caller{Name: "ada", UID: 1000, GID: 1000}},
			[]string{"every node mounts /srv/lab read-write. Jobs of ada write there as your user, and root in a node as root"}},
		{"directory of root", config.Cluster{Storage: hostPath("/srv/lab"), Caller: &config.Caller{Name: "root"}},
			[]string{"every node mounts /srv/lab read-write. Jobs write there as root"}},
		{"directory with a warning", config.Cluster{Storage: hostPath("/home/ada")}, nil},
		{"options", config.Cluster{Nodes: []config.Node{
			{Role: config.RoleController, SecurityOpt: []string{"no-new-privileges", "seccomp=unconfined"}},
			{Role: config.RoleWorker, CapAdd: []string{"SYS_ADMIN"}, Devices: []string{"/dev/fuse"}},
			{Role: config.RoleWorker, Count: 2},
			{Role: config.RoleWorker, Count: 3, CapAdd: []string{"SYS_ADMIN", "NET_ADMIN"}},
			{Role: config.RoleSubmitter, SecurityOpt: []string{"no-new-privileges=true"}},
		}}, []string{
			"controller: root in the node can reach more of the host than by default, with securityOpt=[seccomp=unconfined]",
			"worker-0: root in the node can reach more of the host than by default, with capAdd=[SYS_ADMIN] devices=[/dev/fuse]",
			"worker-[3-5]: root in the node can reach more of the host than by default, with capAdd=[SYS_ADMIN,NET_ADMIN]",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.cfg.ApplyDefaults()
			assert.Equal(t, tt.want, HostAccessNotes(&tt.cfg))
		})
	}
}

func TestWorkerAddOptions_HostAccessNotes(t *testing.T) {
	assert.Empty(t, WorkerAddOptions{CapDrop: []string{"SETFCAP"}}.HostAccessNotes())
	assert.Equal(t, []string{"new workers: root in the node can reach more of the host than by default, with devices=[/dev/fuse]"},
		WorkerAddOptions{Devices: []string{"/dev/fuse"}}.HostAccessNotes())
}
