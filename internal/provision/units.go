package provision

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// systemd units and configuration for the host components (PRD §5.2.12).
//
// Since v1.30 these are Kanea's own units, so each simply declares
// Slice=kanea.slice: you do not need a drop-in for a unit you wrote. That is
// how constraint #11's memory floor reaches containerd and buildkitd; the
// drop-in machinery §5.2.11 describes survives only for an adopted external
// containerd, whose unit belongs to the distribution.
//
// Written as files rather than applied through some API, for the reason
// cmd/kanea/units.go gives: an operator has to be able to read and change
// them. They are configuration, not internals.

// ConfigFile is one rendered file and where it goes.
type ConfigFile struct {
	Path string
	Body string
	Mode os.FileMode
}

// SocketPath is Kanea's containerd socket: deliberately not the
// distribution's /run/containerd/containerd.sock, which belongs to whatever
// else on the node is using it.
//
// ContainerdSocket overrides it when an existing daemon was adopted, so
// everything downstream asks the layout rather than deciding for itself.
func (l Layout) SocketPath() string {
	if l.ContainerdSocket != "" {
		return l.ContainerdSocket
	}
	return filepath.Join(l.RunDir, "containerd.sock")
}

// Files returns every unit and config file for the selected components.
//
// Components are asked for by name rather than rendered wholesale, so
// `kanea install --only containerd` does not write a buildkit unit for a
// buildkit that is not there: a unit systemd would then fail to start on every
// boot.
func (l Layout) Files(components []*Component, binary, reserve string) []ConfigFile {
	want := make(map[string]bool, len(components))
	for _, c := range components {
		want[c.Name] = true
	}

	var out []ConfigFile
	if want["containerd"] {
		out = append(out,
			ConfigFile{filepath.Join(l.ConfDir, "containerd", "config.toml"), l.containerdConfig(), 0o644},
			ConfigFile{filepath.Join(l.UnitDir, "kanea-containerd.service"), l.containerdUnit(), 0o644},
		)
	}
	if want["buildkit"] {
		out = append(out, ConfigFile{filepath.Join(l.UnitDir, "kanea-buildkit.service"), l.buildkitUnit(), 0o644})
	}
	_ = binary  // no image-backed component is supervised through `kanea supervise` any more
	_ = reserve // the floor lives on kanea.slice, which cmd/kanea owns
	return out
}

// DistroContainerdSocket is where a distribution's containerd listens. Kanea
// never installs here; this is only for adopting one that already exists.
const DistroContainerdSocket = "/run/containerd/containerd.sock"

// AdoptedContainerdDropIn extends the control plane's memory floor to a
// containerd Kanea did not install (`--containerd external`).
//
// This is the one case §5.2.11's drop-in language still describes. For a unit
// Kanea wrote, `Slice=kanea.slice` goes in the unit: you do not need a
// drop-in for a file you own. For the distribution's unit you do, because
// editing it would put Kanea's changes in the path of the next package
// upgrade, which would silently discard them.
func AdoptedContainerdDropIn(unitDir string) ConfigFile {
	return ConfigFile{
		Path: filepath.Join(unitDir, "containerd.service.d", "10-kanea-slice.conf"),
		Mode: 0o644,
		Body: heredoc(`
			# Written by kanea (PRD §5.2.11, §5.2.12).
			#
			# This containerd is not Kanea's: it was adopted with
			# --containerd external. The drop-in extends the control plane's
			# memory floor to it without editing a unit the distribution owns
			# and will replace on its next upgrade.
			#
			# Removing this file is safe: it costs the guarantee in constraint
			# #11 that a runaway workload cannot take the runtime with it.
			[Service]
			Slice=kanea.slice
			CPUWeight=` + ControlPlaneCPUWeight + `
			OOMScoreAdjust=-900
		`),
	}
}

// ControlPlaneCPUWeight is the `CPUWeight` of kanead, kanea-edge and
// containerd (PRD §5.2.11, v1.136), against the default of 100 the build
// daemon keeps beside them in kanea.slice.
//
// On the three daemons and deliberately not on the slice, where §5.2.11 had
// it until v1.136. A slice's weight is the weight of everything in it, and
// buildkitd is in it for the memory floor: with 10000 on kanea.slice a build
// took 16.5 of a 17-core node's CPUs and left the workloads 0.5. Inside the
// slice the weight does what the line was for, the control plane ahead of a
// build, and the slice still meets the workloads as an equal.
const ControlPlaneCPUWeight = "10000"

