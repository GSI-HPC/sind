// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"fmt"
	"strings"

	"github.com/GSI-HPC/sind/pkg/config"
)

// HostAccessNotes returns one line for each way in which the nodes of cfg
// reach more of the host than those of a default cluster, after
// ApplyDefaults: the host directory that they share, and the capabilities,
// devices and security options of each entry of nodes. It leaves out a
// directory that DataPathWarning warns of, and what gives no access: the
// read-only /cvmfs, and no-new-privileges.
func HostAccessNotes(cfg *config.Cluster) []string {
	var notes []string
	if ds := cfg.Storage.DataStorage; ds.UsesHostPath() && DataPathWarning(absDataHostPath(ds.HostPath)) == "" {
		who := "Jobs write there as root"
		if user := cfg.DataUser(); user != "" {
			who = "Jobs of " + user + " write there as your user, and root in a node as root"
		}
		notes = append(notes, fmt.Sprintf("every node mounts %s read-write. %s", absDataHostPath(ds.HostPath), who))
	}
	worker := 0
	for _, n := range cfg.Nodes {
		name := string(n.Role)
		if n.Role == config.RoleWorker {
			count := max(n.Count, 1)
			name = fmt.Sprintf("worker-%d", worker)
			if count > 1 {
				name = fmt.Sprintf("worker-[%d-%d]", worker, worker+count-1)
			}
			worker += count
		}
		if note := privilegeNote(name, n.CapAdd, n.Devices, n.SecurityOpt); note != "" {
			notes = append(notes, note)
		}
	}
	return notes
}

// HostAccessNotes returns the line of HostAccessNotes for the capabilities,
// devices and security options that o gives the new workers, and none for
// those that they take from the newest worker.
func (o WorkerAddOptions) HostAccessNotes() []string {
	if note := privilegeNote("new workers", o.CapAdd, o.Devices, o.SecurityOpt); note != "" {
		return []string{note}
	}
	return nil
}

// privilegeNote returns the line of HostAccessNotes for nodes with these
// settings, or "" when they give no access.
func privilegeNote(nodes string, capAdd, devices, securityOpt []string) string {
	var opts []string
	for _, o := range securityOpt {
		if !strings.HasPrefix(o, "no-new-privileges") {
			opts = append(opts, o)
		}
	}
	var parts []string
	for _, p := range []struct {
		name   string
		values []string
	}{{"capAdd", capAdd}, {"devices", devices}, {"securityOpt", opts}} {
		if len(p.values) > 0 {
			parts = append(parts, p.name+"=["+strings.Join(p.values, ",")+"]")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return nodes + ": root in the node can reach more of the host than by default, with " + strings.Join(parts, " ")
}
