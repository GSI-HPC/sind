// SPDX-License-Identifier: LGPL-3.0-or-later

package doctor

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	clidoctor "github.com/GSI-HPC/go-clikit/doctor"
	"github.com/GSI-HPC/sind/internal/mock"
	"github.com/GSI-HPC/sind/internal/testutil"
	"github.com/GSI-HPC/sind/pkg/config"
	"github.com/GSI-HPC/sind/pkg/docker"
	"github.com/GSI-HPC/sind/pkg/mesh"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	validCgroupMounts = "cgroup2 /sys/fs/cgroup cgroup2 rw,nsdelegate 0 0\n"
	localDockerHost   = "unix:///var/run/docker.sock"
)

var localHostCheck = clidoctor.Check{Name: "Docker host", Status: clidoctor.StatusOK, Detail: "this machine (unix:///var/run/docker.sock)"}

// errMeshDisabled stubs out the DNS check: ResolvedActive returns false.
var errMeshDisabled = errors.New("mesh disabled in hermetic doctor test")

// dockerInfo returns the `docker info --format '{{json .}}'` output of a
// rootful cgroup v2 daemon with the given version.
func dockerInfo(version string) string {
	return `{"ServerVersion":"` + version + `","CgroupVersion":"2","SecurityOptions":["name=seccomp,profile=builtin","name=cgroupns"]}`
}

// resolvedWithPolkit returns a mesh executor for which systemd-resolved is
// running and polkit grants the DNS actions when authorized is true, or
// refuses the first one otherwise.
func resolvedWithPolkit(authorized bool) *mock.Executor {
	var sys mock.Executor
	sys.AddResult("", "", nil) // systemctl is-active
	if !authorized {
		sys.AddResult("", "", assert.AnError) // pkcheck refuses
		return &sys
	}
	sys.AddResult("", "", nil) // pkcheck x3
	sys.AddResult("", "", nil)
	sys.AddResult("", "", nil)
	return &sys
}

// hermeticDeps builds Deps without touching the host: the daemon runs on
// this machine (DOCKER_HOST is the local socket), /proc/mounts holds
// mounts, and the mesh executor is meshExec, or fails every call when nil.
func hermeticDeps(t *testing.T, dockerExec, meshExec *mock.Executor, mounts string) Deps {
	t.Helper()
	t.Setenv("DOCKER_HOST", localDockerHost)
	fs := afero.NewMemMapFs()
	require.NoError(t, afero.WriteFile(fs, "/proc/mounts", []byte(mounts), 0o644))
	if meshExec == nil {
		meshExec = &mock.Executor{OnCall: func(_ []string, _ string) mock.Result {
			return mock.Result{Err: errMeshDisabled}
		}}
	}
	client := docker.NewClient(dockerExec)
	mgr := mesh.NewManager(client, mesh.DefaultRealm)
	mgr.Exec = meshExec
	return Deps{Client: client, Fs: fs, Mesh: mgr}
}

func TestRun_AllPass(t *testing.T) {
	var m mock.Executor
	m.AddResult(dockerInfo("29.5.1"), "", nil)

	checks := Run(context.Background(), hermeticDeps(t, &m, resolvedWithPolkit(true), validCgroupMounts))
	assert.Equal(t, []clidoctor.Check{
		{Name: "Docker Engine", Status: clidoctor.StatusOK, Detail: "29.5.1 (>= 28.0)"},
		{Name: "Docker daemon", Status: clidoctor.StatusOK, Detail: "rootful, no userns-remap"},
		localHostCheck,
		{Name: "cgroupv2", Status: clidoctor.StatusOK, Detail: "nsdelegate enabled (/sys/fs/cgroup)"},
		{Name: "DNS policy", Status: clidoctor.StatusOK, Detail: "host resolution available"},
	}, checks)
}

func TestRun_DockerTooOld(t *testing.T) {
	var m mock.Executor
	m.AddResult(dockerInfo("27.5.0"), "", nil)

	checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
	require.Len(t, checks, 4)
	assert.Equal(t, clidoctor.Check{Name: "Docker Engine", Status: clidoctor.StatusFailed, Detail: "27.5.0 (requires >= 28.0)"}, checks[0])
}