// BuildOOMScoreAdjust is the build daemon's `OOMScoreAdjust` (PRD §5.2.11,
// v1.136), which its build steps inherit: the first thing a global
// out-of-memory kill takes. A build that is killed fails and is run again; a
// workload that is killed in its place is an outage. It was -500 while
// workloads sat at -899, and left there it would have ranked a runaway build
// above every workload the moment they moved to 0.
const BuildOOMScoreAdjust = "500"

// WriteFiles installs the rendered files.
func WriteFiles(files []ConfigFile) error {
	for _, f := range files {
		if err := writeFileAtomic(f.Path, bytes.NewReader([]byte(f.Body)), f.Mode); err != nil {
			return err
		}
	}
	return nil
}

// containerdConfig is containerd's config.toml.
//
// Config version 3 (containerd 2.x). Every path is Kanea's: a containerd that
// shared the distribution's root would share its images and its snapshots, and
// "Kanea installed itself" would become "Kanea took over your containers".
func (l Layout) containerdConfig() string {
	return heredoc(`
		version = 3

		root  = "` + filepath.Join(l.DataDir, "containerd") + `"
		state = "` + filepath.Join(l.RunDir, "containerd") + `"

		[grpc]
		  address = "` + l.SocketPath() + `"

		# The metrics endpoint the autoscaler's containerd scraper reads
		# (PRD §9.1). The containerd spike found 47 metric families per task
		# here, which is why that scraper streams and allowlists rather than
		# parsing the lot.
		[metrics]
		  address = "127.0.0.1:1338"

		[plugins]
		  # No CNI stanza: Kanea's eBPF datapath is compiled into the binary and
		  # attaches each alloc's netns itself (PRD v1.36, §5.2.5), so CRI's CNI
		  # is not in the path at all.
		  [plugins.'io.containerd.runtime.v2.task']
		    platforms = ["linux/amd64", "linux/arm64"]
	`)
}

// containerdUnit supervises Kanea's containerd.
func (l Layout) containerdUnit() string {
	return heredoc(`
		[Unit]
		Description=containerd (Kanea)
		Documentation=https://github.com/m18h/kanea
		After=network-online.target
		Wants=network-online.target

		[Service]
		Type=notify
		Delegate=yes
		# containerd resolves a runtime name (io.containerd.wasmtime.v1) to a
		# binary (containerd-shim-wasmtime-v1) on ITS OWN PATH, and systemd's
		# default does not include Kanea's bin dir: without this line every
		# non-runc runtime fails at task create with "shim not found"
		# (PRD v1.39, §5.2.12). runc's shim never noticed: containerd launches
		# it by the configured default, and it ships beside containerd anyway.
		Environment=PATH=` + l.BinDir() + `:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
		ExecStart=` + l.BinDir() + `/containerd --config ` + filepath.Join(l.ConfDir, "containerd", "config.toml") + `
		Restart=always
		RestartSec=5s
		Slice=kanea.slice
		# Ahead of a build for CPU, inside the slice (PRD §5.2.11, v1.136).
		CPUWeight=` + ControlPlaneCPUWeight + `

		# The control plane's floor reaches containerd because the unit is ours
		# to write (PRD §5.2.11, constraint #11).
		OOMScoreAdjust=-900

		# containerd's own recommendations: it forks shims that must outlive a
		# containerd restart, so the process is killed and its children are not.
		KillMode=process
		LimitNOFILE=1048576
		TasksMax=infinity

		# runc needs to move processes between cgroups and mount filesystems, so
		# the usual sandboxing does not apply here the way it does to kanead.
		# The isolation that matters for workloads is the one they run under.
		[Install]
		WantedBy=multi-user.target
	`)
}

