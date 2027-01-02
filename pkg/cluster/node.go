// SPDX-License-Identifier: LGPL-3.0-or-later

package cluster

import (
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/GSI-HPC/sind/internal/observability"
	"github.com/GSI-HPC/sind/internal/slurm"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
)

// DefaultDataMountPath is the default mount path for the shared data volume.
const DefaultDataMountPath = "/data"

// runTmpfsSize is the size of every node's /run tmpfs. /run holds systemd's
// runtime state, the daemons' sockets and pid files, and journald's
// volatile journal, which journald keeps to a tenth of the file system;
// without a size it could grow to half the host's memory, all of it
// charged to the node. systemd wants 16M free on /run to reload.
const runTmpfsSize = "64m"

// Label keys used on sind containers.
//
// Docker merges the image's labels into a container's, so a label sind
// leaves out can come from the image. Every node container therefore gets
// each of these labels, with an empty value where there is nothing to
// record, and readers treat an empty or missing label alike, as nodes
// created by earlier sind versions lack some of them.
const (
	LabelRealm        = "sind.realm"
	LabelCluster      = "sind.cluster"
	LabelRole         = "sind.role"
	LabelManaged      = "sind.managed"
	LabelSlurmVersion = "sind.slurm.version"
	// LabelDataHostPath records the host directory the node bind-mounts as
	// its data (storage.dataStorage.hostPath), empty for the cluster's data
	// volume.
	LabelDataHostPath = "sind.data.hostpath"
	// LabelDataMountPath records the data mount point
	// (storage.dataStorage.mountPath, DefaultDataMountPath by default).
	LabelDataMountPath = "sind.data.mountpath"
	// LabelDataUser records the cluster user that is the host's user on a
	// cluster that shares a host directory (config.Cluster.DataUser): sind
	// enter and sind exec run as this user by default. It is empty for
	// none.
	LabelDataUser = "sind.data.user"
	// LabelCVMFS records how the node mounts CVMFS (storage.cvmfs): "volume"
	// for the cvmfs volume plugin, "hostPath" for the Docker host's /cvmfs,
	// empty for none.
	LabelCVMFS = "sind.cvmfs"
	// LabelUsers and LabelGroups record the cluster users and groups
	// (users, groups), as space-separated entries (see linuxUsers.Labels).
	LabelUsers  = "sind.users"
	LabelGroups = "sind.groups"
	// LabelIdentity records the identity mode (identity) of the cluster:
	// local, nssSlurm or clientIds.
	LabelIdentity = "sind.identity"
	// LabelMonitoring records whether the node's cluster is monitored
	// (monitoring): "true" or "false". It is for listings and filters
	// only: an image could carry it too, so what decides is the node's
	// mount of the realm's journal volume (see monitored).
	LabelMonitoring = "sind.monitoring"
)

// identityFromLabels returns the identity mode a node container's
// LabelIdentity records, local without one.
func identityFromLabels(labels docker.Labels) config.IdentityMode {
	return cmp.Or(config.IdentityMode(labels[LabelIdentity]), config.IdentityLocal)
}

// dataMountPath returns where a node container mounts the cluster's data:
// its LabelDataMountPath, or DefaultDataMountPath without one.
func dataMountPath(labels docker.Labels) string {
	return cmp.Or(labels[LabelDataMountPath], DefaultDataMountPath)
}

// composeProject returns the Docker Compose project name for a cluster.
func composeProject(realm, clusterName string) string {
	return realm + "-" + clusterName
}

// nodeLabels returns the standard labels for a node container.
// managed records whether sind manages Slurm on the node (see isManaged).
// containerNumber is the 1-based instance number for compose compatibility.
// The slurm version label is always set, empty when sind does not know the
// version (unmanaged clusters), and so is the data host path label, empty in
// Docker volume mode: the image's labels would otherwise show through on the
// container, and the sind-node image carries a slurm version label.
func nodeLabels(realm, clusterName string, role config.Role, managed bool, slurmVersion, dataHostPath string, containerNumber int) docker.Labels {
	labels := docker.ComposeLabels(composeProject(realm, clusterName), string(role), containerNumber)
	labels[LabelRealm] = realm
	labels[LabelCluster] = clusterName
	labels[LabelRole] = string(role)
	labels[LabelManaged] = strconv.FormatBool(managed)
	labels[LabelSlurmVersion] = slurmVersion
	labels[LabelDataHostPath] = dataHostPath
	return labels
}

