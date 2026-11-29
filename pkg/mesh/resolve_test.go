// SPDX-License-Identifier: LGPL-3.0-or-later

package mesh

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resolveTestManager returns a Manager with both Docker and system executors
// set to mocks. The Docker mock is returned for queuing Docker responses.
func resolveTestManager(sysExec *mock.Executor) (*Manager, *mock.Executor) {
	var dockerMock mock.Executor
	mgr := &Manager{
		Docker: docker.NewClient(&dockerMock),
		Exec:   sysExec,
		Realm:  DefaultRealm,
	}
	return mgr, &dockerMock
}

// --- resolvedActive ---

func TestResolvedActive_True(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)
	mgr := &Manager{Exec: &m}

	assert.True(t, mgr.ResolvedActive(t.Context()))
	require.Len(t, m.Calls, 1)
	assert.Equal(t, "systemctl", m.Calls[0].Name)
	assert.Equal(t, []string{"is-active", "--quiet", "systemd-resolved"}, m.Calls[0].Args)
}

func TestResolvedActive_False(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("inactive"))
	mgr := &Manager{Exec: &m}

	assert.False(t, mgr.ResolvedActive(t.Context()))
}

// --- polkitAuthorized ---

func TestPolkitAuthorized_True(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)
	mgr := &Manager{Exec: &m}

	assert.True(t, mgr.polkitAuthorized(t.Context(), "org.freedesktop.resolve1.set-dns-servers"))
	require.Len(t, m.Calls, 1)
	assert.Equal(t, "pkcheck", m.Calls[0].Name)
	assert.Contains(t, m.Calls[0].Args, "org.freedesktop.resolve1.set-dns-servers")
}

func TestPolkitAuthorized_False(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("not authorized"))
	mgr := &Manager{Exec: &m}

	assert.False(t, mgr.polkitAuthorized(t.Context(), "org.freedesktop.resolve1.set-dns-servers"))
}

// --- dnsPolkitAuthorized ---

func TestDnsPolkitAuthorized_AllPass(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil) // set-dns-servers
	m.AddResult("", "", nil) // set-domains
	m.AddResult("", "", nil) // revert
	mgr := &Manager{Exec: &m}

	assert.True(t, mgr.DNSPolkitAuthorized(t.Context()))
	require.Len(t, m.Calls, 3)
}

func TestDnsPolkitAuthorized_SecondFails(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)                       // set-dns-servers: ok
	m.AddResult("", "", fmt.Errorf("not allowed")) // set-domains: fail
	mgr := &Manager{Exec: &m}

	assert.False(t, mgr.DNSPolkitAuthorized(t.Context()))
	require.Len(t, m.Calls, 2) // short-circuits after second
}

// --- findBridgeInterface ---

func TestFindBridgeInterface(t *testing.T) {
	bridgeName := "br-abcdef012345"
	fakeBridges(t, bridgeName)
	networkID := docker.NetworkID("abcdef012345extra")

	iface, err := findBridgeInterface(networkID)
	require.NoError(t, err)
	assert.Equal(t, bridgeName, iface)

	// An ID of the 12 characters that name the bridge is long enough.
	iface, err = findBridgeInterface(networkID[:12])
	require.NoError(t, err)
	assert.Equal(t, bridgeName, iface)
}

func TestFindBridgeInterface_NotFound(t *testing.T) {
	fakeBridges(t)

	_, err := findBridgeInterface("abcdef012345extra")
	assert.ErrorContains(t, err, "not found")
}

func TestFindBridgeInterface_IDTooShort(t *testing.T) {
	_, err := findBridgeInterface("short")
	assert.ErrorContains(t, err, "too short")
}

// --- configureDNS ---

func TestConfigureDNS(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil) // resolvectl dns
	m.AddResult("", "", nil) // resolvectl domain
	mgr := &Manager{Exec: &m, Realm: DefaultRealm}

	err := mgr.configureDNS(t.Context(), "br-abcdef012345", "172.18.0.2")
	require.NoError(t, err)

	require.Len(t, m.Calls, 2)
	assert.Equal(t, "resolvectl", m.Calls[0].Name)
	assert.Equal(t, []string{"dns", "br-abcdef012345", "172.18.0.2"}, m.Calls[0].Args)
	assert.Equal(t, "resolvectl", m.Calls[1].Name)
	assert.Equal(t, []string{"domain", "br-abcdef012345", "~sind.sind", "default.sind.sind"}, m.Calls[1].Args)
}

func TestConfigureDNS_DnsError(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("permission denied"))
	mgr := &Manager{Exec: &m, Realm: DefaultRealm}

	err := mgr.configureDNS(t.Context(), "br-abc", "172.18.0.2")
	assert.ErrorContains(t, err, "setting DNS server")
}

