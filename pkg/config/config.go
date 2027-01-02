// SPDX-License-Identifier: LGPL-3.0-or-later

// Package config handles parsing and validation of sind cluster configuration.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Defaults holds default settings applied to all nodes unless overridden.
type Defaults struct {
	Image       string   `yaml:"image,omitempty"`
	CPUs        int      `yaml:"cpus,omitempty"`
	Memory      string   `yaml:"memory,omitempty"`
	TmpSize     string   `yaml:"tmpSize,omitempty"`
	CapAdd      []string `yaml:"capAdd,omitempty"`
	CapDrop     []string `yaml:"capDrop,omitempty"`
	Devices     []string `yaml:"devices,omitempty"`
	SecurityOpt []string `yaml:"securityOpt,omitempty"`
}

// Role identifies the function of a node within a cluster.
type Role string

// Valid node roles.
const (
	RoleController Role = "controller"
	RoleDB         Role = "db"
	RoleSubmitter  Role = "submitter"
	RoleWorker     Role = "worker"
	// RoleAPI is the node that runs slurmrestd, Slurm's REST API daemon.
	RoleAPI Role = "api"
)

// Node represents a single node or node group in the cluster configuration.
type Node struct {
	Role             Role     `yaml:"role"`
	Count            int      `yaml:"count,omitempty"`
	Image            string   `yaml:"image,omitempty"`
	CPUs             int      `yaml:"cpus,omitempty"`
	Memory           string   `yaml:"memory,omitempty"`
	TmpSize          string   `yaml:"tmpSize,omitempty"`
	Managed          *bool    `yaml:"managed,omitempty"`
	BackupController bool     `yaml:"backupController,omitempty"`
	CapAdd           []string `yaml:"capAdd,omitempty"`
	CapDrop          []string `yaml:"capDrop,omitempty"`
	Devices          []string `yaml:"devices,omitempty"`
	SecurityOpt      []string `yaml:"securityOpt,omitempty"`
}

// UnmarshalYAML supports three YAML forms:
//   - bare string: "controller"
//   - shorthand map: "worker: 3"  (role: count)
//   - full object: "role: worker\n  count: 3\n  cpus: 4"
//
// Parse has checked the form with checkSyntax, whose errors say more; a
// caller that decodes a Cluster itself gets an error for any other form.
func (n *Node) UnmarshalYAML(v *yaml.Node) error {
	type alias Node // prevents infinite recursion
	switch {
	case v.Kind == yaml.ScalarNode:
		n.Role = Role(v.Value)
	case v.Kind != yaml.MappingNode:
		return fmt.Errorf("line %d: a node is a role, an object or \"ROLE: COUNT\", not %s", v.Line, describe(v))
	case hasKey(v, "role"):
		return v.Decode((*alias)(n))
	default:
		pairs := pairsOf(v)
		if len(pairs) != 2 {
			return fmt.Errorf(`line %d: a node object needs "role: NAME"; the shorthand "NAME: COUNT" takes no other keys`, v.Line)
		}
		n.Role = Role(pairs[0].Value)
		return pairs[1].Decode(&n.Count)
	}
	return nil
}

// StorageType identifies the backing mechanism for data storage.
type StorageType string

// Storage type values.
const (
	StorageVolume   StorageType = "volume"
	StorageHostPath StorageType = "hostPath"
)

// DataStorage configures the shared data volume.
type DataStorage struct {
	Type      StorageType `yaml:"type,omitempty"`
	HostPath  string      `yaml:"hostPath,omitempty"`
	MountPath string      `yaml:"mountPath,omitempty"`
}

// UsesHostPath reports whether the data is a bind mount of HostPath rather
// than the cluster's Docker volume: with type hostPath, or with no type and a
// host path. With type volume, HostPath is ignored.
func (d DataStorage) UsesHostPath() bool {
	return d.Type == StorageHostPath || (d.Type == "" && d.HostPath != "")
}