// isManaged reports whether a node container's labels mark it as managed by
// sind: its Slurm configuration is sind's and sind runs its Slurm daemon.
// On a controller it tells whether the whole cluster is managed. Containers
// created before sind recorded LabelManaged count as managed.
func isManaged(labels docker.Labels) bool {
	return labels[LabelManaged] != "false"
}

// nodeRunConfig holds the parameters needed to build docker run arguments
// for creating a node container.
type nodeRunConfig struct {
	Realm           string      // realm name (e.g. "sind")
	ClusterName     string      // cluster name
	ShortName       string      // node hostname: "controller", "worker-0"
	Role            config.Role // "controller", "db", "api", "submitter", "worker"
	Image           string      // container image
	CPUs            int         // CPU limit
	Memory          string      // memory limit (e.g. "2g")
	TmpSize         string      // /tmp tmpfs size (e.g. "1g")
	SlurmVersion    string      // slurm version for labels (optional)
	DNSIP           string      // mesh DNS container IP (optional)
	DataHostPath    string      // host path for data volume (empty = use docker volume)
	DataMountPath   string      // mount point for data (default: /data)
	Managed         bool        // sind manages Slurm on the node: its configuration and daemon (see isManaged)
	SharedState     bool        // mount the shared slurmctld state volume (controllers of a backup pair)
	ContainerNumber int         // 1-based compose container instance number
	CapAdd          []string    // extra Linux capabilities (e.g. "SYS_ADMIN")
	CapDrop         []string    // dropped Linux capabilities, besides defaultCapDrop
	Devices         []string    // host devices to expose (e.g. "/dev/fuse")
	SecurityOpt     []string    // extra security options

	// CVMFS is how the node mounts /cvmfs: config.StorageVolume for the
	// plugin volume, config.StorageHostPath for the host's /cvmfs, or empty
	// for none (see detectCVMFS).
	CVMFS config.StorageType

	// MeshNetwork is the realm's mesh network, which the node joins next to
	// its cluster network; createNode sets it from its mesh.Manager.
	MeshNetwork docker.NetworkName

	// Users are the cluster users and groups. The node records them in its
	// labels, and with users it mounts the home volume at HomeMountPath.
	Users linuxUsers
	// AddUsers creates the users and groups on the node (see
	// nodeGetsUsers).
	AddUsers bool

	// Identity is the cluster's identity mode. With clientIds, munge is
	// masked and the node mounts no munge volume.
	Identity config.IdentityMode
	// NSSSlurm switches the node's passwd and group lookups to nss_slurm
	// first: managed workers with identity nssSlurm or clientIds.
	NSSSlurm bool

	// StoragePass is, on a managed db node, the StoragePass the slurmdbd
	// section sets: the password of slurmdbd's MariaDB account, which
	// authenticates with unix_socket without one (see accountingSQL).
	StoragePass string

	// TaskAffinity is set on managed workers of a cluster whose slurm.conf
	// enables task/affinity (see slurm.TaskAffinity): they get
	// taskAffinityCapability.
	TaskAffinity bool

	// Monitoring is set on every node of a monitored cluster: the node
	// mounts its directory of the realm's journal volume at
	// /var/log/journal, where journald writes a persistent journal that
	// the monitoring stack reads, capped by journalCap.
	Monitoring bool
}

// clusterNetworkSpec returns the --network value that attaches a node to its
// cluster network with gateway priority 1 (Docker 28 and later), ahead of
// the mesh network (see buildRunArgs).
func clusterNetworkSpec(realm, clusterName string) string {
	return "name=" + string(NetworkName(realm, clusterName)) + ",gw-priority=1"
}

// defaultCapDrop are the capabilities of Docker's default set that no node
// gets unless capAdd lists them, as neither systemd nor Slurm needs them:
// with MKNOD, root in a node can make a device file in a shared host
// directory, and with NET_RAW it can forge packets to the other containers
// of its networks.
var defaultCapDrop = []string{"MKNOD", "NET_RAW"}

// defaultCapDrops returns what buildRunArgs drops of defaultCapDrop besides
// capDrop: not what capAdd or capDrop list already, and nothing when one of
// them lists ALL. A --cap-drop takes a capability out of a --cap-add ALL.
func defaultCapDrops(capAdd, capDrop []string) []string {
	var drops []string
	for _, c := range defaultCapDrop {
		listed := func(caps []string) bool { return slices.Contains(caps, c) || slices.Contains(caps, "ALL") }
		if !listed(capAdd) && !listed(capDrop) {
			drops = append(drops, c)
		}
	}
	return drops
}

