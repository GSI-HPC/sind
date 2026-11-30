// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/GSI-HPC/sind/internal/observability"
	"github.com/GSI-HPC/sind/internal/probe"
	"github.com/GSI-HPC/sind/internal/slurm"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	sindlog "github.com/GSI-HPC/sind/pkg/log"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"golang.org/x/sync/errgroup"
)

// statusNodeConcurrency bounds the number of concurrent per-node readiness
// probes issued by GetStatus. Each goroutine performs a small number of
// docker exec round-trips, which are I/O-bound on the daemon socket; a
// limit of 8 saturates a typical docker host without fork-storming the CLI.
const statusNodeConcurrency = 8

// ServiceHealth maps the name of a readiness-checked service to its health
// status. The names are the systemd units of the services, such as munge,
// sshd, slurmd, slurmdbd, mariadb, sackd and slurmrestd, and slurmctld.
type ServiceHealth map[string]bool

// NodeHealth holds the health status of a single node.
type NodeHealth struct {
	State    State         `json:"status"`       // the node's state, from its container's (see containerStateToState)
	IP       string        `json:"ip"`           // container IP address
	Services ServiceHealth `json:"services"`     // all readiness-checked services (munge unless identity clientIds, sshd, and on managed nodes the role's slurmctld/slurmd, mariadb and slurmdbd, slurmrestd, or sackd)
	HA       *HAStatus     `json:"ha,omitempty"` // controllers of a primary/backup pair only
	// Slurm is what slurmctld says about a managed worker (see
	// AddSlurmStates); nil for other nodes, and when it is not known.
	Slurm *SlurmNodeState `json:"slurm,omitempty"`
}

// GetNodeHealth checks the health of a single node container, from its
// docker inspect result, which the caller already holds.
// If the container is not running, remaining checks are skipped and
// default to false. The role determines which Slurm service is checked;
// unmanaged nodes (see isManaged) get none. clusterName is used to select
// the cluster network IP.
func GetNodeHealth(ctx context.Context, client *docker.Client, info *docker.ContainerInfo, role config.Role, realm, clusterName string) (*NodeHealth, error) {
	health := nodeHealthFromInfo(ctx, client, info, role, realm, clusterName)
	// sind cannot tell which controller of an unmanaged pair is in control.
	if role == config.RoleController && isManaged(info.Labels) {
		shortName := strings.TrimPrefix(string(info.Name), ContainerPrefix(realm, clusterName))
		var err error
		if health.HA, err = nodeHA(ctx, client, realm, clusterName, shortName, health); err != nil {
			return nil, err
		}
	}
	return health, nil
}

// nodeHealthFromInfo runs readiness probes against a pre-inspected container
// and returns its health. Callers that already hold a *docker.ContainerInfo
// (e.g. from a batched InspectContainers) should use this to avoid re-issuing
// a per-node docker inspect.
func nodeHealthFromInfo(ctx context.Context, client *docker.Client, info *docker.ContainerInfo, role config.Role, realm, clusterName string) *NodeHealth {
	health := &NodeHealth{
		State:    containerStateToState(info.Status),
		IP:       info.IPs[NetworkName(realm, clusterName)],
		Services: make(ServiceHealth),
	}

	services := nodeServices(role, info.Labels)
	// A stopped container or a failed probe leaves snap nil: every
	// service reads unhealthy. One fused readiness exec per node (plus
	// scontrol ping for controllers) instead of serial docker execs.
	var snap map[probe.Service]bool
	if info.Status == docker.StateRunning {
		var err error
		if snap, err = probe.Snapshot(ctx, client, info.Name, services); err != nil {
			sindlog.From(ctx).DebugContext(ctx, "node probe snapshot failed", "container", string(info.Name), "err", err)
		}
	}
	for _, svc := range services {
		health.Services[string(svc)] = snap[svc]
	}
	return health
}