// An Engine without the fix of docker cp is a warning, which fails nothing:
// a distribution can have the fix in its package of an older release.
func TestRun_DockerWithoutSafeCopy(t *testing.T) {
	for version, warns := range map[string]bool{
		"28.5.2": true, "29.4.9": true, "29.5.0": true, "29.5": true,
		"29.5.1": false, "29.5.2-rc.1": false, "29.10.0": false, "30.0.0": false,
	} {
		t.Run(version, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(dockerInfo(version), "", nil)
			want := clidoctor.Check{Name: "Docker Engine", Status: clidoctor.StatusOK, Detail: version + " (>= 28.0)"}
			if warns {
				want.Status = clidoctor.StatusWarning
				want.Detail += ", without the docker cp fix of 29.5.1 (CVE-2026-42306)"
				want.Remediation = safeCopyRemediation
			}

			assert.Equal(t, want, Run(t.Context(), hermeticDeps(t, &m, nil, validCgroupMounts))[0])
		})
	}
}

// TestRun_DockerCLITooOld checks that a docker CLI before
// MinDockerMajor fails the Docker Engine check, even with a new Engine.
func TestRun_DockerCLITooOld(t *testing.T) {
	var m mock.Executor
	m.AddResult(`{"ServerVersion":"29.5.1","CgroupVersion":"2","SecurityOptions":[],"ClientInfo":{"Version":"27.5.1"}}`, "", nil)

	checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
	require.Len(t, checks, 4)
	assert.Equal(t, clidoctor.Check{Name: "Docker Engine", Status: clidoctor.StatusFailed,
		Detail: "docker CLI 27.5.1 (requires >= 28.0)", Remediation: dockerCLIRemediation}, checks[0])
}

// TestRun_DockerCLIBefore24 checks that a docker CLI before 24.0, whose
// docker info has ClientInfo without a version, fails the check.
func TestRun_DockerCLIBefore24(t *testing.T) {
	var m mock.Executor
	m.AddResult(`{"ServerVersion":"29.5.1","CgroupVersion":"2","SecurityOptions":[],"ClientInfo":{"Context":"default","Debug":false,"Plugins":[]}}`, "", nil)

	checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
	assert.Equal(t, clidoctor.Check{Name: "Docker Engine", Status: clidoctor.StatusFailed,
		Detail: "docker CLI before 24.0 (requires >= 28.0)", Remediation: dockerCLIRemediation}, checks[0])
}

func TestRun_DockerCLIVersion(t *testing.T) {
	for _, version := range []string{"28.0.0", "29.1.0", "dev", ""} {
		t.Run(version, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(`{"ServerVersion":"29.5.1","CgroupVersion":"2","SecurityOptions":[],"ClientInfo":{"Version":"`+version+`"}}`, "", nil)

			checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
			assert.Equal(t, clidoctor.Check{Name: "Docker Engine", Status: clidoctor.StatusOK, Detail: "29.5.1 (>= 28.0)"}, checks[0])
		})
	}
}

func TestRun_UnparseableVersion(t *testing.T) {
	var m mock.Executor
	m.AddResult(dockerInfo("bogus"), "", nil)

	checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
	assert.Equal(t, clidoctor.StatusFailed, checks[0].Status)
	assert.Contains(t, checks[0].Detail, "unable to parse")
}

