package runtime

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The workload ceiling (PRD §5.2.11, v1.135).
//
// Every alloc lives under one parent cgroup, and that parent's `memory.max`
// is the node's RAM less the control plane's reserve: what bounds, together,
// the allocs that declare no limit of their own (the default since v1.58).
// Without it they are bounded by the node's RAM alone, and the out-of-memory
// kill they cause is the global one, which weighs the host's own processes
// beside the workload that took the memory.
//
// It is the cgroup file and never `MemoryMax=` on the slice unit. systemd does
// not manage this cgroup: runc creates it at the top level because that is the
// path an alloc is given, while a systemd slice named kanea-workloads.slice is
// by systemd's naming a child of kanea.slice. A property set on the unit lands
// on a cgroup no alloc is in.

// ControlSlice is the control plane's cgroup. Its `memory.min` is the
// reserve: `kanea init --reserve` writes it into the unit, and the kernel's
// copy is the one read, so an operator's edit of the unit is honoured.
const ControlSlice = "kanea.slice"

// DefaultProcRoot is where procfs is mounted.
const DefaultProcRoot = "/proc"

// maxMeminfo bounds the read of /proc/meminfo, which is a few kilobytes.
const maxMeminfo = 1 << 16

// WorkloadCeiling is the ceiling a node should have beside the one it has.
type WorkloadCeiling struct {
	// Total is the node's RAM (`MemTotal`) in bytes.
	Total uint64
	// Reserve is the control plane's floor in bytes.
	Reserve uint64
	// Want is Total less Reserve, rounded down to a page as the kernel
	// stores it, so it compares equal to what is read back.
	Want uint64
	// Applied is what the workload cgroup's `memory.max` holds, zero when it
	// is unbounded. Only meaningful when Present.
	Applied uint64
	// Present reports that the workload cgroup exists and answered. False is
	// not "unbounded": on a node no alloc has run on since boot there is no
	// cgroup to bound.
	Present bool
}

// InForce reports that the workload cgroup holds the ceiling this node
// should have.
func (c WorkloadCeiling) InForce() bool { return c.Present && c.Applied == c.Want }

// ReadWorkloadCeiling works out the ceiling and reads the one in force. It
// writes nothing: `kanea doctor` calls it, and kanead calls it through
// ApplyWorkloadCeiling, so the two cannot disagree about the arithmetic.
func ReadWorkloadCeiling(cgroupRoot, procRoot string) (WorkloadCeiling, error) {
	var c WorkloadCeiling
	total, err := memTotal(procRoot)
	if err != nil {
		return c, err
	}
	c.Total = total

	floor := filepath.Join(cgroupRoot, ControlSlice, "memory.min")
	raw, err := os.ReadFile(floor) // #nosec G304: a cgroup interface file under the given root
	if err != nil {
		return c, fmt.Errorf("read the reserve: %w", err)
	}
	// "max" is a valid memory.min and parses as no number: a floor of
	// everything leaves no ceiling to compute, which is the error below.
	reserve, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return c, fmt.Errorf("read the reserve: %s holds %q", floor, strings.TrimSpace(string(raw)))
	}
	c.Reserve = reserve
	if reserve >= total {
		return c, fmt.Errorf("the reserve in %s (%d bytes) leaves none of the node's %d bytes for workloads",
			floor, reserve, total)
	}
	page := uint64(os.Getpagesize()) // #nosec G115: a page size is a small positive number
	c.Want = (total - reserve) / page * page

	limit, err := os.ReadFile(filepath.Join(cgroupRoot, WorkloadSlice, "memory.max")) // #nosec G304: as above
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return c, nil
	case err != nil:
		return c, fmt.Errorf("read the ceiling in force: %w", err)
	}
	c.Applied, c.Present = parseMemoryMax(string(limit)), true
	return c, nil
}

// ApplyWorkloadCeiling puts the ceiling in force and reports whether it had
// to write. A cgroup that already holds the value is left alone.
//
// The cgroup is created when no alloc has run since boot: the ceiling has to
// be there before the first one starts, not after. The value is read back,
// because the kernel is the authority on what it accepted and a ceiling that
// did not take must not be reported as one that did.
//
// Lowering `memory.max` below what the cgroup holds makes the kernel reclaim
// and, where it cannot, kill inside the cgroup. That is the ceiling working,
// on a node whose workloads already hold more than it allows them.
func ApplyWorkloadCeiling(cgroupRoot, procRoot string) (c WorkloadCeiling, changed bool, err error) {
	c, err = ReadWorkloadCeiling(cgroupRoot, procRoot)
	if err != nil || c.InForce() {
		return c, false, err
	}
	dir, err := ensureWorkloadCgroup(cgroupRoot)
	if err != nil {
		return c, false, err
	}
	path := filepath.Join(dir, "memory.max")
	// #nosec G306: a cgroup interface file; the mode is the kernel's
	if err := os.WriteFile(path, []byte(strconv.FormatUint(c.Want, 10)), 0o644); err != nil {
		return c, false, fmt.Errorf("write the ceiling: %w", err)
	}
	limit, err := os.ReadFile(path) // #nosec G304: the path written above
	if err != nil {
		return c, false, fmt.Errorf("read the ceiling back: %w", err)
	}
	c.Applied, c.Present = parseMemoryMax(string(limit)), true
	if !c.InForce() {
		return c, false, fmt.Errorf("wrote %d to %s and it holds %q", c.Want, path, strings.TrimSpace(string(limit)))
	}
	return c, true, nil
}