// taskAffinityCapability is the capability managed workers get when the
// cluster's TaskPlugin includes task/affinity: slurmstepd, as root, sets
// each task's CPU affinity after the task has become the job's user, and
// changing the affinity of another user's process needs CAP_SYS_NICE,
// which Docker drops by default. Without it, every job of a user other
// than root fails with task_g_set_affinity.
const taskAffinityCapability = "SYS_NICE"

// getsTaskAffinityCapability reports whether buildRunArgs gives a worker
// taskAffinityCapability: when its cluster's slurm.conf enables
// task/affinity, unless capDrop lists the capability or ALL, as a
// --cap-drop does not undo a --cap-add.
func getsTaskAffinityCapability(taskAffinity bool, capDrop []string) bool {
	return taskAffinity && !slices.Contains(capDrop, taskAffinityCapability) && !slices.Contains(capDrop, "ALL")
}

// addsTaskAffinityCapability reports whether buildRunArgs adds
// taskAffinityCapability to the node of cfg: a worker that
// getsTaskAffinityCapability.
func addsTaskAffinityCapability(cfg nodeRunConfig) bool {
	return cfg.Role == config.RoleWorker && getsTaskAffinityCapability(cfg.TaskAffinity, cfg.CapDrop)
}

// buildRunArgs returns the docker arguments for creating a node container.
// The returned slice does not include "create" or "run -d" — the caller
// passes these args to Client.CreateContainer or Client.RunContainer.
func buildRunArgs(cfg nodeRunConfig) []string {
	var args []string

	// Identity
	args = append(args,
		"--name", string(ContainerName(cfg.Realm, cfg.ClusterName, cfg.ShortName)),
		"--hostname", cfg.ShortName,
	)

	// Network. Docker's embedded DNS answers a name from the first of the
	// container's networks that knows it, ordered by gateway priority and
	// then by network name. The node also joins the realm's mesh, where the
	// nodes of every cluster register their hostnames, so the cluster
	// network gets priority 1 (the mesh keeps 0): controller, db and
	// worker-N then resolve to this cluster's nodes whatever the cluster is
	// called. It also makes the cluster network the default gateway. The
	// cluster network comes first, as the container's network mode. Docker
	// attaches both when the container starts, as it would a network
	// connected between create and start; a second --network on create
	// needs API 1.44 (Engine 25), and sind requires Engine 28.
	args = append(args, "--network", clusterNetworkSpec(cfg.Realm, cfg.ClusterName))
	if cfg.MeshNetwork != "" {
		args = append(args, "--network", string(cfg.MeshNetwork))
	}
	if cfg.DNSIP != "" {
		args = append(args, "--dns", cfg.DNSIP)
	}
	args = append(args, "--dns-search", dnsSearchDomain(cfg.ClusterName, cfg.Realm))

	// Volume mounts
	configMode := "ro"
	if cfg.Role == config.RoleController {
		configMode = "rw"
	}
	args = append(args, "-v", string(VolumeName(cfg.Realm, cfg.ClusterName, VolumeConfig))+":"+slurm.ConfDir+":"+configMode)
	if cfg.Identity != config.IdentityClientIDs {
		args = append(args, "-v", string(VolumeName(cfg.Realm, cfg.ClusterName, VolumeMunge))+":"+slurm.MungeDir+":ro")
	}

	// Data volume, with --mount, which takes a mount point with a colon
	// that -v would split at.
	dataMountPath := cmp.Or(cfg.DataMountPath, DefaultDataMountPath)
	if cfg.DataHostPath != "" {
		args = append(args, "--mount", bindMount(cfg.DataHostPath, dataMountPath))
	} else {
		args = append(args, "--mount", docker.VolumeMount(VolumeName(cfg.Realm, cfg.ClusterName, VolumeData), dataMountPath, "", false, false))
	}

	// Shared slurmctld state for a primary/backup controller pair. An empty
	// named volume is seeded from the image's directory, so it starts out
	// owned by the slurm user.
	if cfg.SharedState {
		args = append(args, "-v", string(VolumeName(cfg.Realm, cfg.ClusterName, VolumeState))+":"+slurm.StateSaveLocation+":rw")
	}

	// Home directories of the cluster users
	if len(cfg.Users.Users) > 0 {
		args = append(args, "-v", string(VolumeName(cfg.Realm, cfg.ClusterName, VolumeHome))+":"+HomeMountPath+":rw")
	}

	// CVMFS, read-only at /cvmfs (storage.cvmfs)
	args = append(args, cvmfsMountArgs(cfg.CVMFS)...)

	// The node's journal directory on the realm's journal volume
	// (monitoring). The subpath exists: Create and WorkerAdd make it first.
	if cfg.Monitoring {
		subpath := observability.JournalSubpath(cfg.ClusterName, cfg.ShortName)
		args = append(args, "--mount", docker.VolumeMount(observability.JournalVolume(cfg.Realm), observability.NodeJournalDir, subpath, false, false))
	}

	// tmpfs mounts: /tmp for user data, /run and /run/lock for systemd
	args = append(args,
		"--tmpfs", "/tmp:rw,nosuid,nodev,size="+cfg.TmpSize,
		"--tmpfs", "/run:exec,mode=755,size="+runTmpfsSize,
		"--tmpfs", "/run/lock",
	)

	// Resource limits. The memory limit covers the node's own daemons and
	// the files in its tmpfs mounts (/tmp, /run, /dev/shm) as well as the
	// jobs. The node gets no swap, so it behaves the same on hosts with and
	// without swap, and a /dev/shm of half its memory, as a real node has,
	// rather than Docker's 64m.
	args = append(args,
		"--cpus", strconv.Itoa(cfg.CPUs),
		"--memory", cfg.Memory,
		"--memory-swap", cfg.Memory,
	)
	if memMB, err := config.MemoryMB(cfg.Memory); err == nil {
		args = append(args, "--shm-size", strconv.Itoa(memMB/2)+"m")
	}

	// Security options for systemd containers
	args = append(args,
		"--cgroupns", "private",
		"--security-opt", "writable-cgroups=true",
		"--security-opt", "label=disable",
	)

	// Workers that bind tasks with task/affinity may set the CPU affinity of
	// other users' processes, unless the node drops the capability: a
	// --cap-drop does not undo a --cap-add.
	if addsTaskAffinityCapability(cfg) {
		args = append(args, "--cap-add", taskAffinityCapability)
	}

	// Extra capabilities and devices (opt-in)
	for _, cap := range cfg.CapAdd {
		args = append(args, "--cap-add", cap)
	}
	for _, cap := range slices.Concat(defaultCapDrops(cfg.CapAdd, cfg.CapDrop), cfg.CapDrop) {
		args = append(args, "--cap-drop", cap)
	}
	for _, dev := range cfg.Devices {
		args = append(args, "--device", dev)
	}
	for _, opt := range cfg.SecurityOpt {
		args = append(args, "--security-opt", opt)
	}

	// Labels, each one set even when empty (see the label keys)
	labels := nodeLabels(cfg.Realm, cfg.ClusterName, cfg.Role, cfg.Managed, cfg.SlurmVersion, cfg.DataHostPath, cfg.ContainerNumber)
	labels[LabelDataMountPath] = dataMountPath
	labels[LabelCVMFS] = string(cfg.CVMFS)
	maps.Copy(labels, cfg.Users.Labels())
	labels[LabelIdentity] = string(cmp.Or(cfg.Identity, config.IdentityLocal))
	labels[LabelMonitoring] = strconv.FormatBool(cfg.Monitoring)
	args = append(args, docker.SortedLabelFlags(labels)...)

	// Entrypoint: delegate the cgroup controllers, then start systemd
	args = append(args, "--entrypoint", "/bin/sh")

	// Image, followed by the entrypoint's arguments
	entrypoint := nodeEntrypoint
	if cfg.Identity == config.IdentityClientIDs {
		entrypoint = maskMunge + entrypoint
	}
	if cfg.Monitoring {
		entrypoint = journalCap + entrypoint
	}
	args = append(args, cfg.Image, "-c", entrypoint)

	return args
}

