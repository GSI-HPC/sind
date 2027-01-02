// SPDX-License-Identifier: LGPL-3.0-or-later

package config

import (
	"path/filepath"
	"slices"
	"strings"
)

// Caller is the account of the host that creates a cluster.
type Caller struct {
	Name     string
	UID, GID int
}

// FallbackCallerName is the name of the caller's cluster user when the
// caller's own name cannot be one: it is no valid user name (CheckUserName),
// or an account of the image or another cluster user has it.
const FallbackCallerName = "hostuser"

// imageAccounts are the users and groups of the sind-node image, which
// useradd and groupadd would refuse to make again.
var imageAccounts = strings.Fields(`
	adm audio bin cdrom clock daemon dbus dialout disk floppy ftp games halt
	input kmem kvm lock lp mail man mem munge mysql nobody operator render
	root sgx shutdown slurm slurmrestd sshd sync sys systemd-journal tape
	tss tty users utempter utmp video wheel`)

// addCaller makes the caller a user of a cluster that shares a host
// directory, with the caller's IDs, so that what this user writes there
// belongs to the caller. It adds nothing when a declared user has the
// caller's uid already, and gives the uid to a declared user of the
// caller's name that has none. A caller whose uid no cluster user may have,
// such as root, gets no user, nor does one on a cluster whose data is
// mounted in /home, where sind makes the home directories.
//
// The user gets the caller's primary group, under the user's own name,
// unless the group is a system group or its gid is taken: then it gets a
// private group, as other users do. On a cluster with Slurm accounts, or
// whose slurm.conf enforces associations, the user is in the account root,
// as Slurm's own user root is, so that its jobs are accepted.
func (c *Cluster) addCaller() {
	mountPath := filepath.Clean(c.Storage.DataStorage.MountPath) + "/"
	if c.Caller == nil || !c.Storage.DataStorage.UsesHostPath() || strings.HasPrefix(mountPath, "/home/") ||
		checkID("", "uid", c.Caller.UID) != nil {
		return
	}
	uid, gid := c.Caller.UID, c.Caller.GID
	if slices.ContainsFunc(c.Users, func(u User) bool { return u.UID == uid }) {
		return
	}
	hasGID := func(id int) bool {
		return slices.ContainsFunc(c.Groups, func(g Group) bool { return g.GID == id })
	}
	for i := range c.Users {
		if u := &c.Users[i]; u.Name == c.Caller.Name && u.UID == 0 && (u.Group != "" || !hasGID(uid)) {
			u.UID = uid
			return
		}
	}

	named := func(name string) bool {
		return slices.ContainsFunc(c.Users, func(u User) bool { return u.Name == name })
	}
	name := c.Caller.Name
	if CheckUserName(name) != nil || slices.Contains(imageAccounts, name) || named(name) {
		name = FallbackCallerName
	}
	if named(name) {
		return
	}
	user := User{Name: name, UID: uid}
	if i := slices.IndexFunc(c.Groups, func(g Group) bool { return g.GID == uid || g.Name == name }); i >= 0 {
		// A private group would clash with this one.
		user.Group = c.Groups[i].Name
	} else if gid != uid && checkID("", "gid", gid) == nil && !hasGID(gid) &&
		!slices.ContainsFunc(c.Users, func(u User) bool { return u.UID == gid }) {
		c.Groups = append(c.Groups, Group{Name: name, GID: gid})
		user.Group = name
	}
	if _, enforces := c.Slurm.Main.Parameter("AccountingStorageEnforce"); c.HasManagedDB() && (enforces || c.UsesAccounts()) {
		user.Accounts = []string{RootAccount}
	}
	c.Users = append(c.Users, user)
}

// DataUser returns the cluster user that is the caller on a cluster that
// shares a host directory, after ApplyDefaults: sind enter and sind exec
// run as this user by default. It is "" when the data is a Docker volume,
// and when the caller has no user (see addCaller).
func (c *Cluster) DataUser() string {
	if c.Caller == nil || !c.Storage.DataStorage.UsesHostPath() {
		return ""
	}
	for _, u := range c.Users {
		if u.UID == c.Caller.UID {
			return u.Name
		}
	}
	return ""
}