// NetworkHealth holds the health and IPAM details of cluster networking.
type NetworkHealth struct {
	Mesh           bool   `json:"mesh_ok"`         // sind-mesh network exists
	MeshName       string `json:"mesh_name"`       // mesh network name (e.g. "sind-mesh")
	MeshDriver     string `json:"mesh_driver"`     // mesh network driver (e.g. "bridge")
	MeshSubnet     string `json:"mesh_subnet"`     // mesh network subnet
	MeshGateway    string `json:"mesh_gateway"`    // mesh network gateway
	DNS            bool   `json:"dns_ok"`          // sind-dns container running
	DNSName        string `json:"dns_name"`        // DNS container name (e.g. "sind-dns")
	SSH            bool   `json:"ssh_ok"`          // sind-ssh relay container running
	SSHName        string `json:"ssh_name"`        // SSH relay container name (e.g. "sind-ssh")
	Cluster        bool   `json:"cluster_ok"`      // cluster network exists
	ClusterName    string `json:"cluster_name"`    // cluster network name (e.g. "sind-dev-net")
	ClusterDriver  string `json:"cluster_driver"`  // cluster network driver (e.g. "bridge")
	ClusterSubnet  string `json:"cluster_subnet"`  // cluster network subnet
	ClusterGateway string `json:"cluster_gateway"` // cluster network gateway

	// The realm's monitoring stack, when it has one: whether each of its
	// services is ready; nil without a stack (see StackHealth).
	Grafana    *bool `json:"grafana_ok,omitempty"`
	Prometheus *bool `json:"prometheus_ok,omitempty"`
	Loki       *bool `json:"loki_ok,omitempty"`
	Alloy      *bool `json:"alloy_ok,omitempty"`
}

// StackHealth returns whether each service of the realm's monitoring
// stack is ready, keyed by the service's name ("grafana", "prometheus",
// "loki", "alloy"), as the fields Grafana, Prometheus, Loki and Alloy say;
// a service whose field is nil is left out, and so is every one without a
// stack.
func (h *NetworkHealth) StackHealth() map[string]bool {
	ready := make(map[string]bool)
	for _, s := range observability.Services {
		if f := h.stackField(s); f != nil && *f != nil {
			ready[string(s)] = **f
		}
	}
	return ready
}

// stackField returns the readiness field of the stack's service s, nil
// for a service that NetworkHealth has no field of.
func (h *NetworkHealth) stackField(s observability.Service) **bool {
	switch s {
	case observability.ServiceGrafana:
		return &h.Grafana
	case observability.ServicePrometheus:
		return &h.Prometheus
	case observability.ServiceLoki:
		return &h.Loki
	case observability.ServiceAlloy:
		return &h.Alloy
	}
	return nil
}

// GetNetworkHealth checks the health of mesh, DNS, SSH relay, and cluster
// networking, and of the realm's monitoring stack when it has one. The DNS
// and SSH relay containers count as healthy only while they run: after a
// host reboot they exist but are stopped. The stack's services count as
// healthy when they are ready.
func GetNetworkHealth(ctx context.Context, client *docker.Client, realm, clusterName string) (*NetworkHealth, error) {
	names := mesh.RealmNames(realm)
	clusterNet := NetworkName(realm, clusterName)

	health := &NetworkHealth{
		MeshName:    string(names.Network),
		DNSName:     string(names.DNSContainer),
		SSHName:     string(names.SSHContainer),
		ClusterName: string(clusterNet),
	}

	// One inspect per resource: missing → not exists, any other error → propagate.
	if info, err := client.InspectNetwork(ctx, names.Network); err == nil {
		health.Mesh = true
		health.MeshDriver = info.Driver
		health.MeshSubnet = info.Subnet
		health.MeshGateway = info.Gateway
	} else if !docker.IsNotFound(err) {
		return nil, fmt.Errorf("checking mesh network: %w", err)
	}

	if info, err := client.InspectContainer(ctx, names.DNSContainer); err == nil {
		health.DNS = info.Status == docker.StateRunning
	} else if !docker.IsNotFound(err) {
		return nil, fmt.Errorf("checking DNS container: %w", err)
	}

	if info, err := client.InspectContainer(ctx, names.SSHContainer); err == nil {
		health.SSH = info.Status == docker.StateRunning
	} else if !docker.IsNotFound(err) {
		return nil, fmt.Errorf("checking SSH container: %w", err)
	}

	if info, err := client.InspectNetwork(ctx, clusterNet); err == nil {
		health.Cluster = true
		health.ClusterDriver = info.Driver
		health.ClusterSubnet = info.Subnet
		health.ClusterGateway = info.Gateway
	} else if !docker.IsNotFound(err) {
		return nil, fmt.Errorf("checking cluster network: %w", err)
	}

	stack, found, err := observability.NewManager(client, realm).Status(ctx)
	if err != nil {
		return nil, err
	}
	if found {
		for _, st := range stack {
			f := health.stackField(st.Service)
			if f == nil {
				continue
			}
			// Without Grafana to run the readiness checks, a running
			// container counts as healthy.
			ok := st.Ready || !st.Checked && st.State == docker.StateRunning
			*f = &ok
		}
	}

	return health, nil
}