// bindMount returns the --mount value that bind-mounts the host directory
// source read-write at target. Unlike -v, which has Docker create a missing
// source as an empty root-owned directory, --mount fails on one. Docker
// reads the value as a CSV record, so a field with a comma or a quote is
// quoted.
func bindMount(source, target string) string {
	var b strings.Builder
	w := csv.NewWriter(&b)
	// Writing to a strings.Builder cannot fail.
	_ = w.Write([]string{"type=bind", "source=" + source, "target=" + target})
	w.Flush()
	return strings.TrimSuffix(b.String(), "\n")
}

// maskMunge is the line the node entrypoint starts with under identity
// clientIds: it masks munge.service before systemd starts, as auth/slurm
// replaces munge and the node has no munge key.
const maskMunge = "ln -sf /dev/null /etc/systemd/system/munge.service\n"

// journalCap is the line the node entrypoint starts with on a monitored
// cluster: it caps the node's persistent journal on the shared journal
// volume at 64 MB before journald starts, in a drop-in whose name sorts
// after those images usually ship, so that it wins over a custom image's
// cap or the lack of one (journald's default allows up to 4 GB).
const journalCap = "mkdir -p /etc/systemd/journald.conf.d && " +
	"printf '[Journal]\\nSystemMaxUse=64M\\n' > /etc/systemd/journald.conf.d/zz-sind-monitoring.conf\n"