// validate checks the data storage fields.
func (d DataStorage) validate() error {
	switch d.Type {
	case "", StorageVolume, StorageHostPath:
	default:
		return fmt.Errorf("storage.dataStorage.type must be %q or %q, got %q", StorageVolume, StorageHostPath, d.Type)
	}
	if d.Type == StorageHostPath && d.HostPath == "" {
		return fmt.Errorf("storage.dataStorage.hostPath is required with type %q", StorageHostPath)
	}
	if d.MountPath != "" && !strings.HasPrefix(d.MountPath, "/") {
		return fmt.Errorf("storage.dataStorage.mountPath must be absolute, got %q", d.MountPath)
	}
	// sind enter and sind exec read the mount point back from docker ps,
	// which joins labels with commas.
	if strings.Contains(d.MountPath, ",") {
		return fmt.Errorf("storage.dataStorage.mountPath must not contain a comma, got %q", d.MountPath)
	}
	// The nodes mount the data with --mount, which takes a colon, but
	// Docker mounts nothing at /.
	if d.MountPath != "" && filepath.Clean(d.MountPath) == "/" {
		return fmt.Errorf("storage.dataStorage.mountPath must not be /, got %q", d.MountPath)
	}
	return nil
}

// validateDataMountPath checks that the data storage's mountPath is not a
// path where every node already has a mount, such as /etc/slurm or /tmp:
// Docker refuses a container with two mounts at one path. Nor may a host
// directory be mounted at or below the home of one of the cluster's users:
// sind creates the homes from /etc/skel, which would replace files of that
// directory and change their owner.
func (c *Cluster) validateDataMountPath() error {
	if c.Storage.DataStorage.MountPath == "" {
		return nil
	}
	mountPath := filepath.Clean(c.Storage.DataStorage.MountPath)
	for _, m := range []struct {
		path, what string
		used       bool
	}{
		{"/etc/slurm", "the Slurm configuration", true},
		{"/etc/munge", "the munge key", c.Identity.Mode != IdentityClientIDs},
		{"/tmp", "a tmpfs", true},
		{"/run", "a tmpfs", true},
		{"/run/lock", "a tmpfs", true},
		{"/home", "the users' home directories", len(c.Users) > 0},
		{"/cvmfs", "CVMFS", c.Storage.CVMFS},
		{"/var/spool/slurmctld", "the controllers' shared state", c.HasBackupController()},
		{"/var/log/journal", "their journal", c.Monitoring},
	} {
		if m.used && mountPath == m.path {
			return fmt.Errorf("storage.dataStorage.mountPath %s is where the nodes mount %s", c.Storage.DataStorage.MountPath, m.what)
		}
	}
	if !c.Storage.DataStorage.UsesHostPath() {
		return nil
	}
	for _, u := range c.Users {
		if home := "/home/" + u.Name; mountPath == home || strings.HasPrefix(mountPath, home+"/") {
			return fmt.Errorf("storage.dataStorage.mountPath %s is in the home directory of user %q, which sind creates: it would change the files of the host directory; use another path, or type %q", c.Storage.DataStorage.MountPath, u.Name, StorageVolume)
		}
	}
	return nil
}

// Storage configures cluster storage options.
type Storage struct {
	DataStorage DataStorage `yaml:"dataStorage,omitempty"`
	// CVMFS mounts CVMFS read-only at /cvmfs on every node, from the cvmfs
	// Docker volume plugin or from the Docker host's /cvmfs.
	CVMFS bool `yaml:"cvmfs,omitempty"`
}

// Section represents a Slurm config file section that can be either:
//   - a string (content appended directly to the config file)
//   - a map of fragment name → content (creates a .conf.d/ directory)
//
// Only one of the two forms may be set: sind writes only the fragments of
// a section that has them, and Validate refuses a section with both.
type Section struct {
	Content   string            // string form
	Fragments map[string]string // map form
}

// IsEmpty returns true if the section has no content and no fragments.
func (s Section) IsEmpty() bool {
	return s.Content == "" && len(s.Fragments) == 0
}

