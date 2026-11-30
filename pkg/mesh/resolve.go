// SPDX-License-Identifier: LGPL-3.0-or-later

package mesh

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
)

// sysClassNet is the base path for network interface lookups.
// Overridden in tests to point at a temporary directory.
var sysClassNet = "/sys/class/net"

// ResolvedActive checks if systemd-resolved is running.
func (m *Manager) ResolvedActive(ctx context.Context) bool {
	_, _, err := m.Exec.Run(ctx, "systemctl", "is-active", "--quiet", "systemd-resolved")
	return err == nil
}

// polkitAuthorized checks if the current process can perform the given polkit
// action without interactive authentication.
func (m *Manager) polkitAuthorized(ctx context.Context, action string) bool {
	_, _, err := m.Exec.Run(ctx, "pkcheck",
		"--action-id", action,
		"--process", strconv.Itoa(os.Getpid()),
	)
	return err == nil
}

// DNSPolkitAuthorized checks if the current process can configure per-link DNS
// without interactive authentication.
func (m *Manager) DNSPolkitAuthorized(ctx context.Context) bool {
	for _, action := range []string{
		"org.freedesktop.resolve1.set-dns-servers",
		"org.freedesktop.resolve1.set-domains",
		"org.freedesktop.resolve1.revert",
	} {
		if !m.polkitAuthorized(ctx, action) {
			return false
		}
	}
	return true
}

// bridgeIDPrefixLen is the number of hex characters Docker uses from the
// network ID to form the bridge interface name (br-<prefix>).
const bridgeIDPrefixLen = 12

// findBridgeInterface returns the Linux bridge interface name for a Docker
// network ID. Docker names bridges "br-" + first 12 chars of the network ID.
func findBridgeInterface(networkID docker.NetworkID) (string, error) {
	if len(networkID) < bridgeIDPrefixLen {
		return "", fmt.Errorf("network ID too short: %q", networkID)
	}
	name := "br-" + string(networkID[:bridgeIDPrefixLen])
	if _, err := os.Stat(filepath.Join(sysClassNet, name)); err != nil {
		return "", fmt.Errorf("bridge interface %s not found: %w", name, err)
	}
	return name, nil
}

// configureDNS sets up systemd-resolved to route queries for the realm's DNS
// zone to the mesh DNS container via the mesh bridge interface.
//
// In every realm it sets two domains on the link:
//   - ~<realm>.sind, a routing domain: queries for *.<realm>.sind go to the
//     mesh DNS, and the link does not become a default route
//   - default.<realm>.sind, a search domain: a bare "controller" resolves to
//     the default cluster's controller
func (m *Manager) configureDNS(ctx context.Context, iface, dnsIP string) error {
	if _, _, err := m.Exec.Run(ctx, "resolvectl", "dns", iface, dnsIP); err != nil {
		return fmt.Errorf("setting DNS server on %s: %w", iface, err)
	}

	// ~realm.sind is a routing domain: it routes *.realm.sind queries to the
	// mesh DNS without making this link a default route for all DNS queries.
	// default.realm.sind is a search domain: systemd-resolved appends it to
	// single-label lookups so bare "controller" resolves to the FQDN.
	// Cluster-qualified names (controller.default) need SSH CanonicalizeHostname
	// because systemd-resolved only appends search domains to single-label names.
	domains := []string{"~" + m.Realm + ".sind", "default." + m.Realm + ".sind"}

	args := append([]string{"domain", iface}, domains...)
	if _, _, err := m.Exec.Run(ctx, "resolvectl", args...); err != nil {
		return fmt.Errorf("setting DNS domains on %s: %w", iface, err)
	}
	return nil
}

// revertDNS removes any DNS configuration set on the given interface.
func (m *Manager) revertDNS(ctx context.Context, iface string) error {
	if _, _, err := m.Exec.Run(ctx, "resolvectl", "revert", iface); err != nil {
		return fmt.Errorf("reverting DNS on %s: %w", iface, err)
	}
	return nil
}

// configureHostDNS looks up the mesh network and DNS container, then configures
// systemd-resolved for host-side DNS resolution. Returns true if configured.
// Silently skipped when prerequisites are not met (no systemd-resolved, no
// polkit authorization, no bridge interface).
func (m *Manager) configureHostDNS(ctx context.Context) (bool, error) {
	log := sindlog.From(ctx)
	if !m.ResolvedActive(ctx) || !m.DNSPolkitAuthorized(ctx) {
		log.DebugContext(ctx, "host DNS skipped (prerequisites not met)")
		return false, nil
	}

	netInfo, err := m.Docker.InspectNetwork(ctx, m.NetworkName())
	if err != nil {
		log.DebugContext(ctx, "host DNS skipped (network inspect failed)")
		return false, nil
	}

	iface, err := findBridgeInterface(netInfo.ID)
	if err != nil {
		log.DebugContext(ctx, "host DNS skipped", "error", err)
		return false, nil
	}

	dnsInfo, err := m.Docker.InspectContainer(ctx, m.DNSContainerName())
	if err != nil {
		log.DebugContext(ctx, "host DNS skipped (DNS container inspect failed)")
		return false, nil
	}
	dnsIP := dnsInfo.IPs[m.NetworkName()]

	log.DebugContext(ctx, "configuring host DNS", "iface", iface, "dns", dnsIP)
	if err := m.configureDNS(ctx, iface, dnsIP); err != nil {
		return false, err
	}
	return true, nil
}

// revertHostDNS reverts host DNS configuration for the mesh bridge. Best-effort,
// and skipped without the polkit authorization of the revert, as
// configureHostDNS is: the revert would then ask for an admin password,
// for a link that sind did not configure.
func (m *Manager) revertHostDNS(ctx context.Context) {
	log := sindlog.From(ctx)
	if !m.ResolvedActive(ctx) || !m.polkitAuthorized(ctx, "org.freedesktop.resolve1.revert") {
		return
	}

	netInfo, err := m.Docker.InspectNetwork(ctx, m.NetworkName())
	if err != nil {
		return
	}

	iface, err := findBridgeInterface(netInfo.ID)
	if err != nil {
		return
	}

	log.DebugContext(ctx, "reverting host DNS", "iface", iface)
	if err := m.revertDNS(ctx, iface); err != nil {
		sindlog.From(ctx).InfoContext(ctx, "failed to revert host DNS", "error", err)
	}
}
