// SPDX-License-Identifier: LGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/GSI-HPC/go-clikit/cobratree"
	"github.com/GSI-HPC/go-clikit/progress"
	"github.com/GSI-HPC/go-clikit/termtext"
	"github.com/GSI-HPC/sind/internal/caller"
	"github.com/GSI-HPC/sind/internal/envvar"
	"github.com/GSI-HPC/sind/pkg/cluster"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/spf13/cobra"
)

// currentCaller is caller.Current; tests replace it.
var currentCaller = caller.Current

// defaultWait is the --wait default of create cluster and create worker.
const defaultWait = 5 * time.Minute

// addWaitFlag adds --wait to a create command. The flag's own default is 0,
// which its help does not show: the default is SIND_WAIT, else defaultWait
// (waitFlag).
func addWaitFlag(cmd *cobra.Command) {
	cmd.Flags().Duration("wait", 0,
		"how long to wait for the nodes and Slurm to become ready, counted from when the node containers have started (0: no limit) "+
			"(default: "+envvar.Wait+", else "+defaultWait.String()+")")
}

// waitFlag returns the wait limit of a create command: --wait, else
// SIND_WAIT, else defaultWait (see waitSetting).
func waitFlag(cmd *cobra.Command) (time.Duration, error) {
	wait, ok, err := waitSetting(cmd)
	if err != nil || ok {
		return wait, err
	}
	return defaultWait, nil
}

// waitSetting returns the wait limit of a command with --wait, --wait,
// else SIND_WAIT, and whether either sets one. A negative --wait is a
// usage error; a SIND_WAIT that is no duration, or a negative one, is an
// error that names the variable.
func waitSetting(cmd *cobra.Command) (time.Duration, bool, error) {
	if cmd.Flags().Changed("wait") {
		wait, _ := cmd.Flags().GetDuration("wait")
		if wait < 0 {
			return 0, false, cobratree.Usagef("--wait must not be negative, got %s", wait)
		}
		return wait, true, nil
	}
	env, ok := envvar.Lookup(envvar.Wait)
	if !ok {
		return 0, false, nil
	}
	wait, err := parseWaitEnv(env)
	if err != nil {
		return 0, false, err
	}
	return wait, true, nil
}

// parseWaitEnv reads a value of SIND_WAIT: a duration that is not
// negative. Its errors name the variable.
func parseWaitEnv(value string) (time.Duration, error) {
	wait, err := time.ParseDuration(value)
	switch {
	case err != nil:
		return 0, invalidEnvValue(envvar.Wait, value, "a duration with a unit, such as 90s, 5m or 1h30m")
	case wait < 0:
		return 0, fmt.Errorf("%s must not be negative, got %s", envvar.Wait, value)
	}
	return wait, nil
}

// addPullFlag adds --pull to a create command, with usage, which it ends
// with the default: SIND_PULL, else false (pullFlag).
func addPullFlag(cmd *cobra.Command, usage string) {
	cmd.Flags().Bool("pull", false, usage+" (default: "+envvar.Pull+", else false)")
}

// pullFlag returns whether a create command pulls its images: --pull, else
// SIND_PULL, else not. A SIND_PULL that is no boolean, as strconv.ParseBool
// reads one, is an error that names the variable.
func pullFlag(cmd *cobra.Command) (bool, error) {
	if cmd.Flags().Changed("pull") {
		pull, _ := cmd.Flags().GetBool("pull")
		return pull, nil
	}
	env, ok := envvar.Lookup(envvar.Pull)
	if !ok {
		return false, nil
	}
	return parsePullEnv(env)
}

// parsePullEnv reads a value of SIND_PULL: a boolean, as strconv.ParseBool
// reads one. Its error names the variable.
func parsePullEnv(value string) (bool, error) {
	pull, err := strconv.ParseBool(value)
	if err != nil {
		return false, invalidEnvValue(envvar.Pull, value, "true or false")
	}
	return pull, nil
}

func newCreateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a resource",
	}

	cmd.AddCommand(newCreateClusterCommand())
	cmd.AddCommand(newCreateWorkerCommand())

	return cmd
}

func newCreateClusterCommand() *cobra.Command {
	var configFile string

	cmd := &cobra.Command{
		Use:   "cluster [NAME]",
		Short: "Create a Slurm cluster",
		Long: "Create a Slurm cluster.\n\nNAME defaults to " + envvar.Cluster + ", else the name in the configuration, else \"" +
			config.DefaultClusterName + "\".",
		Args: optionalCluster,
		// The name is new: the existing ones would conflict.
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: withProgressOn(createClusterTarget(&configFile), func(cmd *cobra.Command, args []string) error {
			var name string
			if len(args) > 0 {
				name = args[0]
			}
			return runCreateCluster(cmd, name, configFile)
		}),
	}

	cmd.Flags().StringVar(&configFile, "config", "", `path to cluster configuration file, or "-" for stdin`)
	cmd.Flags().String("data", "", `host directory to mount read-write as /data on every node, or "volume" for a Docker volume (default: `+envvar.Data+`, else volume)`)
	addPullFlag(cmd, "pull images before creating containers")
	cmd.Flags().Bool("monitoring", false, "collect the cluster's metrics and logs in the realm's monitoring stack (adds to the config's monitoring)")
	addWaitFlag(cmd)

	return cmd
}

// createClusterTarget returns the target of create cluster, whose
// configuration is read from *configFile: the cluster that NAME names, else
// the one SIND_CLUSTER names, else the one the configuration file names,
// else the default one when the configuration is the default one. A
// configuration from stdin, or from a path that is no regular file, such
// as a pipe of the shell's <(...), is read only once, as the command runs,
// which names the cluster then.
func createClusterTarget(configFile *string) commandTarget {
	return func(cmd *cobra.Command, args []string) string {
		if _, ok := envvar.Lookup(envvar.Cluster); ok || len(args) > 0 {
			return clusterTarget(cmd, args)
		}
		switch *configFile {
		case configStdin:
			return ""
		case "":
			if stdinHasData(cmd.InOrStdin()) {
				return ""
			}
			return config.DefaultClusterName
		}
		if fi, err := os.Stat(*configFile); err != nil || !fi.Mode().IsRegular() {
			return "" // the command fails on it, or reads it once
		}
		data, err := os.ReadFile(*configFile)
		if err != nil {
			return "" // the command fails on it
		}
		cfg, err := config.Parse(data)
		if err != nil {
			return ""
		}
		return cfg.Name
	}
}

func runCreateCluster(cmd *cobra.Command, name, configFile string) error {
	wait, err := waitFlag(cmd)
	if err != nil {
		return err
	}
	pull, err := pullFlag(cmd)
	if err != nil {
		return err
	}
	if err := checkNotEmpty(cmd, "config"); err != nil {
		return err
	}

	// --config - may read what the user types at the terminal; the
	// progress display is off it meanwhile.
	resume := func() {}
	if configFile == configStdin {
		resume = progress.Suspend(cmd.Context())
	}
	cfg, source, err := loadConfig(cmd.Context(), cmd.InOrStdin(), cmd.ErrOrStderr(), configFile)
	resume()
	if err != nil {
		return err
	}

	if name == "" {
		if name, err = envvar.ResolveCluster(cfg.Name); err != nil {
			return err
		}
	}
	cfg.Name = name

	data, err := dataFlag(cmd)
	if err != nil {
		return err
	}
	if err := applyDataStorage(cfg, data); err != nil {
		return err
	}
	if ds := cfg.Storage.DataStorage; ds.UsesHostPath() {
		if w := cluster.DataPathWarning(ds.HostPath); w != "" {
			cmd.PrintErrln("Warning:", termtext.EscapeLines(w))
		}
	}

	cfg.Pull = pull
	cfg.Wait = wait
	cfg.Caller = currentCaller()
	// --monitoring=false leaves a config's monitoring: true alone.
	if monitoring, _ := cmd.Flags().GetBool("monitoring"); monitoring {
		cfg.Monitoring = true
	}

	cfg.ApplyDefaults()
	nameTarget(cmd.Context(), cfg.Name)
	if err := cfg.Validate(); err != nil {
		if source != "" {
			return fmt.Errorf("config %s: %w", source, err)
		}
		return err
	}
	for _, w := range cfg.Warnings() {
		cmd.PrintErrln("Warning:", termtext.EscapeLines(w))
	}
	if err := refuseHostAccess(clusterOpenings(cfg)); err != nil {
		return err
	}
	printNotes(cmd, cluster.HostAccessNotes(cfg))

	ctx := cmd.Context()
	client := clientFrom(ctx)
	realm, err := resolveRealm(cmd, cfg.Realm)
	if err != nil {
		return err
	}
	// The cluster goes to the resolved realm; cluster.Create refuses a
	// config realm that differs from its mesh manager's.
	cfg.Realm = realm

	// Refuse a daemon that cannot start the nodes before anything is pulled.
	if err := cluster.CheckDaemon(ctx, client); err != nil {
		return err
	}

	unlock, err := acquireRealmLock(ctx, realm, "")
	if err != nil {
		return err
	}
	defer unlock()

	meshMgr := meshMgrFrom(ctx, client, realm)
	meshMgr.Pull = pull
	if err := cluster.CreateInRealm(ctx, client, meshMgr, cfg, cluster.CreateOptions{}); err != nil {
		return err
	}

	updateSSHExport(cmd, client, meshMgr)
	return nil
}