func TestConfigureDNS_DomainError(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)                       // dns ok
	m.AddResult("", "", fmt.Errorf("link failed")) // domain fails
	mgr := &Manager{Exec: &m, Realm: DefaultRealm}

	err := mgr.configureDNS(t.Context(), "br-abc", "172.18.0.2")
	assert.ErrorContains(t, err, "setting DNS domains")
}

func TestConfigureDNS_CustomRealm(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil) // resolvectl dns
	m.AddResult("", "", nil) // resolvectl domain
	mgr := &Manager{Exec: &m, Realm: "myrealm"}

	err := mgr.configureDNS(t.Context(), "br-abc", "172.18.0.2")
	require.NoError(t, err)
	assert.Equal(t, []string{"domain", "br-abc", "~myrealm.sind", "default.myrealm.sind"}, m.Calls[1].Args)
}

// --- revertDNS ---

func TestRevertDNS(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", nil)
	mgr := &Manager{Exec: &m}

	err := mgr.revertDNS(t.Context(), "br-abcdef012345")
	require.NoError(t, err)

	require.Len(t, m.Calls, 1)
	assert.Equal(t, "resolvectl", m.Calls[0].Name)
	assert.Equal(t, []string{"revert", "br-abcdef012345"}, m.Calls[0].Args)
}

func TestRevertDNS_Error(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "", fmt.Errorf("no such link"))
	mgr := &Manager{Exec: &m}

	err := mgr.revertDNS(t.Context(), "br-gone")
	assert.ErrorContains(t, err, "reverting DNS")
}

// --- configureHostDNS ---

const inspectNetworkJSON = `[{"Name":"sind-mesh","Driver":"bridge","ID":"abcdef012345abcdef012345abcdef012345abcdef012345abcdef012345abcdef01","IPAM":{"Config":[{"Subnet":"172.18.0.0/16","Gateway":"172.18.0.1"}]}}]`

const inspectDNSContainerJSON = `[{"Name":"sind-dns","State":{"Status":"running","Running":true},"NetworkSettings":{"Networks":{"sind-mesh":{"IPAddress":"172.18.0.2"}}}}]`