// nodeEntrypoint is the shell script every node container starts with, as
// PID 1, before it execs systemd. It moves itself into init.scope and enables
// all available controllers in the root cgroup's cgroup.subtree_control.
//
// docker exec places its process in the container's root cgroup unless that
// cgroup has controllers enabled; runc then falls back to init's cgroup. A
// process in the root cgroup makes every later write to its
// cgroup.subtree_control fail with EBUSY (cgroup v2's no internal processes
// rule). Without this script, a docker exec of sind's that lands before
// systemd has enabled controllers keeps systemd from ever doing so, and
// daemons with Delegate=yes get none: slurmd then cannot use the memory or
// cpu controller, which jobacct_gather/cgroup needs. Each controller is
// enabled on its own, as one write of all of them fails as a whole if the
// kernel refuses one. Failures are ignored so the node still boots.
const nodeEntrypoint = `cg=/sys/fs/cgroup
mkdir -p $cg/init.scope && echo $$ > $cg/init.scope/cgroup.procs
for c in $(cat $cg/cgroup.controllers); do echo +$c > $cg/cgroup.subtree_control; done 2>/dev/null
exec /sbin/init`

// createNode creates a node container on its cluster network and the mesh
// network, and starts it. Returns the container ID.
func createNode(ctx context.Context, client *docker.Client, meshMgr *mesh.Manager, cfg nodeRunConfig) (docker.ContainerID, error) {
	cfg.MeshNetwork = meshMgr.NetworkName()
	args := buildRunArgs(cfg)

	id, err := client.CreateContainer(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("creating container %s: %w", cfg.ShortName, err)
	}

	containerName := ContainerName(cfg.Realm, cfg.ClusterName, cfg.ShortName)
	if err := client.StartContainer(ctx, containerName); err != nil {
		return "", fmt.Errorf("starting container %s: %w", cfg.ShortName, err)
	}

	return id, nil
}