// TestRun_DockerNotReachable checks the Docker Engine check of a daemon
// the docker CLI cannot reach, whether it exits 1 or, before Docker 28.1,
// exits 0 and reports it in docker info's ServerErrors.
func TestRun_DockerNotReachable(t *testing.T) {
	const msg = "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?"
	for name, result := range map[string]mock.Result{
		"exit status":   {Stderr: msg + "\n", Err: testutil.ExitCode1(t)},
		"server errors": {Stdout: `{"ServerErrors":["` + msg + `"],"ClientInfo":{"Version":"28.0.4"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(result.Stdout, result.Stderr, result.Err)

			checks := Run(context.Background(), hermeticDeps(t, &m, nil, "tmpfs /tmp tmpfs rw 0 0\n"))
			assert.Equal(t, []clidoctor.Check{
				{Name: "Docker Engine", Status: clidoctor.StatusFailed,
					Detail:      "not reachable: " + msg,
					Remediation: dockerStartRemediation},
				{Name: "cgroupv2", Status: clidoctor.StatusFailed, Detail: "not mounted (sind requires cgroupv2)", Remediation: unifiedRemediation},
			}, checks)
		})
	}
}

func TestRun_CgroupMounts(t *testing.T) {
	tests := []struct {
		name   string
		mounts string
		want   clidoctor.Check
	}{
		{"missing", "tmpfs /tmp tmpfs rw 0 0\n",
			clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed, Detail: "not mounted (sind requires cgroupv2)", Remediation: unifiedRemediation}},
		{"no nsdelegate", "cgroup2 /sys/fs/cgroup cgroup2 rw 0 0\n",
			clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed, Detail: "nsdelegate not found", Remediation: NsdelegateRemediation("/sys/fs/cgroup")}},
		// A systemd host in hybrid mode fails although its cgroup2 mount
		// has nsdelegate: Docker runs containers on cgroup v1 there.
		{"hybrid", "tmpfs /sys/fs/cgroup tmpfs ro,mode=755 0 0\n" +
			"cgroup2 /sys/fs/cgroup/unified cgroup2 rw,nsdelegate 0 0\n" +
			"cgroup /sys/fs/cgroup/memory cgroup rw,memory 0 0\n",
			clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed,
				Detail:      "hybrid hierarchy: cgroup2 is mounted at /sys/fs/cgroup/unified, not /sys/fs/cgroup (sind requires cgroupv2)",
				Remediation: unifiedRemediation}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(dockerInfo("29.5.1"), "", nil)
			checks := Run(context.Background(), hermeticDeps(t, &m, nil, tt.mounts))
			require.Len(t, checks, 4)
			assert.Equal(t, tt.want, checks[3])
		})
	}
}

func TestRun_DNSPolicy(t *testing.T) {
	t.Run("authorized", func(t *testing.T) {
		var m mock.Executor
		m.AddResult(dockerInfo("29.5.1"), "", nil)
		checks := Run(context.Background(), hermeticDeps(t, &m, resolvedWithPolkit(true), validCgroupMounts))
		assert.Equal(t, clidoctor.Check{Name: "DNS policy", Status: clidoctor.StatusOK, Detail: "host resolution available"}, checks[4])
	})
	t.Run("not authorized", func(t *testing.T) {
		var m mock.Executor
		m.AddResult(dockerInfo("29.5.1"), "", nil)
		checks := Run(context.Background(), hermeticDeps(t, &m, resolvedWithPolkit(false), validCgroupMounts))
		assert.Equal(t, clidoctor.Check{Name: "DNS policy", Status: clidoctor.StatusWarning, Detail: "not authorized (optional)",
			Remediation: dnsPolicyRemediation}, checks[4])
		assert.Contains(t, checks[4].Remediation, "subject.active && subject.local) {")
		assert.True(t, strings.HasSuffix(checks[4].Remediation, "RULES"))
	})
	// Doctor does not promise host DNS for a daemon on another host, whose
	// mesh bridge this host's resolver cannot use.
	t.Run("remote daemon", func(t *testing.T) {
		var m mock.Executor
		m.AddResult(dockerInfo("29.5.1"), "", nil)
		m.AddResult("", "Error: No such image: x\n", testutil.ExitCode1(t))
		sys := &mock.Executor{}
		sys.AddResult("", "", nil) // systemctl is-active
		deps := hermeticDeps(t, &m, sys, validCgroupMounts)
		t.Setenv("DOCKER_HOST", "ssh://build-host")
		checks := Run(context.Background(), deps)
		last := checks[len(checks)-1]
		assert.Equal(t, clidoctor.Check{Name: "DNS policy", Status: clidoctor.StatusWarning,
			Detail: "not available: the Docker daemon does not run on this machine (optional)"}, last)
		assert.Len(t, sys.Calls, 1, "polkit is not asked")
	})
	// Without a docker CLI and DOCKER_HOST, sind cannot tell where the
	// daemon runs: the checks that read this machine do not count it as
	// here, and the DNS policy check says it did not check.
	t.Run("daemon not located", func(t *testing.T) {
		var m mock.Executor
		noCLI := &exec.Error{Name: "docker", Err: exec.ErrNotFound}
		m.AddResult("", "", noCLI) // docker info
		m.AddResult("", "", noCLI) // docker context inspect
		sys := &mock.Executor{}
		sys.AddResult("", "", nil) // systemctl is-active
		deps := hermeticDeps(t, &m, sys, validCgroupMounts)
		t.Setenv("DOCKER_HOST", "")
		require.NoError(t, afero.WriteFile(deps.Fs, "/proc/sys/fs/inotify/max_user_instances", []byte("128\n"), 0o644))
		checks := Run(context.Background(), deps)
		assert.Equal(t, []clidoctor.Check{
			{Name: "Docker Engine", Status: clidoctor.StatusFailed, Detail: "not reachable: docker CLI not found in PATH",
				Remediation: dockerInstallRemediation},
			{Name: "cgroupv2", Status: clidoctor.StatusWarning, Detail: "nsdelegate not checked: Docker is not reachable"},
			{Name: "DNS policy", Status: clidoctor.StatusWarning,
				Detail: "not checked: sind cannot tell where the Docker daemon runs (optional)"},
		}, checks, "no inotify check")
		assert.Len(t, sys.Calls, 1, "polkit is not asked")
	})
}

// TestRun_DaemonMode checks that a daemon in rootless mode or with
// userns-remap, which refuse sind's writable cgroups, fails.
func TestRun_DaemonMode(t *testing.T) {
	tests := []struct {
		option      string
		detail      string
		remediation string
	}{
		{"name=rootless", "rootless mode (sind needs a rootful daemon)", rootlessRemediation},
		{"name=userns", "userns-remap enabled (sind needs a daemon without it)", usernsRemediation},
	}
	for _, tt := range tests {
		t.Run(tt.option, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(`{"ServerVersion":"29.5.1","CgroupVersion":"2","SecurityOptions":["name=seccomp,profile=builtin","`+tt.option+`"]}`, "", nil)
			checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
			require.Len(t, checks, 4)
			assert.Equal(t, clidoctor.Check{Name: "Docker daemon", Status: clidoctor.StatusFailed, Detail: tt.detail, Remediation: tt.remediation}, checks[1])
		})
	}
}

// TestRun_DaemonCgroupV1 checks that the cgroup version comes from the
// daemon: a local mount that passes does not make up for a daemon that runs
// containers on cgroup v1.
func TestRun_DaemonCgroupV1(t *testing.T) {
	var m mock.Executor
	m.AddResult(`{"ServerVersion":"29.5.1","CgroupVersion":"1","SecurityOptions":["name=seccomp,profile=builtin"]}`, "", nil)

	checks := Run(context.Background(), hermeticDeps(t, &m, nil, validCgroupMounts))
	require.Len(t, checks, 4)
	assert.Equal(t, clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed,
		Detail: "Docker runs containers on cgroup v1 (sind requires cgroupv2)", Remediation: unifiedRemediation}, checks[3])
}

// TestRemediationsNameTheMinimums checks that the fixes ask for the values
// the checks compare with.
func TestRemediationsNameTheMinimums(t *testing.T) {
	limit := strconv.Itoa(MinInotifyInstances)
	assert.Equal(t, 2, strings.Count(inotifyRemediation, "fs.inotify.max_user_instances="+limit+"\n")+
		strings.Count(inotifyRemediation, "fs.inotify.max_user_instances="+limit+" |"), inotifyRemediation)
	assert.True(t, strings.HasPrefix(dockerInstallRemediation, "Install Docker Engine "+strconv.Itoa(MinDockerMajor)+" or later: "))
}

// TestRun_Inotify checks the advisory inotify check: a warning below the
// limit, left out for a remote daemon.
func TestRun_Inotify(t *testing.T) {
	run := func(t *testing.T, limit, dockerHost string) []clidoctor.Check {
		t.Helper()
		var m mock.Executor
		m.AddResult(dockerInfo("29.5.1"), "", nil)
		switch {
		case dockerHost == "":
			m.AddResult(defaultContext, "", nil) // docker context inspect
		case !strings.HasPrefix(dockerHost, "unix://"):
			m.AddResult("", "Error: No such image: x\n", testutil.ExitCode1(t))
		}
		deps := hermeticDeps(t, &m, nil, validCgroupMounts)
		t.Setenv("DOCKER_HOST", dockerHost)
		require.NoError(t, afero.WriteFile(deps.Fs, "/proc/sys/fs/inotify/max_user_instances", []byte(limit), 0o644))
		return Run(context.Background(), deps)
	}

	checks := run(t, "128\n", "")
	require.Len(t, checks, 5)
	assert.Equal(t, clidoctor.Check{Name: "inotify", Status: clidoctor.StatusWarning,
		Detail:      "max_user_instances 128 (10 or more nodes on this host need 1024; optional)",
		Remediation: inotifyRemediation}, checks[4])

	checks = run(t, "8192\n", "unix:///run/docker.sock")
	require.Len(t, checks, 5)
	assert.Equal(t, clidoctor.Check{Name: "inotify", Status: clidoctor.StatusOK, Detail: "max_user_instances 8192 (>= 1024)"}, checks[4])

	checks = run(t, "128\n", "tcp://build-host:2376")
	assert.Len(t, checks, 4)
}

// TestRun_DaemonElsewhere checks the checks for a daemon that does not run
// on this machine: a warning that says why, nsdelegate read in a container
// of the default node image when the daemon has it, and no check of this
// machine's inotify limit.
func TestRun_DaemonElsewhere(t *testing.T) {
	const (
		withNsd    = "cgroup /sys/fs/cgroup cgroup2 ro,nosuid,nodev,noexec,relatime,nsdelegate 0 0\n"
		withoutNsd = "cgroup /sys/fs/cgroup cgroup2 ro,nosuid,nodev,noexec,relatime 0 0\n"
	)
	noImage := mock.Result{Stderr: "Error: No such image: " + config.DefaultNodeImage() + "\n", Err: testutil.ExitCode1(t)}
	hasImage := mock.Result{Stdout: "{}\n"}
	elsewhere := func(why string) clidoctor.Check {
		return clidoctor.Check{Name: "Docker host", Status: clidoctor.StatusWarning, Detail: "not this machine: " + why + " (unsupported)",
			Remediation: elsewhereRemediation}
	}
	probed := clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusOK, Detail: "nsdelegate enabled (/sys/fs/cgroup, in a container)"}
	tests := []struct {
		name       string
		dockerHost string
		info       string
		kernel     string        // this machine's kernel release, empty for unknown
		results    []mock.Result // after docker info
		wantHost   clidoctor.Check
		wantCgroup clidoctor.Check
	}{
		{
			name: "DOCKER_HOST", dockerHost: "tcp://build-host:2376", info: dockerInfo("29.5.1"),
			results:  []mock.Result{hasImage, {Stdout: withNsd}},
			wantHost: elsewhere("DOCKER_HOST is tcp://build-host:2376, not a unix socket"), wantCgroup: probed,
		},
		{
			name: "remote context without the node image", info: dockerInfo("29.5.1"),
			results:  []mock.Result{{Stdout: `{"Name":"build","Endpoints":{"docker":{"Host":"ssh://ci@build-host"}}}`}, noImage},
			wantHost: elsewhere(`docker context "build" connects to ssh://ci@build-host, not a unix socket`),
			wantCgroup: clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusWarning,
				Detail:      "nsdelegate not checked: the Docker host has no " + config.DefaultNodeImage() + " to probe it with (sind create checks it)",
				Remediation: "Pull the node image, then run sind doctor again:\n\ndocker pull " + config.DefaultNodeImage()},
		},
		{
			name: "Docker Desktop without nsdelegate", dockerHost: localDockerHost,
			info:     `{"ServerVersion":"29.5.1","CgroupVersion":"2","OperatingSystem":"Docker Desktop","Name":"docker-desktop","KernelVersion":"6.10.14-linuxkit"}`,
			kernel:   "6.10.14-linuxkit",
			results:  []mock.Result{hasImage, {Stdout: withoutNsd}},
			wantHost: elsewhere("Docker Desktop runs the daemon in a VM"),
			wantCgroup: clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed, Detail: "nsdelegate not found",
				Remediation: NsdelegateRemediation("/sys/fs/cgroup")},
		},
		{
			name: "another kernel, probe fails", dockerHost: "unix:///tmp/forwarded.sock",
			info:   `{"ServerVersion":"29.5.1","CgroupVersion":"2","KernelVersion":"6.12.48+deb13-amd64"}`,
			kernel: "6.8.0-45-generic",
			results: []mock.Result{hasImage,
				{Stderr: "docker: Error response from daemon: failed to create task\n\nRun 'docker run --help'\n", Err: testutil.ExitCode1(t)}},
			wantHost:   elsewhere("the daemon runs kernel 6.12.48+deb13-amd64, this machine 6.8.0-45-generic"),
			wantCgroup: clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed, Detail: "nsdelegate not checked: docker: Error response from daemon: failed to create task"},
		},
		{
			name: "image inspect fails", dockerHost: "ssh://ci@build-host", info: dockerInfo("29.5.1"),
			results:    []mock.Result{{Stderr: "error during connect: EOF\n", Err: testutil.ExitCode1(t)}},
			wantHost:   elsewhere("DOCKER_HOST is ssh://ci@build-host, not a unix socket"),
			wantCgroup: clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusFailed, Detail: "nsdelegate not checked: error during connect: EOF"},
		},
		{
			name: "context unknown", info: dockerInfo("29.5.1"),
			results:    []mock.Result{{Stderr: "context \"gone\": context not found\n", Err: testutil.ExitCode1(t)}, hasImage, {Stdout: withNsd}},
			wantHost:   clidoctor.Check{Name: "Docker host", Status: clidoctor.StatusWarning, Detail: `unknown: context "gone": context not found`},
			wantCgroup: probed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m mock.Executor
			m.AddResult(tt.info, "", nil)
			for _, r := range tt.results {
				m.AddResult(r.Stdout, r.Stderr, r.Err)
			}
			deps := hermeticDeps(t, &m, nil, validCgroupMounts)
			t.Setenv("DOCKER_HOST", tt.dockerHost)
			require.NoError(t, afero.WriteFile(deps.Fs, "/proc/sys/fs/inotify/max_user_instances", []byte("128\n"), 0o644))
			if tt.kernel != "" {
				require.NoError(t, afero.WriteFile(deps.Fs, "/proc/sys/kernel/osrelease", []byte(tt.kernel+"\n"), 0o644))
			}

			checks := Run(context.Background(), deps)
			require.Len(t, checks, 4, "no inotify check")
			assert.Equal(t, tt.wantHost, checks[2])
			assert.Equal(t, tt.wantCgroup, checks[3])
			assert.Len(t, m.Calls, 1+len(tt.results))
			for _, c := range m.Calls {
				if c.Args[0] == "run" {
					assert.Equal(t, []string{"run", "--rm", "--network", "none", "--entrypoint", "cat", config.DefaultNodeImage(), "/proc/self/mounts"}, c.Args)
				}
			}
		})
	}
}

// TestRun_DaemonElsewhereNotReachable checks that Run does not read this
// machine's cgroup2 mount for a daemon elsewhere it cannot reach.
func TestRun_DaemonElsewhereNotReachable(t *testing.T) {
	var m mock.Executor
	m.AddResult("", "error during connect: Get \"http://docker.example/v1.47/info\": dial tcp: lookup docker.example: no such host\n", testutil.ExitCode1(t))

	deps := hermeticDeps(t, &m, nil, validCgroupMounts)
	t.Setenv("DOCKER_HOST", "tcp://docker.example:2375")
	checks := Run(context.Background(), deps)
	require.Len(t, checks, 2)
	assert.Equal(t, clidoctor.Check{Name: "cgroupv2", Status: clidoctor.StatusWarning, Detail: "nsdelegate not checked: Docker is not reachable"}, checks[1])
}