// IsMap returns true if the section uses the map/fragments form.
func (s Section) IsMap() bool {
	return len(s.Fragments) > 0
}

// FragmentNames returns the sorted keys from Fragments.
func (s Section) FragmentNames() []string {
	return slices.Sorted(maps.Keys(s.Fragments))
}

// UnmarshalYAML supports two YAML forms, which checkSyntax has checked:
//   - string: "content" → Section{Content: "content"}
//   - map: {"key": "content"} → Section{Fragments: {"key": "content"}}
func (s *Section) UnmarshalYAML(v *yaml.Node) error {
	if v.Kind == yaml.ScalarNode {
		s.Content = v.Value
		return nil
	}
	return v.Decode(&s.Fragments)
}

// MarshalYAML writes the section in the form that UnmarshalYAML reads: the
// map of fragments, or else the string.
func (s Section) MarshalYAML() (any, error) {
	if s.IsMap() {
		fragments := make(map[string]any, len(s.Fragments))
		for name, content := range s.Fragments {
			fragments[name] = yamlText(content)
		}
		return fragments, nil
	}
	return yamlText(s.Content), nil
}

// yamlText returns text as the YAML encoder must get it so that the
// decoder reads it back. The encoder writes text of several lines as a
// block ("|"), and the decoder takes a tab at the start of its first line
// for indentation, which it refuses: such text is written in double
// quotes.
func yamlText(text string) any {
	if strings.HasPrefix(text, "\t") && strings.Contains(text, "\n") {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: text, Style: yaml.DoubleQuotedStyle}
	}
	return text
}

// Slurm configures custom Slurm configuration files.
// Each field maps to a Slurm config file: main → slurm.conf,
// cgroup → cgroup.conf, gres → gres.conf, etc.
type Slurm struct {
	Main      Section `yaml:"main,omitempty"`
	Cgroup    Section `yaml:"cgroup,omitempty"`
	Gres      Section `yaml:"gres,omitempty"`
	Topology  Section `yaml:"topology,omitempty"`
	Plugstack Section `yaml:"plugstack,omitempty"`
	Slurmdbd  Section `yaml:"slurmdbd,omitempty"`
}

// slurmSection is a section of Slurm, with the file sind writes its lines
// to.
type slurmSection struct {
	name, file string
	section    Section
}

// sections returns the sections of s, in order.
func (s *Slurm) sections() []slurmSection {
	return []slurmSection{
		{"main", "slurm.conf", s.Main},
		{"cgroup", "cgroup.conf", s.Cgroup},
		{"gres", "gres.conf", s.Gres},
		{"topology", "topology.conf", s.Topology},
		{"plugstack", "plugstack.conf", s.Plugstack},
		{"slurmdbd", "slurmdbd.conf", s.Slurmdbd},
	}
}

// Cluster represents a sind cluster configuration.
type Cluster struct {
	Kind     string    `yaml:"kind"`
	Name     string    `yaml:"name,omitempty"`
	Realm    string    `yaml:"realm,omitempty"`
	Defaults Defaults  `yaml:"defaults,omitempty"`
	Storage  Storage   `yaml:"storage,omitempty"`
	Slurm    Slurm     `yaml:"slurm,omitempty"`
	Users    []User    `yaml:"users,omitempty"`
	Groups   []Group   `yaml:"groups,omitempty"`
	Accounts []Account `yaml:"accounts,omitempty"`
	Identity Identity  `yaml:"identity,omitempty"`
	Nodes    []Node    `yaml:"nodes,omitempty"`
	// Monitoring collects the cluster's Slurm metrics, container resource
	// use and logs into the realm's monitoring stack. It needs a managed
	// cluster, and is fixed for the cluster's life.
	Monitoring bool `yaml:"monitoring,omitempty"`

	// Pull is a runtime flag (not part of the config file) that forces
	// fresh image pulls when creating containers.
	Pull bool `yaml:"-"`
	// Wait is a runtime setting (not part of the config file): when
	// positive, how long cluster.Create waits for the nodes and Slurm to
	// become ready, counted from when the node containers have started.
	Wait time.Duration `yaml:"-"`
	// Caller is a runtime setting (not part of the config file): the
	// account of the host that creates the cluster, which ApplyDefaults
	// makes a user of a cluster that shares a host directory. Nil adds no
	// user.
	Caller *Caller `yaml:"-"`
}