// MountPoint describes a volume or bind mount on cluster containers.
type MountPoint struct {
	Path    string             `json:"path"`              // mount path inside the container (e.g. "/etc/slurm")
	Source  string             `json:"source"`            // volume name or host path
	Subpath string             `json:"subpath,omitempty"` // the volume's directory the nodes mount theirs in, for the journal volume
	Type    config.StorageType `json:"type"`              // "volume" or "hostPath"
	OK      bool               `json:"ok"`                // true if the Docker volume exists (always true for hostPath)
	// Data marks the cluster's data mount, whatever its path
	// (storage.dataStorage.mountPath), for sind ui. The JSON output leaves
	// it out.
	Data bool `json:"-"`
}

// GetMountPoints returns the mount points for a cluster, checking volume
// existence for Docker volumes. containers are the cluster's node
// containers as docker inspect reports them, whose labels, unlike those
// docker ps lists, keep values with commas (see docker.ContainerInfo).
//
// The data mount is what Docker mounts at a node's data mount point (the
// sind.data.mountpath label, or /data): a host-path bind mount or a Docker
// volume, the cluster's data volume when no node has one. The sind.users
// label adds the home volume at /home, and the sind.cvmfs label /cvmfs from
// the cvmfs plugin volume or the host's /cvmfs. With identity clientIds
// (the sind.identity label) there is no munge volume.
func GetMountPoints(ctx context.Context, client *docker.Client, realm, clusterName string, containers []*docker.ContainerInfo) ([]MountPoint, error) {
	// Config is always a Docker volume, and so is munge, which identity
	// clientIds does without.
	mounts := []MountPoint{
		{Path: slurm.ConfDir, Source: string(VolumeName(realm, clusterName, VolumeConfig)), Type: config.StorageVolume},
	}
	if !slices.ContainsFunc(containers, func(c *docker.ContainerInfo) bool {
		return identityFromLabels(c.Labels) == config.IdentityClientIDs
	}) {
		mounts = append(mounts, MountPoint{Path: slurm.MungeDir, Source: string(VolumeName(realm, clusterName, VolumeMunge)), Type: config.StorageVolume})
	}

	data, ok := dataMount(containers)
	if !ok {
		data = MountPoint{Path: DefaultDataMountPath, Source: string(VolumeName(realm, clusterName, VolumeData)), Type: config.StorageVolume}
	}
	data.Data = true
	mounts = append(mounts, data)

	// Primary/backup controller pairs share the slurmctld state volume.
	backup := ContainerName(realm, clusterName, ControllerBackupShortName)
	if slices.ContainsFunc(containers, func(c *docker.ContainerInfo) bool { return c.Name == backup }) {
		mounts = append(mounts, MountPoint{Path: slurm.StateSaveLocation, Source: string(VolumeName(realm, clusterName, VolumeState)), Type: config.StorageVolume})
	}

	// Clusters with users mount the home volume.
	if slices.ContainsFunc(containers, func(c *docker.ContainerInfo) bool { return c.Labels[LabelUsers] != "" }) {
		mounts = append(mounts, MountPoint{Path: HomeMountPath, Source: string(VolumeName(realm, clusterName, VolumeHome)), Type: config.StorageVolume})
	}

	// Check existence of Docker volumes, with one listing for all of them.
	volumes, err := clusterVolumes(ctx, client, realm, clusterName)
	if err != nil {
		return nil, fmt.Errorf("checking volumes: %w", err)
	}
	for i := range mounts {
		if mounts[i].Type != config.StorageVolume {
			continue
		}
		_, mounts[i].OK = volumes[docker.VolumeName(mounts[i].Source)]
	}

	// CVMFS, when the nodes mount it (storage.cvmfs). The plugin volume
	// counts as missing when docker cannot look it up, e.g. while the
	// plugin is disabled, instead of failing the whole status.
	for _, c := range containers {
		backend := config.StorageType(c.Labels[LabelCVMFS])
		if backend == "" {
			continue
		}
		m := MountPoint{Path: CVMFSPath, Source: cvmfsSource(backend), Type: backend, OK: true}
		if backend == config.StorageVolume {
			m.OK, _ = client.VolumeExists(ctx, cvmfsVolume)
		}
		mounts = append(mounts, m)
		break
	}

	// The realm's journal volume, on a monitored cluster: each node
	// mounts its own directory, under the cluster's.
	if journal, ok := journalMount(realm, clusterName, containers); ok {
		var err error
		if journal.OK, err = client.VolumeExists(ctx, docker.VolumeName(journal.Source)); err != nil {
			return nil, fmt.Errorf("checking volumes: %w", err)
		}
		mounts = append(mounts, journal)
	}

	return mounts, nil
}

