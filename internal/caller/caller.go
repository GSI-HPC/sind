// SPDX-License-Identifier: LGPL-3.0-or-later

// Package caller tells which account of the host runs sind.
package caller

import (
	"os"
	"os/user"

	"github.com/GSI-HPC/sind/pkg/config"
)

// lookup is user.Current; tests replace it.
var lookup = user.Current

// Current returns the account that runs sind, for config.Cluster.Caller.
// Its name is empty when the host does not tell it, as for an ID without an
// account in a CI container.
func Current() *config.Caller {
	c := &config.Caller{UID: os.Getuid(), GID: os.Getgid()}
	if u, err := lookup(); err == nil {
		c.Name = u.Username
	}
	return c
}