// Default resource values for cluster nodes.
const (
	DefaultClusterName = "default"
	DefaultCPUs        = 1
	DefaultMemory      = "512m"
	DefaultTmpSize     = "256m"
)

// ApplyDefaults populates missing fields with defaults.
// If no nodes are defined, creates a minimal cluster (1 controller + 1 worker).
// Node-level fields inherit from the Defaults section, which in turn falls back
// to built-in defaults. Users without a uid, then groups without a gid, get
// the lowest free ID from MinUID up. The identity mode defaults to local.
// A cluster that shares a host directory gets a user for Caller.
func (c *Cluster) ApplyDefaults() {
	c.addCaller()
	assignIDs(c.Users, c.Groups)
	if c.Identity.Mode == "" {
		c.Identity.Mode = IdentityLocal
	}

	if len(c.Nodes) == 0 {
		c.Nodes = []Node{
			{Role: RoleController},
			{Role: RoleWorker},
		}
	}

	// Each node field falls back to defaults, then to the built-in default.
	d := c.Defaults
	for i := range c.Nodes {
		n := &c.Nodes[i]
		n.Image = cmp.Or(n.Image, d.Image, DefaultNodeImage())
		n.CPUs = cmp.Or(n.CPUs, d.CPUs, DefaultCPUs)
		n.Memory = cmp.Or(n.Memory, d.Memory, DefaultMemory)
		n.TmpSize = cmp.Or(n.TmpSize, d.TmpSize, DefaultTmpSize)
		// Security fields: per-node values merge with (not replace) defaults
		n.CapAdd = mergeStringSlices(d.CapAdd, n.CapAdd)
		n.CapDrop = mergeStringSlices(d.CapDrop, n.CapDrop)
		n.Devices = mergeStringSlices(d.Devices, n.Devices)
		n.SecurityOpt = mergeStringSlices(d.SecurityOpt, n.SecurityOpt)
	}
}

// mergeStringSlices merges two string slices, deduplicating entries.
// Returns nil if both inputs are empty.
func mergeStringSlices(base, overlay []string) []string {
	var result []string
	for _, s := range slices.Concat(base, overlay) {
		if !slices.Contains(result, s) {
			result = append(result, s)
		}
	}
	return result
}

