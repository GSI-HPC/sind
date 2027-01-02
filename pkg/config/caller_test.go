// SPDX-License-Identifier: LGPL-3.0-or-later

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCluster_Caller(t *testing.T) {
	ada := Caller{Name: "ada", UID: 1000, GID: 1000}
	own := []User{{Name: "ada", UID: 1000}}
	withDB := func(c *Cluster) {
		c.Nodes = []Node{{Role: RoleController}, {Role: RoleDB}, {Role: RoleWorker}}
	}
	for _, tc := range []struct {
		name   string
		caller Caller
		change func(*Cluster)
		users  []User
		groups []Group
		want   string // DataUser
	}{
		{"private group", ada, nil, own, nil, "ada"},
		{"own primary group", Caller{"ada", 1000, 5000}, nil, []User{{Name: "ada", UID: 1000, Group: "ada"}}, []Group{{"ada", 5000}}, "ada"},
		{"system group", Caller{"ada", 1000, 100}, nil, own, nil, "ada"},
		{"gid taken by a group", Caller{"ada", 1000, 5000}, func(c *Cluster) { c.Groups = []Group{{"hpc", 5000}} }, own, []Group{{"hpc", 5000}}, "ada"},
		{"gid taken by a user", Caller{"ada", 1000, 2000}, func(c *Cluster) { c.Users = []User{{Name: "bob", UID: 2000}} },
			[]User{{Name: "bob", UID: 2000}, {Name: "ada", UID: 1000}}, nil, "ada"},
		{"group with the uid", ada, func(c *Cluster) { c.Groups = []Group{{"hpc", 1000}} }, []User{{Name: "ada", UID: 1000, Group: "hpc"}}, []Group{{"hpc", 1000}}, "ada"},
		{"group of the name", ada, func(c *Cluster) { c.Groups = []Group{{"ada", 3000}} }, []User{{Name: "ada", UID: 1000, Group: "ada"}}, []Group{{"ada", 3000}}, "ada"},

		{"root", Caller{"root", 0, 0}, nil, nil, nil, ""},
		{"system uid", Caller{"ci", 999, 999}, nil, nil, nil, ""},
		{"volume", ada, func(c *Cluster) { c.Storage.DataStorage.Type = StorageVolume }, nil, nil, ""},
		{"data in /home", ada, func(c *Cluster) { c.Storage.DataStorage.MountPath = "/home/ada/src" }, nil, nil, ""},
		{"data at /home", ada, func(c *Cluster) { c.Storage.DataStorage.MountPath = "/home" }, nil, nil, ""},

		{"declared with the uid", ada, func(c *Cluster) { c.Users = []User{{Name: "alice", UID: 1000}} }, []User{{Name: "alice", UID: 1000}}, nil, "alice"},
		{"declared by name", Caller{"ada", 1234, 1234}, func(c *Cluster) { c.Users = []User{{Name: "alice"}, {Name: "ada"}} },
			[]User{{Name: "alice", UID: 1000}, {Name: "ada", UID: 1234}}, nil, "ada"},
		{"declared by name, uid taken by a group", ada, func(c *Cluster) { c.Users, c.Groups = []User{{Name: "ada"}}, []Group{{"hpc", 1000}} },
			[]User{{Name: "ada", UID: 1001}, {Name: "hostuser", UID: 1000, Group: "hpc"}}, []Group{{"hpc", 1000}}, "hostuser"},
		{"declared by name with another uid", ada, func(c *Cluster) { c.Users = []User{{Name: "ada", UID: 2000}} },
			[]User{{Name: "ada", UID: 2000}, {Name: "hostuser", UID: 1000}}, nil, "hostuser"},
		{"others skip the uid", ada, func(c *Cluster) { c.Users = []User{{Name: "alice"}} }, []User{{Name: "alice", UID: 1001}, {Name: "ada", UID: 1000}}, nil, "ada"},

		{"no name", Caller{"", 1000, 1000}, nil, []User{{Name: "hostuser", UID: 1000}}, nil, "hostuser"},
		{"invalid name", Caller{"Ada@example.org", 1000, 1000}, nil, []User{{Name: "hostuser", UID: 1000}}, nil, "hostuser"},
		{"account of the image", Caller{"slurm", 1000, 1000}, nil, []User{{Name: "hostuser", UID: 1000}}, nil, "hostuser"},
		{"no free name", Caller{"slurm", 1000, 1000}, func(c *Cluster) { c.Users = []User{{Name: "hostuser", UID: 2000}} }, []User{{Name: "hostuser", UID: 2000}}, nil, ""},

		{"db without accounts", ada, withDB, own, nil, "ada"},
		{"accounts", ada, func(c *Cluster) { withDB(c); c.Accounts = []Account{{Name: "physics"}} },
			[]User{{Name: "ada", UID: 1000, Accounts: []string{"root"}}}, nil, "ada"},
		{"enforced associations", ada, func(c *Cluster) {
			withDB(c)
			c.Slurm.Main = Section{Content: "AccountingStorageEnforce=associations\n"}
		},
			[]User{{Name: "ada", UID: 1000, Accounts: []string{"root"}}}, nil, "ada"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Cluster{Name: "dev", Caller: &tc.caller, Storage: Storage{DataStorage: DataStorage{HostPath: "/srv"}}}
			if tc.change != nil {
				tc.change(c)
			}
			c.ApplyDefaults()
			require.NoError(t, c.Validate())
			c.ApplyDefaults() // again, as cluster.Create does
			assert.Equal(t, tc.users, c.Users)
			assert.Equal(t, tc.groups, c.Groups)
			assert.Equal(t, tc.want, c.DataUser())
		})
	}

	c := &Cluster{Name: "dev", Storage: Storage{DataStorage: DataStorage{HostPath: "/srv"}}}
	c.ApplyDefaults()
	assert.Empty(t, c.Users, "no caller, no user")
	assert.Empty(t, c.DataUser())
}

// Only the caller's user may be in the account root: a config that says so
// for another user is refused as before.
func TestValidate_RootAccountOfOthers(t *testing.T) {
	c := &Cluster{
		Name:     "dev",
		Caller:   &Caller{Name: "ada", UID: 1000, GID: 1000},
		Storage:  Storage{DataStorage: DataStorage{HostPath: "/srv"}},
		Nodes:    []Node{{Role: RoleController}, {Role: RoleDB}, {Role: RoleWorker}},
		Users:    []User{{Name: "bob", Accounts: []string{"root"}}},
		Accounts: []Account{{Name: "physics"}},
	}
	c.ApplyDefaults()
	require.EqualError(t, c.Validate(), `user "bob": accounts: account "root" is not declared in accounts`)
}