// printNotes writes what a command tells the user that is no problem to
// stderr, one line each.
func printNotes(cmd *cobra.Command, notes []string) {
	for _, n := range notes {
		cmd.PrintErrln("Note:", termtext.EscapeLines(n))
	}
}

// dataVolume is the value of --data and SIND_DATA that asks for a Docker
// volume, and their default: without a choice, no node writes to the host.
const dataVolume = "volume"

// dataFlag returns where the cluster's data comes from: --data, else
// SIND_DATA, else dataVolume. An empty --data is a usage error:
// filepath.Abs("") is the working directory, so an unset variable in
// --data "$DATA" would mount that read-write into every node.
func dataFlag(cmd *cobra.Command) (string, error) {
	if cmd.Flags().Changed("data") {
		data, _ := cmd.Flags().GetString("data")
		if data == "" {
			return "", cobratree.Usagef(`--data must not be empty: give a host directory or "volume"`)
		}
		return data, nil
	}
	if env, ok := envvar.Lookup(envvar.Data); ok {
		return env, nil
	}
	return dataVolume, nil
}

// applyDataStorage settles where the cluster's data comes from: the config's
// dataStorage or, when that sets neither type nor hostPath, data (dataFlag).
// A relative hostPath from the config is taken relative to the working
// directory and made absolute, because sind create worker reuses it from a
// container label, possibly run from another directory.
func applyDataStorage(cfg *config.Cluster, data string) error {
	ds := &cfg.Storage.DataStorage
	if ds.Type == "" && ds.HostPath == "" {
		return applyDataFlag(cfg, data)
	}
	if ds.HostPath == "" {
		return nil
	}
	abs, err := filepath.Abs(ds.HostPath)
	if err != nil {
		return fmt.Errorf("resolving data path %q: %w", ds.HostPath, err)
	}
	ds.HostPath = abs
	return nil
}

// checkNotEmpty rejects each of the flags names that is given but empty,
// as a usage error: an unset variable in --config "$CFG" would otherwise
// quietly stand for the flag's default.
func checkNotEmpty(cmd *cobra.Command, names ...string) error {
	for _, name := range names {
		if value, _ := cmd.Flags().GetString(name); value == "" && cmd.Flags().Changed(name) {
			return cobratree.Usagef("--%s must not be empty: leave it out for the default", name)
		}
	}
	return nil
}