// Validate checks that the cluster configuration satisfies all constraints.
// It should be called after ApplyDefaults. It returns the first error of
// ValidateAll.
func (c *Cluster) Validate() error {
	if errs := c.ValidateAll(); len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// ValidateAll checks the cluster configuration as Validate does, and
// returns every error it finds, in the order of the checks, so that an
// editor can show them all at once. It should be called after
// ApplyDefaults.
func (c *Cluster) ValidateAll() []error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	add(CheckName("cluster", c.Name))
	if c.HasManagedDB() && len(c.Name) > MaxAccountingClusterName {
		add(fmt.Errorf("cluster name %q has %d characters: with a managed db node it may have at most %d, as slurmdbd builds its table names from it", c.Name, len(c.Name), MaxAccountingClusterName))
	}
	if c.Realm != "" {
		add(CheckName("realm", c.Realm))
	}

	roles := make(map[Role]int)
	for _, n := range c.Nodes {
		switch n.Role {
		case RoleController, RoleDB, RoleAPI, RoleSubmitter, RoleWorker:
			roles[n.Role]++
		default:
			add(fmt.Errorf("invalid role %q, must be one of: controller, db, api, submitter, worker", n.Role))
			continue
		}

		if n.Count < 0 {
			add(fmt.Errorf("count must not be negative, got %d", n.Count))
		}
		if n.Count > 0 && n.Role != RoleWorker {
			add(fmt.Errorf("count is only valid for worker nodes, not %q", n.Role))
		}
		if n.Managed != nil && n.Role == RoleSubmitter {
			add(fmt.Errorf("managed is only valid for controller, db, api and worker nodes, not %q", n.Role))
		}
		if n.BackupController && n.Role != RoleController {
			add(fmt.Errorf("backupController is only valid for controller nodes, not %q", n.Role))
		}
	}

	if roles[RoleController] != 1 {
		add(fmt.Errorf("exactly one controller required, got %d", roles[RoleController]))
	}
	if roles[RoleDB] > 1 {
		add(fmt.Errorf("at most one db node allowed, got %d", roles[RoleDB]))
	}
	if roles[RoleAPI] > 1 {
		add(fmt.Errorf("at most one api node allowed, got %d", roles[RoleAPI]))
	}
	if roles[RoleSubmitter] > 1 {
		add(fmt.Errorf("at most one submitter allowed, got %d", roles[RoleSubmitter]))
	}
	if roles[RoleWorker] < 1 {
		add(fmt.Errorf("at least one worker node required, got %d", roles[RoleWorker]))
	}

	for _, err := range c.imageErrors() {
		add(err)
	}
	add(c.validateResources())
	add(c.Storage.DataStorage.validate())
	add(c.validateDataMountPath())
	add(validateUsers(c.Users, c.Groups))
	add(c.validateAccounts())
	for _, err := range c.qosErrors() {
		add(err)
	}
	add(c.Identity.validate(c.Managed(), c.Slurm.Main))
	add(c.validateAPI())
	add(c.validateSlurmdbd())
	add(c.validateMonitoring())

	// The node lists hold the entries of defaults too (ApplyDefaults), so
	// a wrong entry there would give the same error for each node group:
	// each error is reported once, as imageErrors does.
	var listErrs []string
	for _, n := range c.Nodes {
		for _, err := range []error{
			CheckCapabilities("capAdd", n.CapAdd), CheckCapabilities("capDrop", n.CapDrop),
			CheckDevices("devices", n.Devices), CheckSecurityOpts("securityOpt", n.SecurityOpt),
		} {
			if err != nil && !slices.Contains(listErrs, err.Error()) {
				listErrs = append(listErrs, err.Error())
				add(err)
			}
		}
	}

	sections := c.Slurm.sections()

	if !c.Managed() {
		for _, n := range c.Nodes {
			if n.Role != RoleController && n.Managed != nil && *n.Managed {
				add(fmt.Errorf("%s managed: true requires a managed controller", n.Role))
			}
		}
		for _, s := range sections {
			if !s.section.IsEmpty() {
				add(fmt.Errorf("slurm %s requires a managed controller: sind writes no Slurm configuration for an unmanaged cluster", s.name))
			}
		}
		if c.Monitoring {
			add(fmt.Errorf("monitoring requires a managed controller: sind writes no Slurm configuration for an unmanaged cluster"))
		}
	}

	if !c.HasManagedDB() && !c.Slurm.Slurmdbd.IsEmpty() {
		add(fmt.Errorf("slurm slurmdbd requires a managed db node: sind writes no slurmdbd.conf for an unmanaged one"))
	}

	if c.HasBackupController() {
		for _, key := range backupControllerManagedKeys {
			if c.Slurm.Main.SetsParameter(key) {
				add(fmt.Errorf("slurm main must not set %s when backupController is enabled: sind generates the controller configuration", key))
			}
		}
	}

	for _, s := range sections {
		add(validateSection(s.name, s.section))
	}

	return errs
}

// backupControllerManagedKeys are slurm.conf parameters sind generates for a
// primary/backup controller pair; user overrides would break the pair.
// ControlMachine, BackupController and BackupAddr are the deprecated
// spellings of SlurmctldHost.
var backupControllerManagedKeys = []string{
	"SlurmctldHost", "ControlMachine", "BackupController", "BackupAddr", "StateSaveLocation",
}

