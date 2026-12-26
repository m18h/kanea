package runtime

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// The out-of-memory order (PRD §5.2.11, v1.136).
//
// The global OOM killer weighs a process by the memory it holds, shifted by
// its `oom_score_adj`. §5.2.11 wants it to pick workloads before the control
// plane, and for that a workload has to run at a score the kernel will look
// at. Until v1.136 it did not: the OCI spec named none, so an alloc's
// processes inherited the shim's, which containerd sets one above its own
// -900. Workloads sat at -899, as protected as kanead, and when a node ran
// out of memory the kernel went through the host's own processes first.
//
// Zero is the kernel's default and the score an operator's shell runs at: it
// is the absence of a protection, not a penalty, and among equals the kernel
// picks the largest.

// WorkloadOOMScoreAdj is the `oom_score_adj` every alloc process runs at.
const WorkloadOOMScoreAdj = 0

// maxProcsFile bounds the read of one cgroup.procs: a pid per line, and an
// alloc's pids.max caps how many there are.
const maxProcsFile = 1 << 20

// ProtectedProcesses counts the processes under a cgroup, at any depth, whose
// `oom_score_adj` is below WorkloadOOMScoreAdj. A cgroup that does not exist
// holds none.
func ProtectedProcesses(cgroupRoot, procRoot, cgroup string) (int, error) {
	return walkProtected(cgroupRoot, procRoot, cgroup, false)
}

// RescoreWorkloads gives the default score to every process under the
// workload cgroup that still runs at a protected one, and reports how many it
// moved.
//
// It is what makes the score reach an alloc that was created before the spec
// carried it: an upgrade restarts kanead and never an alloc, and one that has
// run for a hundred days would otherwise keep the old score for a hundred
// more. Only a negative score is touched. No alloc can have chosen one (it
// takes CAP_SYS_RESOURCE to lower a score, which R13 refuses), so a negative
// score is the inherited one; a process that raised its own keeps it.
//
// A child forked while this runs inherits whichever score its parent had at
// that instant, and the next start picks up what this one missed.
func RescoreWorkloads(cgroupRoot, procRoot string) (int, error) {
	return walkProtected(cgroupRoot, procRoot, WorkloadSlice, true)
}

// walkProtected visits every cgroup.procs under the cgroup and counts the
// processes with a protected score, raising them when asked to.
func walkProtected(cgroupRoot, procRoot, cgroup string, raise bool) (int, error) {
	root := filepath.Join(cgroupRoot, cgroup)
	var count int
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// A cgroup removed mid-walk is an alloc that stopped.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if entry.IsDir() || entry.Name() != "cgroup.procs" {
			return nil
		}
		pids, err := readPids(path)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, pid := range pids {
			moved, err := protected(procRoot, pid, raise)
			if err != nil {
				return err
			}
			if moved {
				count++
			}
		}
		return nil
	})
	if err != nil {
		return count, fmt.Errorf("read the OOM scores under %s: %w", root, err)
	}
	return count, nil
}

// protected reports whether the process runs at a protected score, after
// raising it when asked to. A process that exited between the listing and
// the read is not one.
func protected(procRoot, pid string, raise bool) (bool, error) {
	path := filepath.Join(procRoot, pid, "oom_score_adj")
	raw, err := os.ReadFile(path) // #nosec G304: procfs, keyed by a pid the kernel listed
	if err != nil {
		if gone(err) {
			return false, nil
		}
		return false, err
	}
	score, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return false, fmt.Errorf("%s holds %q", path, strings.TrimSpace(string(raw)))
	}
	if score >= WorkloadOOMScoreAdj {
		return false, nil
	}
	if !raise {
		return true, nil
	}
	// #nosec G306: a procfs file; the mode is the kernel's
	if err := os.WriteFile(path, []byte(strconv.Itoa(WorkloadOOMScoreAdj)), 0o644); err != nil {
		if gone(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// gone reports the errors procfs gives for a process that has exited: the
// directory is missing, or it is still there and the task behind it is not.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// readPids reads one cgroup.procs.
func readPids(path string) (pids []string, err error) {
	file, err := os.Open(path) // #nosec G304: a cgroup interface file under the given root
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	raw, err := io.ReadAll(io.LimitReader(file, maxProcsFile))
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(raw)), nil
}
