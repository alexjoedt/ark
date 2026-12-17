package arkprofile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// HookEnv is what the hooks of one command run see.
type HookEnv struct {
	// Dir is the working directory of every hook, normally the directory of
	// the profile file.
	Dir string
	// Profile and Command are passed as ARK_PROFILE and ARK_COMMAND, such as
	// "docs" and "backup".
	Profile, Command string
	// Output receives stdout and stderr of every hook; nil discards them.
	Output io.Writer
	// Secrets names further variables that hold a secret, such as the one a
	// profile's password-env points at. A hook does not see them.
	Secrets []string
}

// HookError is the error of a failed hook. When a step's own error and a
// hook's error come back together, [errors.As] finds the hook by Name.
type HookError struct {
	// Name is the key of the hook, such as "run-before".
	Name string
	Err  error
}

// Error returns the hook name followed by the hook's error.
func (e *HookError) Error() string { return e.Name + ": " + e.Err.Error() }

// Unwrap returns the hook's error.
func (e *HookError) Unwrap() error { return e.Err }

// Run calls fn between the hooks. It runs run-before, then fn, then
// run-after when both succeeded, or run-after-fail when one of them failed,
// then run-finally in every case. A failing run-before skips fn. Each hook is
// a shell command run with sh -c in env.Dir, with ARK_PROFILE and
// ARK_COMMAND set and, for run-after-fail, ARK_ERROR holding the error text.
// The rest of the environment is passed on, except the variables that hold a
// secret: ARK_PASSWORD, ARK_NEW_PASSWORD, ARK_SFTP_PASSWORD,
// ARK_SFTP_KEY_PASSPHRASE, ARK_REST_TOKEN and those in env.Secrets. A hook that calls ark
// itself names the password through ARK_PASSWORD_FILE, ARK_PASSWORD_COMMAND
// or -P $ARK_PROFILE of a profile with password-file, which carry no secret,
// and reaches an sftp repository through ssh-agent or a key without a
// passphrase; the sftp secrets have no file or command form. The same holds
// for the token of a rest repository.
//
// The result joins the errors of fn and of the hooks, each hook as a
// [*HookError]. A failing run-after leaves fn's work done: the error is the
// hook's alone. Hooks have no timeout of their own. Cancelling ctx kills a
// running run-before or run-after and its children; run-after-fail and
// run-finally are the cleanup and run to their end even after a cancel, so a
// caller that must stop a hanging cleanup exits the process. A child a hook
// leaves in the background keeps the hook's output only when Output is nil or
// an [*os.File]; any other writer stops receiving a second after the hook exits.
func (h Hooks) Run(ctx context.Context, env HookEnv, fn func(context.Context) error) error {
	var stepErr error
	if err := h.run(ctx, env, "run-before", h.RunBefore, ""); err != nil {
		stepErr = err
	} else {
		stepErr = fn(ctx)
	}

	cleanup := context.WithoutCancel(ctx)
	var errs []error
	if stepErr != nil {
		errs = append(errs, stepErr)
		if err := h.run(cleanup, env, "run-after-fail", h.RunAfterFail, stepErr.Error()); err != nil {
			errs = append(errs, err)
		}
	} else if err := h.run(ctx, env, "run-after", h.RunAfter, ""); err != nil {
		errs = append(errs, err)
	}
	if err := h.run(cleanup, env, "run-finally", h.RunFinally, ""); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// secretVars are the variables that hold a secret itself. A hook does not see
// them, whether they came from the shell or from --env-file.
var secretVars = []string{
	"ARK_PASSWORD", "ARK_NEW_PASSWORD", "ARK_SFTP_PASSWORD", "ARK_SFTP_KEY_PASSPHRASE", "ARK_REST_TOKEN",
}

// hookEnviron is the process environment without the secretVars and the
// further secrets.
func hookEnviron(secrets []string) []string {
	env := os.Environ()
	return slices.DeleteFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(secretVars, name) || slices.Contains(secrets, name)
	})
}

func (h Hooks) run(ctx context.Context, env HookEnv, name, script, errText string) error {
	if script == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Dir = env.Dir
	cmd.Env = append(hookEnviron(env.Secrets), "ARK_PROFILE="+env.Profile, "ARK_COMMAND="+env.Command)
	if name == "run-after-fail" {
		cmd.Env = append(cmd.Env, "ARK_ERROR="+errText)
	}
	cmd.Stdout, cmd.Stderr = env.Output, env.Output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	killed := false
	cmd.Cancel = func() error {
		killed = true
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return nil
	case killed:
		err = fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return &HookError{Name: name, Err: err}
}