// HasManagedDB reports whether the cluster has a db node whose accounting
// services sind manages: one without managed: false, in a managed cluster.
// Only then does sind configure accounting (slurmdbd.conf and the accounting
// parameters in slurm.conf).
func (c *Cluster) HasManagedDB() bool {
	return c.hasManaged(RoleDB)
}

// HasManagedAPI reports whether the cluster has an api node on which sind
// runs slurmrestd: one without managed: false, in a managed cluster. Only
// then does sind set up JWT authentication (jwt_hs256.key and the AuthAlt
// parameters in slurm.conf and slurmdbd.conf).
func (c *Cluster) HasManagedAPI() bool {
	return c.hasManaged(RoleAPI)
}

// hasManaged reports whether the cluster has a node of a role that is
// managed: one without managed: false, in a managed cluster. It is meant
// for the roles of at most one node.
func (c *Cluster) hasManaged(role Role) bool {
	if !c.Managed() {
		return false
	}
	for _, n := range c.Nodes {
		if n.Role == role {
			return n.Managed == nil || *n.Managed
		}
	}
	return false
}

// HasBackupController reports whether the controller node spec enables the
// backup controller.
func (c *Cluster) HasBackupController() bool {
	for _, n := range c.Nodes {
		if n.Role == RoleController && n.BackupController {
			return true
		}
	}
	return false
}

// Managed reports whether sind manages the cluster's Slurm configuration and
// daemons. managed: false on the controller node spec makes the whole
// cluster unmanaged: sind writes no Slurm configuration and starts no Slurm
// daemons on any node.
func (c *Cluster) Managed() bool {
	for _, n := range c.Nodes {
		if n.Role == RoleController && n.Managed != nil {
			return *n.Managed
		}
	}
	return true
}

// fragmentNamePattern is the names a fragment may have. sind includes a
// fragment by a line "include <section>.conf.d/<name>.conf", which Slurm,
// and ReadSlurmConf, read up to the first blank, cut at a "#" and in which
// they put the cluster name for "%c"; plugstack.conf includes its
// fragments by a glob, which skips a name that begins with a dot.
var fragmentNamePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// validateSection checks that a Slurm config section is valid.
func validateSection(sectionName string, s Section) error {
	if s.Content != "" && s.IsMap() {
		return fmt.Errorf("slurm %s has both content and fragments: a section is a string or a map of fragments", sectionName)
	}
	for _, name := range s.FragmentNames() {
		content := s.Fragments[name]
		if name == "" {
			return fmt.Errorf("slurm %s fragment name must not be empty", sectionName)
		}
		if !fragmentNamePattern.MatchString(name) {
			return fmt.Errorf("slurm %s fragment name %q may hold only ASCII letters, digits, '_', '.' and '-', and must not begin with '.' or '-'", sectionName, name)
		}
		if content == "" {
			return fmt.Errorf("slurm %s fragment %q must not be empty", sectionName, name)
		}
	}
	return nil
}

// Parse parses a YAML cluster configuration and returns a Cluster. An
// error does not name the configuration's source, which the caller knows.
func Parse(data []byte) (*Cluster, error) {
	doc, err := checkSyntax(data)
	if err != nil {
		return nil, err
	}

	var cfg Cluster
	if err := doc.Decode(&cfg); err != nil {
		return nil, errors.New(strings.TrimPrefix(err.Error(), "yaml: "))
	}

	if cfg.Kind == "" {
		return nil, fmt.Errorf(`kind is required: add "kind: Cluster"`)
	}
	if cfg.Kind != "Cluster" {
		return nil, fmt.Errorf(`kind must be "Cluster", got %q`, cfg.Kind)
	}

	if cfg.Name == "" {
		cfg.Name = DefaultClusterName
	}

	return &cfg, nil
}