// buildkitUnit is the rootless build daemon (PRD §5.2.11, §10.2).
//
// The socket lives in the daemon user's $HOME and *not* under a copy-up'd
// /run: rootlesskit gives the daemon a namespace-private tmpfs there, so a
// socket in /run is invisible to every client outside the namespace. Spike
// ④ found that the expensive way.
func (l Layout) buildkitUnit() string {
	home := filepath.Join(l.DataDir, "buildkit")
	return heredoc(`
		[Unit]
		Description=rootless buildkitd (Kanea)
		Documentation=https://github.com/m18h/kanea
		After=network-online.target
		Wants=network-online.target

		[Service]
		Type=exec
		User=` + BuildkitUser + `
		Environment=HOME=` + home + `
		Environment=XDG_RUNTIME_DIR=` + filepath.Join(home, "run") + `
		Environment=PATH=` + l.BinDir() + `:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
		# --net=host keeps a node-local registry reachable (spike ④).
		ExecStart=` + l.BinDir() + `/rootlesskit \
		  --net=host \
		  --copy-up=/etc \
		  --copy-up=/run \
		  ` + l.BinDir() + `/buildkitd \
		    --addr unix://` + filepath.Join(home, "run", "buildkitd.sock") + ` \
		    --oci-worker-no-process-sandbox \
		    --oci-max-parallelism 2
		Restart=always
		RestartSec=5s
		Slice=kanea.slice

		# Build isolation is collective, not per build (§10.2): one cap on the
		# unit, and a second concurrent build shares the first's budget. That is
		# why the runner serialises and refuses when full rather than blocking.
		#
		# No CPUWeight: a build keeps the default of 100 beside daemons that
		# carry more. And a build is the first thing a node out of memory
		# gives up (PRD §5.2.11, v1.136): a killed build is run again, a
		# killed workload is an outage.
		OOMScoreAdjust=` + BuildOOMScoreAdjust + `

		[Install]
		WantedBy=multi-user.target
	`)
}

// BuildkitUser is the unprivileged account buildkitd runs as.
const BuildkitUser = "kanea-buildkit"

// EdgeUser is the account kanea-edge runs as (PRD §5.2.6): nothing but
// CAP_NET_BIND_SERVICE, no Store handle, and - the property the process split
// exists for - not root, so an edge compromise costs the traffic it
// terminates and not the node. `kanea init` creates it; the certificate
// bundle's group-read permission (0640) names its group.
const EdgeUser = "kanea-edge"

// heredoc strips the indentation a raw string literal picks up from being
// written inside a Go function.
//
// The same helper as cmd/kanea/units.go, and duplicated rather than shared for
// the reason that file is in package main: systemd tolerates leading
// whitespace in some places and not others, and a unit that is subtly wrong
// fails at `systemctl daemon-reload` rather than anywhere useful.
func heredoc(body string) string {
	lines := strings.Split(strings.Trim(body, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimLeft(line, "\t")
	}
	return strings.Join(lines, "\n") + "\n"
}

// Directories are the ones a running install needs that no artefact creates.
//
// The prefix and the receipts are here although installing an artefact creates
// them: CreateDirectories sets the mode of a directory that already exists,
// and that is what repairs a prefix an earlier install left at 0700 under a
// root umask of 077 (PRD §5.2.12, v1.134). A parent comes before its child.
func (l Layout) Directories() []struct {
	Path string
	Mode os.FileMode
} {
	return []struct {
		Path string
		Mode os.FileMode
	}{
		{l.Prefix, 0o755},
		{l.BinDir(), 0o755},
		{l.receiptDir(), 0o755},
		{filepath.Join(l.ConfDir, "containerd"), 0o755},
		{filepath.Join(l.DataDir, "containerd"), 0o710},
		{l.RunDir, 0o710},
	}
}

// CreateDirectories makes them, with the modes they need.
func (l Layout) CreateDirectories() error {
	for _, d := range l.Directories() {
		if err := os.MkdirAll(d.Path, d.Mode); err != nil {
			return fmt.Errorf("create %s: %w", d.Path, err)
		}
		// MkdirAll honours umask, so the mode is set explicitly afterwards;
		// the same correction cmd/kanea/init.go makes for the data directory.
		if err := os.Chmod(d.Path, d.Mode); err != nil {
			return fmt.Errorf("chmod %s: %w", d.Path, err)
		}
	}
	return nil
}