// applyDataFlag sets the data storage config from the value of dataFlag.
// "volume" means use a Docker-managed volume; any other value is treated
// as a host directory path and resolved to an absolute path.
func applyDataFlag(cfg *config.Cluster, value string) error {
	if value == dataVolume {
		return nil
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return fmt.Errorf("resolving data path %q: %w", value, err)
	}
	cfg.Storage.DataStorage.Type = config.StorageHostPath
	cfg.Storage.DataStorage.HostPath = abs
	return nil
}

// configStdin is the --config value that reads the configuration from
// stdin.
const configStdin = "-"

// stdinDeprecation is the warning printed before sind reads the
// configuration from a stdin that is not a terminal without --config -.
const stdinDeprecation = "Warning: reading the cluster configuration from stdin without --config - is deprecated; " +
	"pass --config - to read it, or redirect stdin from /dev/null for the default cluster"

// stdinTerminalHint is the line printed before sind reads the
// configuration from a terminal with --config -.
const stdinTerminalHint = "Reading the cluster configuration from the terminal; end it with Ctrl-D."

// readAllContext reads r to its end, as io.ReadAll does, but returns the
// error of ctx once ctx ends: a read of a terminal does not see an
// interrupt, which only cancels ctx. The read goes on in the background
// then, until sind exits.
func readAllContext(ctx context.Context, r io.Reader) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(r)
		done <- result{data, err}
	}()
	select {
	case res := <-done:
		return res.data, res.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// stdinSource names stdin as the source of the configuration.
const stdinSource = "<stdin>"

// loadConfig reads the cluster configuration from path, from stdin when
// path is "-", or else returns the default configuration, and names where
// it came from: path, stdinSource, or "" for the default. An error names
// that source too. stdin is the command's input (cmd.InOrStdin()), so that
// tests can set it with cmd.SetIn instead of replacing the process-wide
// os.Stdin.
//
// Without a path, a stdin that is not a terminal is still read, for one
// release: sind writes a deprecation warning to stderr first, since it
// waits for the end of the input, and takes empty input for the default
// configuration. An inherited pipe, as with ssh HOST sind create cluster,
// or a read loop's input, would otherwise hang sind or be taken for the
// configuration. With --config -, empty input is an error; on a terminal,
// a line on stderr says how to end it.
//
// A read of stdin ends with ctx, as on Ctrl-C at the terminal, with the
// error of ctx.
func loadConfig(ctx context.Context, stdin io.Reader, stderr io.Writer, path string) (*config.Cluster, string, error) {
	switch path {
	case "":
	case configStdin:
		if isTerminal(stdin) {
			_, _ = fmt.Fprintln(stderr, stdinTerminalHint)
		}
		data, err := readAllContext(ctx, stdin)
		if ctx.Err() != nil {
			return nil, stdinSource, err
		}
		return parseConfig(stdinSource, data, err)
	default:
		data, err := os.ReadFile(path)
		return parseConfig(path, data, err)
	}

	if stdinHasData(stdin) {
		_, _ = fmt.Fprintln(stderr, stdinDeprecation)
		data, err := readAllContext(ctx, stdin)
		if ctx.Err() != nil {
			return nil, stdinSource, err
		}
		if err != nil || len(bytes.TrimSpace(data)) > 0 {
			return parseConfig(stdinSource, data, err)
		}
	}

	cfg, err := config.Parse([]byte("kind: Cluster\n"))
	return cfg, "", err
}

// parseConfig parses the configuration data read from source, or returns
// readErr, the error reading it, naming source in the error.
func parseConfig(source string, data []byte, readErr error) (*config.Cluster, string, error) {
	err := readErr
	if err == nil {
		var cfg *config.Cluster
		if cfg, err = config.Parse(data); err == nil {
			return cfg, source, nil
		}
	}
	// The source names the file already.
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return nil, source, fmt.Errorf("config %s: %w", source, err)
}

// stdinHasData reports whether stdin is a pipe or file (not a terminal). A
// reader that is not a file, as set with cmd.SetIn, always has data.
func stdinHasData(stdin io.Reader) bool {
	f, ok := stdin.(*os.File)
	if !ok {
		return true
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice == 0
}
