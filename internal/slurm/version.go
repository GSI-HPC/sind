// SPDX-License-Identifier: LGPL-3.0-or-later

// Package slurm handles Slurm version discovery and configuration generation.
package slurm

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/GSI-HPC/sind/pkg/docker"
)

// DiscoverVersion runs slurmctld -V in an ephemeral container and returns
// the Slurm version string (e.g. "25.11.0"). slurmctld is the container's
// entrypoint, as a custom image may set one that would wrap the command.
func DiscoverVersion(ctx context.Context, dc *docker.Client, image string) (string, error) {
	stdout, err := dc.RunEphemeralWith(ctx, []string{"--entrypoint", "slurmctld"}, image, "-V")
	if err != nil {
		return "", fmt.Errorf("running slurmctld -V: %w", err)
	}
	v, err := parseVersion(stdout)
	if err != nil {
		return "", fmt.Errorf("slurmctld -V: %w", err)
	}
	return v, nil
}

// versionPattern is the form of a Slurm version: three numbers and, for a
// pre-release, a suffix such as "-0rc1". The image prints it and sind keeps
// it in a label and prints it in tables, so nothing else is accepted.
var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

// parseVersion extracts the version from the output of slurmctld -V or
// slurmd -V, whose callers name the daemon in the error.
// Expected format: "slurm 25.11.0\n", or "slurm-wlm 25.11.0\n" from the
// packages of Debian and Ubuntu.
func parseVersion(output string) (string, error) {
	trimmed := strings.TrimSpace(output)
	parts := strings.SplitN(trimmed, " ", 2)
	if len(parts) != 2 || parts[0] != "slurm" && parts[0] != "slurm-wlm" || !versionPattern.MatchString(parts[1]) {
		return "", fmt.Errorf("unexpected output: %q", output)
	}
	return parts[1], nil
}
