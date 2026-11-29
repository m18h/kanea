package reconciler

import (
	"context"
	"fmt"
	"os"

	"github.com/m18h/kanea/internal/runtime"
)

// taskReader keys the task's own entry in a pendingOwners. An init step is
// keyed by its name, which R32 makes a DNS-1123 label, so it is never empty.
const taskReader = ""

// pendingOwners lists, per container of an alloc, the 0400 files written for a
// reader that declared no user (PRD §6.2 R3 and R35, v1.119).
//
// A declared user is known when the file is written, so the file is chowned
// there. An undeclared one is the image's own USER, which only the runtime can
// say, and only once it has built the container's spec. Until then the file
// stays the daemon's: unreadable by anything inside the container that is not
// root.
type pendingOwners map[string][]string

func (p *pendingOwners) add(reader string, paths ...string) {
	if len(paths) == 0 {
		return
	}
	if *p == nil {
		*p = pendingOwners{}
	}
	(*p)[reader] = append((*p)[reader], paths...)
}

// claimFiles hands a created container the files that were waiting for its
// user, and names the phase a failure belongs to.
//
// It runs between Create and Start, which is the only window that works:
// before Create nothing has resolved the image's USER, and after Start the
// workload has already tried to read its credentials. The files are chowned in
// place, so the binds the container already holds see the new owner.
//
// The user is read back from the container rather than resolved here. What
// the runtime wrote into the spec is what the kernel runs, so the owner and
// the reader cannot disagree; resolving the image's USER a second time would
// be a second answer, and it would be this package reading a file out of an
// image to decide a uid, which R23 refuses.
//
// A container with nothing pending costs no runtime call: that is every
// container with a user block, and every one that references no secret.
func (r *Reconciler) claimFiles(
	ctx context.Context, project, id, reader string, sec allocSecrets, files allocFiles,
) (applyPhase, error) {
	secretPaths, filePaths := sec.pending[reader], files.pending[reader]
	if len(secretPaths)+len(filePaths) == 0 {
		return applyPhase{}, nil
	}
	user, err := r.driver.ProcessUser(ctx, project, id)
	if err != nil {
		return phaseCreate, fmt.Errorf("read the user %s runs as: %w", id, err)
	}
	// The daemon wrote them and the daemon is root: already the owner.
	if user.UID == 0 && user.GID == 0 {
		return applyPhase{}, nil
	}
	if err := chownAll(secretPaths, user); err != nil {
		return phaseSecrets, err
	}
	if err := chownAll(filePaths, user); err != nil {
		return phaseFiles, err
	}
	return applyPhase{}, nil
}

// chownAll gives each file to user. The error carries the path, which names a
// secret and never holds one.
func chownAll(paths []string, user runtime.User) error {
	for _, path := range paths {
		if err := os.Chown(path, int(user.UID), int(user.GID)); err != nil {
			return fmt.Errorf("give the file to %d:%d, the user its image runs as: %w",
				user.UID, user.GID, err)
		}
	}
	return nil
}