// journalMount returns the journal mount of a monitored cluster's nodes
// (see monitored), with the cluster's directory of the volume as the
// subpath: docker inspect's top-level Mounts hide a volume's subpath, so
// the node's host configuration tells it.
func journalMount(realm, clusterName string, containers []*docker.ContainerInfo) (MountPoint, bool) {
	journal := observability.JournalVolume(realm)
	for _, c := range containers {
		if !monitored(realm, c) {
			continue
		}
		subpath := clusterName
		for _, m := range c.HostConfig.Mounts {
			if m.Type == docker.MountVolume && m.Source == string(journal) && m.VolumeOptions.Subpath != "" {
				subpath = path.Dir(m.VolumeOptions.Subpath)
			}
		}
		return MountPoint{Path: observability.NodeJournalDir, Source: string(journal), Subpath: subpath, Type: config.StorageVolume}, true
	}
	return MountPoint{}, false
}

// dataMount returns the data mount of the first node that has one: the
// bind mount or volume Docker reports at the node's data mount point. It
// reads the source from the mount itself rather than from the
// sind.data.hostpath label, which nodes of older sind versions may have
// taken from their image.
func dataMount(containers []*docker.ContainerInfo) (MountPoint, bool) {
	for _, c := range containers {
		path := dataMountPath(c.Labels)
		for _, m := range c.Mounts {
			if m.Destination != path {
				continue
			}
			if m.Type == docker.MountBind {
				return MountPoint{Path: path, Source: m.Source, Type: config.StorageHostPath, OK: true}, true
			}
			return MountPoint{Path: path, Source: string(m.Name), Type: config.StorageVolume}, true
		}
	}
	return MountPoint{}, false
}

// NodeStatus combines node identity with health information.
type NodeStatus struct {
	Name    string      `json:"name"`    // DNS-style name: "controller.dev"
	Role    config.Role `json:"role"`    // "controller", "db", "api", "submitter", "worker"
	Managed bool        `json:"managed"` // sind manages Slurm on the node (see isManaged)
	Health  *NodeHealth `json:"health"`  //nolint:revive // nested health is intentional
}

// Status holds the full status of a sind cluster.
type Status struct {
	Realm        string         `json:"realm"`
	Name         string         `json:"name"`
	SlurmVersion string         `json:"slurm_version"`
	State        State          `json:"status"`
	Monitoring   bool           `json:"monitoring"` // the realm's monitoring stack collects the cluster (see monitored)
	Nodes        []*NodeStatus  `json:"nodes"`
	Network      *NetworkHealth `json:"network"`
	Mounts       []MountPoint   `json:"mounts"`
}