// ensureWorkloadCgroup creates the workload cgroup when no alloc has run
// since boot, and returns its path.
func ensureWorkloadCgroup(cgroupRoot string) (string, error) {
	dir := filepath.Join(cgroupRoot, WorkloadSlice)
	// #nosec G301: a cgroup directory; the kernel sets its mode, not this call
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create the workload cgroup: %w", err)
	}
	return dir, nil
}

// The swap limit (PRD §5.2.11, v1.136).
//
// `memory.max` counts RAM. On a node with swap, a cgroup at its ceiling is
// pushed to swap before anything in it is killed, so the ceiling bounds what
// workloads hold in RAM and not what they hold. `memory.swap.max = 0` closes
// that: the reserve is RAM, and so is the budget.
//
// The two slices get it from different hands for the reason the ceiling
// does. systemd manages kanea.slice, so `MemorySwapMax=0` in the unit is what
// holds there; the workload cgroup is runc's, so kanead writes the file.

// ErrNoSwapControl reports a cgroup with no `memory.swap.max`: a kernel built
// or booted without swap accounting. Whether that matters is the caller's to
// say, because on a node with no swap there is nothing to limit.
var ErrNoSwapControl = errors.New("the kernel offers no memory.swap.max for this cgroup")

// SwapBarred reports whether the cgroup's processes are barred from swap:
// its `memory.swap.max` holds 0. present is false when the cgroup does not
// exist, which is not an answer either way.
func SwapBarred(cgroupRoot, cgroup string) (barred, present bool, err error) {
	dir := filepath.Join(cgroupRoot, cgroup)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("read the swap limit: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "memory.swap.max")) // #nosec G304: a cgroup interface file under the given root
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, true, ErrNoSwapControl
	case err != nil:
		return false, true, fmt.Errorf("read the swap limit: %w", err)
	}
	return strings.TrimSpace(string(raw)) == "0", true, nil
}

// ApplyWorkloadSwapLimit bars the workload cgroup from swap and reports
// whether it had to write. Like the ceiling it is read back, and a cgroup
// that already holds 0 is left alone.
//
// It evicts nothing: pages already in swap stay there until they are read
// back, and from then on the cgroup's anonymous memory stays in RAM.
func ApplyWorkloadSwapLimit(cgroupRoot string) (changed bool, err error) {
	if _, err := ensureWorkloadCgroup(cgroupRoot); err != nil {
		return false, err
	}
	barred, _, err := SwapBarred(cgroupRoot, WorkloadSlice)
	if err != nil || barred {
		return false, err
	}
	path := filepath.Join(cgroupRoot, WorkloadSlice, "memory.swap.max")
	// #nosec G306: a cgroup interface file; the mode is the kernel's
	if err := os.WriteFile(path, []byte("0"), 0o644); err != nil {
		return false, fmt.Errorf("write the swap limit: %w", err)
	}
	barred, _, err = SwapBarred(cgroupRoot, WorkloadSlice)
	if err != nil {
		return false, err
	}
	if !barred {
		return false, fmt.Errorf("wrote 0 to %s and it did not take", path)
	}
	return true, nil
}

// SwapTotal reads `SwapTotal` from /proc/meminfo, in bytes. Zero is a node
// with no swap, which is an answer and not an error.
func SwapTotal(procRoot string) (uint64, error) {
	kib, err := meminfoKiB(procRoot, "SwapTotal")
	if err != nil {
		return 0, fmt.Errorf("read the node's swap: %w", err)
	}
	return kib * 1024, nil
}

// memTotal reads `MemTotal` from /proc/meminfo, in bytes.
func memTotal(procRoot string) (uint64, error) {
	kib, err := meminfoKiB(procRoot, "MemTotal")
	if err != nil {
		return 0, fmt.Errorf("read the node's memory: %w", err)
	}
	if kib == 0 {
		return 0, fmt.Errorf("read the node's memory: MemTotal is 0 in %s", filepath.Join(procRoot, "meminfo"))
	}
	return kib * 1024, nil
}

// meminfoKiB reads one field of /proc/meminfo, in the kibibytes it is
// written in.
func meminfoKiB(procRoot, field string) (kib uint64, err error) {
	path := filepath.Join(procRoot, "meminfo")
	file, err := os.Open(path) // #nosec G304: procfs, or a test fixture
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	scanner := bufio.NewScanner(io.LimitReader(file, maxMeminfo))
	for scanner.Scan() {
		value, found := strings.CutPrefix(scanner.Text(), field+":")
		if !found {
			continue
		}
		kib, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "kB")), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%s holds %q for %s", path, strings.TrimSpace(value), field)
		}
		return kib, nil
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("no %s in %s", field, path)
}
