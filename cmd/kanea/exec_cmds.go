package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/m18h/kanea/internal/api"
	"github.com/m18h/kanea/internal/reconciler"
)

// runExec is `kanea exec` (PRD §16.2): a debug shell inside a running alloc.
//
// Admin-only and audited, and both of those are the daemon's doing rather than
// this command's: the route is marked mutating, so the same wrapper that
// guards every other mutation guards this one, and the audit entry records the
// command that was asked for whether or not the session established.
func runExec(args []string) error { return runAttach(args, false) }

// runDebug is `kanea debug` (PRD §16.2, v1.120): the same session in a debug
// container beside the task, for an image that carries nothing to exec.
func runDebug(args []string) error { return runAttach(args, true) }

// runAttach is both commands. They differ in where the command runs and in
// one default: a debug session with no command is a shell with a terminal,
// because that is the only thing asking for one with no command can mean.
func runAttach(args []string, debug bool) error {
	name := "exec"
	if debug {
		name = "debug"
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	ep := endpointFlags(fs)
	project := fs.String("project", "", "project name")
	alloc := fs.String("alloc", "", "alloc id (default: the first running alloc of the service)")
	user := fs.String("user", "", "numeric uid to run as (default: the workload's own)")
	interactive := fs.Bool("it", false, "allocate a terminal and forward stdin (a shell needs this)")
	image := new(string)
	if debug {
		image = fs.String("image", "", "debug image (default: debug { image } in the node's kanea.hcl)")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	var (
		service string
		command []string
		err     error
	)
	tty := *interactive
	if debug {
		service, command, err = splitDebugArgs(fs.Args())
		if err == nil && command == nil {
			command, tty = []string{"sh"}, true
		}
	} else {
		service, command, err = splitExecArgs(fs.Args())
	}
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	client, err := ep.client()
	if err != nil {
		return err
	}

	// The service resolves like every other service-targeting command
	// (v1.56). Before this, a bare name with no --project scanned allocs
	// across every project and then met the server's 400: the resolver
	// answers with the right project, or with the ambiguity, up front.
	services, err := client.Services(ctx)
	if err != nil {
		return err
	}
	svc, err := findService(services, *project, service)
	if err != nil {
		return err
	}

	target := *alloc
	if target == "" {
		target, err = pickAlloc(ctx, client, svc.Project, svc.Service)
		if err != nil {
			return err
		}
	}

	code, err := client.Exec(ctx, api.ExecOptions{
		Project: svc.Project, Alloc: target, Command: command,
		TTY: tty, User: *user, Debug: debug, Image: *image,
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	})
	if err != nil {
		return err
	}
	if code != 0 {
		// The remote exit code is this command's exit code, so `kanea exec … --
		// test -f /x` is usable in a script. It is not an error to report on top
		// of, which would print a message over a program's own output.
		return &exitCodeError{code: int(code)}
	}
	return nil
}

// splitDebugArgs is splitExecArgs for `kanea debug`, where the command is
// optional: a nil command asks the caller for a shell. The `--` rule is the
// same, for the same reason.
func splitDebugArgs(args []string) (service string, command []string, err error) {
	if len(args) == 0 {
		return "", nil, errors.New(
			"usage: kanea debug [--project P] [--image REF] [-it] <[project/]service> [-- <command> [args…]]")
	}
	service = args[0]
	rest := args[1:]
	if len(rest) == 0 {
		return service, nil, nil
	}
	if rest[0] != "--" {
		return "", nil, fmt.Errorf(
			"put the command after `--`, so its flags are not read as kanea's: "+
				"kanea debug %s -- %s", service, strings.Join(rest, " "))
	}
	command = rest[1:]
	if len(command) == 0 {
		return "", nil, errors.New("nothing after `--`")
	}
	return service, command, nil
}

// splitExecArgs separates the service from the command after `--`.
//
// The separator is required. Without it, `kanea exec web ls -la` is ambiguous
// (`-la` could be a flag of kanea's) and guessing produces the failure where a
// flag meant for the remote command is silently eaten here.
func splitExecArgs(args []string) (service string, command []string, err error) {
	if len(args) == 0 {
		return "", nil, errors.New("usage: kanea exec [--project P] [-it] <[project/]service> -- <command> [args…]")
	}
	service = args[0]
	rest := args[1:]
	if len(rest) == 0 {
		return "", nil, fmt.Errorf(
			"no command given: kanea exec %s -- /bin/sh", service)
	}
	if rest[0] != "--" {
		return "", nil, fmt.Errorf(
			"put the command after `--`, so its flags are not read as kanea's: "+
				"kanea exec %s -- %s", service, strings.Join(rest, " "))
	}
	command = rest[1:]
	if len(command) == 0 {
		return "", nil, errors.New("nothing after `--`")
	}
	return service, command, nil
}

// pickAlloc chooses a running alloc of a service.
//
// Deterministic (the lowest index that is running) rather than arbitrary. An
// operator who runs the same command twice and lands in two different
// containers has been given a debugging tool that lies about what it is
// showing them.
func pickAlloc(ctx context.Context, client *api.Client, project, service string) (string, error) {
	allocs, err := client.Allocs(ctx, project, service)
	if err != nil {
		return "", err
	}

	best := reconciler.AllocRecord{Index: -1}
	for _, alloc := range allocs {
		if alloc.State != reconciler.AllocRunning {
			continue
		}
		if best.Index < 0 || alloc.Index < best.Index {
			best = alloc
		}
	}
	if best.Index < 0 {
		// The caller resolved the service (findService), so the label is
		// always fully qualified.
		if len(allocs) == 0 {
			return "", fmt.Errorf("no allocs for %s/%s; is it running?", project, service)
		}
		return "", fmt.Errorf("no running alloc for %s/%s (%d exist but none are running): "+
			"`kanea ps` shows why", project, service, len(allocs))
	}
	return best.ID, nil
}

// exitCodeError carries a remote exit code out to main without a message.
type exitCodeError struct{ code int }

func (e *exitCodeError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

// ExitCode reports the status this process should exit with.
func (e *exitCodeError) ExitCode() int { return e.code }