// GetStatus returns the full status of a cluster, aggregating node, network,
// and volume health information. A node whose container went away between
// the listing and the inspect, as one being deleted, is left out, unless
// all of them did.
func GetStatus(ctx context.Context, client *docker.Client, realm, clusterName string) (*Status, error) {
	containers, err := clusterNodes(ctx, client, realm, clusterName)
	if err != nil {
		return nil, err
	}

	if err := checkClusterExists(ctx, client, realm, clusterName, containers); err != nil {
		return nil, err
	}

	// Batch a single docker inspect for every container up front so that the
	// per-node probe loop below has status + IP without additional round
	// trips. One docker CLI fork instead of one per node.
	infoByName := make(map[docker.ContainerName]*docker.ContainerInfo, len(containers))
	names := make([]docker.ContainerName, len(containers))
	for i, c := range containers {
		names[i] = c.Name
	}
	infos, err := client.InspectContainers(ctx, names...)
	gone := docker.IsNotFound(err)
	if err != nil && (!gone || len(infos) == 0) {
		return nil, fmt.Errorf("inspecting cluster containers: %w", err)
	}
	for _, info := range infos {
		infoByName[info.Name] = info
	}

	prefix := ContainerPrefix(realm, clusterName)
	present := make([]docker.ContainerListEntry, 0, len(containers))
	for _, c := range containers {
		switch _, ok := infoByName[c.Name]; {
		case ok:
			present = append(present, c)
		case gone:
			sindlog.From(ctx).DebugContext(ctx, "leaving out a node whose container is gone", "container", string(c.Name), "err", err)
		default:
			return nil, fmt.Errorf("checking node %s: inspect returned no entry", strings.TrimPrefix(string(c.Name), prefix))
		}
	}
	containers = present
	nodes := make([]*NodeStatus, len(containers))
	states := make([]docker.ContainerState, len(containers))

	// The network and mount checks need only the container list, so they
	// run next to the node probes instead of after them.
	var (
		checks           sync.WaitGroup
		network          *NetworkHealth
		mounts           []MountPoint
		netErr, mountErr error
	)
	checks.Go(func() { network, netErr = GetNetworkHealth(ctx, client, realm, clusterName) })
	checks.Go(func() { mounts, mountErr = GetMountPoints(ctx, client, realm, clusterName, infos) })

	// Probe nodes in parallel with a bounded worker pool. Each goroutine
	// writes to its own pre-allocated index so no mutex is needed; the
	// final sort restores deterministic output order.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(statusNodeConcurrency)
	for i, c := range containers {
		shortName := strings.TrimPrefix(string(c.Name), prefix)
		role := config.Role(c.Labels[LabelRole])
		info := infoByName[c.Name]
		states[i] = c.State
		g.Go(func() error {
			health := nodeHealthFromInfo(gctx, client, info, role, realm, clusterName)
			nodes[i] = &NodeStatus{
				Name:    shortName + "." + clusterName,
				Role:    role,
				Managed: isManaged(info.Labels),
				Health:  health,
			}
			return nil
		})
	}
	// Goroutines above never return a non-nil error; Wait is purely a
	// synchronisation barrier.
	_ = g.Wait()

	slices.SortFunc(nodes, func(a, b *NodeStatus) int { return strings.Compare(nodeStatusOrder(a), nodeStatusOrder(b)) })

	// sind cannot tell which controller of an unmanaged pair is in control.
	if _, ok := infoByName[ContainerName(realm, clusterName, ControllerBackupShortName)]; ok && clusterManaged(containers, realm, clusterName) {
		setControllerHA(ctx, client, realm, clusterName, nodes)
	}

	checks.Wait()
	if netErr != nil {
		return nil, netErr
	}
	if mountErr != nil {
		return nil, mountErr
	}

	var slurmVersion string
	if len(containers) > 0 {
		slurmVersion = containers[0].Labels[LabelSlurmVersion]
	}

	return &Status{
		Realm:        realm,
		Name:         clusterName,
		SlurmVersion: slurmVersion,
		State:        aggregateState(states),
		Monitoring:   slices.ContainsFunc(infos, func(info *docker.ContainerInfo) bool { return monitored(realm, info) }),
		Nodes:        nodes,
		Network:      network,
		Mounts:       mounts,
	}, nil
}

// nodeStatusOrder returns a sort key for NodeStatus (controller, db, api,
// submitter, worker) with natural ordering of any numeric suffixes in the node name.
// The key uses the short name, so "controller" sorts before
// "controller-backup" ("-" < "." would otherwise put "controller-backup.dev"
// first).
func nodeStatusOrder(n *NodeStatus) string {
	shortName, _, _ := strings.Cut(n.Name, ".")
	return nodeOrder(n.Role, shortName)
}

// nodeServices returns the services checked on a node, from its labels:
// munge, except with identity clientIds, and sshd, plus the role's Slurm
// daemon when sind manages Slurm on the node. A managed db node reports
// mariadb next to slurmdbd, a managed api node slurmrestd, and a managed
// submitter with identity clientIds sackd.
func nodeServices(role config.Role, labels docker.Labels) []probe.Service {
	identity := identityFromLabels(labels)
	var services []probe.Service
	if identity != config.IdentityClientIDs {
		services = append(services, probe.ServiceMunge)
	}
	services = append(services, probe.ServiceSSHD)
	if !isManaged(labels) {
		return services
	}
	if role == config.RoleDB {
		return append(services, probe.ServiceMariadb, probe.ServiceSlurmdbd)
	}
	if svc, ok := nodeSlurmService(nodeRunConfig{Role: role, Identity: identity}); ok {
		services = append(services, svc)
	}
	return services
}

// NodeCounts returns how many of the cluster's nodes are running, stopped
// and paused; every state but running and paused counts as stopped.
func (s *Status) NodeCounts() (running, stopped, paused int) {
	for _, n := range s.Nodes {
		switch n.Health.State {
		case StateRunning:
			running++
		case StatePaused:
			paused++
		default:
			stopped++
		}
	}
	return running, stopped, paused
}