// nodeRunConfigs builds nodeRunConfig entries for all nodes in the cluster config.
// Worker nodes are indexed sequentially across all worker groups. In an
// unmanaged cluster every node is unmanaged; otherwise only workers, db and
// api nodes with managed: false are. cvmfs is the backend every node mounts CVMFS
// with (see detectCVMFS), empty for none. The identity mode decides which
// nodes get the cluster users and groups (see nodeGetsUsers) and which
// resolve them with nss_slurm. Managed workers get TaskAffinity when the
// slurm.conf sind generates enables task/affinity. Every node of a monitored
// cluster gets Monitoring.
func nodeRunConfigs(cfg *config.Cluster, realm, dnsIP, slurmVersion string, cvmfs config.StorageType) []nodeRunConfig {
	var configs []nodeRunConfig
	users := newLinuxUsers(cfg)
	hasSubmitter := slices.ContainsFunc(cfg.Nodes, func(n config.Node) bool { return n.Role == config.RoleSubmitter })
	workerIdx := 0
	clusterManaged := cfg.Managed()
	taskAffinity := slurm.TaskAffinity(cfg.Slurm.Main)

	dataHostPath := ""
	if cfg.Storage.DataStorage.UsesHostPath() {
		dataHostPath = absDataHostPath(cfg.Storage.DataStorage.HostPath)
	}
	// runConfig returns the nodeRunConfig of one node of n.
	runConfig := func(n config.Node, shortName string, containerNumber int, managed bool) nodeRunConfig {
		return nodeRunConfig{
			Realm:           realm,
			ClusterName:     cfg.Name,
			ShortName:       shortName,
			Role:            n.Role,
			Image:           n.Image,
			CPUs:            n.CPUs,
			Memory:          n.Memory,
			TmpSize:         n.TmpSize,
			SlurmVersion:    slurmVersion,
			DNSIP:           dnsIP,
			DataHostPath:    dataHostPath,
			DataMountPath:   cfg.Storage.DataStorage.MountPath,
			Managed:         managed,
			ContainerNumber: containerNumber,
			CapAdd:          n.CapAdd,
			CapDrop:         n.CapDrop,
			Devices:         n.Devices,
			SecurityOpt:     n.SecurityOpt,
			CVMFS:           cvmfs,
			Users:           users,
			AddUsers:        nodeGetsUsers(cfg.Identity, n.Role, managed, hasSubmitter),
			Identity:        cfg.Identity.Mode,
			Monitoring:      cfg.Monitoring,
		}
	}

	for _, n := range cfg.Nodes {
		switch n.Role {
		case config.RoleController, config.RoleDB, config.RoleAPI, config.RoleSubmitter:
			nodeManaged := clusterManaged
			if (n.Role == config.RoleDB || n.Role == config.RoleAPI) && n.Managed != nil && !*n.Managed {
				nodeManaged = false
			}
			base := runConfig(n, string(n.Role), 1, nodeManaged)
			if n.Role == config.RoleDB && nodeManaged {
				base.StoragePass, _ = cfg.Slurm.Slurmdbd.Parameter("StoragePass")
			}
			if n.Role != config.RoleController || !n.BackupController {
				configs = append(configs, base)
				continue
			}
			// Primary/backup pair: identical containers sharing the
			// slurmctld state volume.
			base.SharedState = true
			backup := base
			backup.ShortName = ControllerBackupShortName
			backup.ContainerNumber = 2
			configs = append(configs, base, backup)
		case config.RoleWorker:
			isManaged := clusterManaged && (n.Managed == nil || *n.Managed)
			for range max(n.Count, 1) {
				rc := runConfig(n, fmt.Sprintf("worker-%d", workerIdx), workerIdx+1, isManaged)
				rc.NSSSlurm = isManaged && cfg.Identity.UsesNSSSlurm()
				rc.TaskAffinity = isManaged && taskAffinity
				configs = append(configs, rc)
				workerIdx++
			}
		}
	}
	return configs
}

// absDataHostPath returns a data host path (storage.dataStorage.hostPath)
// made absolute against the working directory, as sind create cluster does
// before it validates the config, so that a library caller gets the same
// bind mount: Docker would read a bare relative name such as "data" as a
// named volume. The node labels then record an absolute path for sind create
// worker, which may run in another directory. If the working directory
// cannot be found, the path is left as it is, and Docker rejects it.
func absDataHostPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// DataPathWarning returns a warning when a cluster's data host path is the
// host's root directory or the user's home directory ($HOME), which every
// node then mounts read-write: typically by accident, from sind create
// cluster --data . run there. It returns "" for any other path.
func DataPathWarning(hostPath string) string {
	path := filepath.Clean(hostPath)
	home, homeErr := os.UserHomeDir()
	var what string
	switch {
	case path == "/":
		what = "the root directory /"
	case homeErr == nil && path == filepath.Clean(home):
		what = "your home directory " + path
	default:
		return ""
	}
	return "every node mounts " + what + " read-write as its data; use --data DIR, --data volume or storage.dataStorage to share less"
}

// nodeGetsUsers reports whether a node gets the cluster's Linux users and
// groups under an identity mode:
//
//   - local, and every unmanaged node (sind does not manage its Slurm):
//     yes.
//   - nssSlurm: every node but the workers, which resolve the job's user
//     with nss_slurm. The db node needs them for slurmdbd's own checks
//     (admin levels, coordinators).
//   - clientIds: the login node only, the submitter, or the controllers
//     without one, and the controllers too with controllerUsers. slurmctld
//     and slurmdbd learn the users from their tokens.
func nodeGetsUsers(identity config.Identity, role config.Role, managed, hasSubmitter bool) bool {
	if !managed {
		return true
	}
	switch identity.Mode {
	case config.IdentityNSSSlurm:
		return role != config.RoleWorker
	case config.IdentityClientIDs:
		switch role {
		case config.RoleSubmitter:
			return true
		case config.RoleController:
			return identity.ControllerUsers || !hasSubmitter
		default:
			return false
		}
	default:
		return true
	}
}