func TestConfigureHostDNS_Success(t *testing.T) {
	fakeBridges(t, "br-abcdef012345")

	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl is-active
	sys.AddResult("", "", nil) // pkcheck set-dns-servers
	sys.AddResult("", "", nil) // pkcheck set-domains
	sys.AddResult("", "", nil) // pkcheck revert
	sys.AddResult("", "", nil) // resolvectl dns
	sys.AddResult("", "", nil) // resolvectl domain

	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil)      // InspectNetwork
	dockerMock.AddResult(inspectDNSContainerJSON, "", nil) // InspectContainer

	ok, err := mgr.configureHostDNS(t.Context())
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestConfigureHostDNS_ResolvedNotActive(t *testing.T) {
	var sys mock.Executor
	sys.AddResult("", "", fmt.Errorf("inactive")) // systemctl fails
	mgr, _ := resolveTestManager(&sys)

	ok, err := mgr.configureHostDNS(t.Context())
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestConfigureHostDNS_PolkitDenied(t *testing.T) {
	var sys mock.Executor
	sys.AddResult("", "", nil)                          // systemctl ok
	sys.AddResult("", "", fmt.Errorf("not authorized")) // pkcheck fails
	mgr, _ := resolveTestManager(&sys)

	ok, err := mgr.configureHostDNS(t.Context())
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestConfigureHostDNS_InspectNetworkFails(t *testing.T) {
	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl
	sys.AddResult("", "", nil) // pkcheck x3
	sys.AddResult("", "", nil)
	sys.AddResult("", "", nil)
	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult("", "Error\n", fmt.Errorf("not found")) // InspectNetwork fails

	ok, err := mgr.configureHostDNS(t.Context())
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestConfigureHostDNS_BridgeNotFound(t *testing.T) {
	fakeBridges(t)
	// No bridge directory created.

	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl
	sys.AddResult("", "", nil) // pkcheck x3
	sys.AddResult("", "", nil)
	sys.AddResult("", "", nil)
	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil) // InspectNetwork

	ok, err := mgr.configureHostDNS(t.Context())
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestConfigureHostDNS_InspectContainerFails(t *testing.T) {
	fakeBridges(t, "br-abcdef012345")

	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl
	sys.AddResult("", "", nil) // pkcheck x3
	sys.AddResult("", "", nil)
	sys.AddResult("", "", nil)
	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil)                 // InspectNetwork
	dockerMock.AddResult("", "Error\n", fmt.Errorf("container gone")) // InspectContainer

	ok, err := mgr.configureHostDNS(t.Context())
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestConfigureHostDNS_ConfigureDNSFails(t *testing.T) {
	fakeBridges(t, "br-abcdef012345")

	var sys mock.Executor
	sys.AddResult("", "", nil)                  // systemctl
	sys.AddResult("", "", nil)                  // pkcheck x3
	sys.AddResult("", "", nil)                  //
	sys.AddResult("", "", nil)                  //
	sys.AddResult("", "", fmt.Errorf("denied")) // resolvectl dns fails

	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil)
	dockerMock.AddResult(inspectDNSContainerJSON, "", nil)

	ok, err := mgr.configureHostDNS(t.Context())
	assert.Error(t, err)
	assert.False(t, ok)
}

// --- revertHostDNS ---

func TestRevertHostDNS_Success(t *testing.T) {
	fakeBridges(t, "br-abcdef012345")

	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl is-active
	sys.AddResult("", "", nil) // pkcheck revert
	sys.AddResult("", "", nil) // resolvectl revert

	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil) // InspectNetwork

	mgr.revertHostDNS(t.Context())
	require.Len(t, sys.Calls, 3)
	assert.Equal(t, "pkcheck", sys.Calls[1].Name)
	assert.Equal(t, "org.freedesktop.resolve1.revert", sys.Calls[1].Args[1])
	assert.Equal(t, "resolvectl", sys.Calls[2].Name)
	assert.Equal(t, []string{"revert", "br-abcdef012345"}, sys.Calls[2].Args)
}

// Without the polkit authorization, create skipped host DNS, so the delete
// does not revert it: the revert would ask for an admin password.
func TestRevertHostDNS_NotAuthorized(t *testing.T) {
	var sys mock.Executor
	sys.AddResult("", "", nil)                          // systemctl is-active
	sys.AddResult("", "", fmt.Errorf("not authorized")) // pkcheck revert
	mgr, dockerMock := resolveTestManager(&sys)

	mgr.revertHostDNS(t.Context())
	require.Len(t, sys.Calls, 2, "no resolvectl revert")
	assert.Empty(t, dockerMock.Calls)
}

func TestRevertHostDNS_ResolvedNotActive(t *testing.T) {
	var sys mock.Executor
	sys.AddResult("", "", fmt.Errorf("inactive"))
	mgr, _ := resolveTestManager(&sys)

	mgr.revertHostDNS(t.Context()) // no-op
	require.Len(t, sys.Calls, 1)
}

func TestRevertHostDNS_InspectNetworkFails(t *testing.T) {
	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl ok
	sys.AddResult("", "", nil) // pkcheck ok
	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult("", "Error\n", fmt.Errorf("not found"))

	mgr.revertHostDNS(t.Context())
	require.Len(t, sys.Calls, 2, "only the is-active and pkcheck checks")
	assert.Len(t, dockerMock.Calls, 1)
}

func TestRevertHostDNS_BridgeNotFound(t *testing.T) {
	fakeBridges(t)

	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl ok
	sys.AddResult("", "", nil) // pkcheck ok
	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil)

	mgr.revertHostDNS(t.Context())
	require.Len(t, sys.Calls, 2, "only the checks: no resolvectl revert without a bridge")
}

func TestRevertHostDNS_RevertError(t *testing.T) {
	fakeBridges(t, "br-abcdef012345")

	var sys mock.Executor
	sys.AddResult("", "", nil)                         // systemctl ok
	sys.AddResult("", "", nil)                         // pkcheck ok
	sys.AddResult("", "", fmt.Errorf("revert failed")) // resolvectl revert fails

	mgr, dockerMock := resolveTestManager(&sys)
	dockerMock.AddResult(inspectNetworkJSON, "", nil)

	var buf bytes.Buffer
	ctx := sindlog.With(t.Context(), slog.New(slog.NewTextHandler(&buf, nil)))
	mgr.revertHostDNS(ctx)
	require.Len(t, sys.Calls, 3)
	assert.Equal(t, []string{"revert", "br-abcdef012345"}, sys.Calls[2].Args)
	assert.Contains(t, buf.String(), `level=INFO msg="failed to revert host DNS" error=`)
	assert.Contains(t, buf.String(), "revert failed")
}

// fakeBridges points sysClassNet at a new directory with the given bridge
// interfaces.
func fakeBridges(t *testing.T, names ...string) {
	t.Helper()
	dir := t.TempDir()
	old := sysClassNet
	sysClassNet = dir
	t.Cleanup(func() { sysClassNet = old })
	for _, name := range names {
		require.NoError(t, os.Mkdir(filepath.Join(dir, name), 0o755))
	}
}
