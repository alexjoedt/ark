package arkdocker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"
)

// restartTimeout bounds the restart after an operation: the start of every
// stopped container and the wait until each runs again.
const restartTimeout = time.Minute

// restartPoll is how often the wait after a start asks for the state.
const restartPoll = 500 * time.Millisecond

// stopSlack is what a stop cut by the caller gets beyond the stop timeout
// to end: the daemon kills the container when the timeout is over.
const stopSlack = 10 * time.Second

// lineError is [errors.Join] on one line. The CLI prints an error as one line
// and hands it to a hook in ARK_ERROR, where a second line gets lost.
type lineError struct{ errs []error }

func (e *lineError) Error() string {
	parts := make([]string, len(e.errs))
	for i, err := range e.errs {
		parts[i] = err.Error()
	}
	return strings.Join(parts, "; ")
}

func (e *lineError) Unwrap() []error { return e.errs }

// joinLine joins the non-nil errors into one whose text is a single line.
func joinLine(errs ...error) error {
	var set []error
	for _, err := range errs {
		if err != nil {
			set = append(set, err)
		}
	}
	switch len(set) {
	case 0:
		return nil
	case 1:
		return set[0]
	}
	return &lineError{set}
}

// withContainersStopped finds the containers that use the volume, stops the
// running ones, runs fn with all of them, and starts the stopped ones again.
// WithoutStop leaves them running, the lookup still happens. A container
// that does not come back is joined to fn's error.
func (e *Engine) withContainersStopped(
	ctx context.Context,
	volume string,
	fn func(ctrs []ContainerInfo) error,
) (err error) {
	found, err := e.docker.FindContainersUsingVolume(ctx, volume)
	if err != nil {
		return err
	}
	ctrs, err := e.docker.inspectContainers(ctx, found)
	if err != nil {
		return err
	}
	if e.config.SkipStop {
		e.logger.InfoContext(ctx, "leaving containers running", "volume", volume)
		return fn(ctrs)
	}

	running := runningContainers(ctrs)
	if len(running) == 0 {
		return fn(ctrs)
	}

	e.docker.markAutoRemove(ctx, running)

	// Deferred before stopping: when one stop fails, the ones that did stop
	// still come back. Starting a running container is a no-op.
	defer func() { err = joinLine(err, e.restartContainers(running)) }()
	if err := e.docker.stopContainers(ctx, running, e.config.StopTimeout); err != nil {
		return err
	}
	return fn(ctrs)
}

// restartContainers starts the containers again and waits until they run,
// under a context of its own, so a cancelled caller still gets its
// containers back. It returns every container that failed to start or was
// not running when the restart timeout ended.
func (e *Engine) restartContainers(ctrs []ContainerInfo) error {
	ctx, cancel := context.WithTimeout(context.Background(), e.docker.restartTimeout)
	defer cancel()
	started, err := e.docker.startContainers(ctx, ctrs)
	return joinLine(err, e.docker.waitRunning(ctx, started))
}

// runningContainers keeps the containers that are running.
func runningContainers(ctrs []ContainerInfo) []ContainerInfo {
	var running []ContainerInfo
	for _, ctr := range ctrs {
		if ctr.State == string(container.StateRunning) {
			running = append(running, ctr)
		}
	}
	return running
}

// markAutoRemove notes the containers Docker removes when they stop (docker
// run --rm), so a start that fails afterwards can say why. A failed inspect
// leaves the plain start error.
func (c *Client) markAutoRemove(ctx context.Context, ctrs []ContainerInfo) {
	for i := range ctrs {
		resp, err := c.cli.ContainerInspect(ctx, ctrs[i].ID, dockerclient.ContainerInspectOptions{})
		if err == nil && resp.Container.HostConfig != nil {
			ctrs[i].autoRemove = resp.Container.HostConfig.AutoRemove
		}
	}
}

// stopContainers stops every container in the list, compose managed ones
// individually like the rest. It keeps going after a failure and reports
// them all. Once the context has ended no further stop is sent, and the one
// it cut is waited for: see awaitStop.
func (c *Client) stopContainers(ctx context.Context, ctrs []ContainerInfo, timeout time.Duration) error {
	secs := stopSeconds(timeout)
	timeout = time.Duration(secs) * time.Second
	c.logger.InfoContext(ctx, "stopping containers", "count", len(ctrs))

	var errs []error
	for _, ctr := range ctrs {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("arkdocker: stop %s: %w", ctr.Name, err))
			continue
		}
		if _, err := c.cli.ContainerStop(ctx, ctr.ID, dockerclient.ContainerStopOptions{Timeout: &secs}); err != nil {
			errs = append(errs, fmt.Errorf("arkdocker: stop %s: %w", ctr.Name, err))
			if ctx.Err() != nil {
				c.awaitStop(ctr, timeout)
			}
			continue
		}
		c.logger.InfoContext(ctx, "container stopped", "container", ctr.Name)
	}
	return joinLine(errs...)
}

// stopSeconds is the stop timeout the daemon takes, in whole seconds. A
// fraction rounds up: truncating 500ms to 0 would kill the container at once.
// The cap keeps a "no limit" duration inside what a [time.Duration] holds, here
// and in the daemon, once the seconds are multiplied out again.
func stopSeconds(timeout time.Duration) int {
	secs := timeout / time.Second
	if timeout%time.Second > 0 {
		secs++
	}
	return int(min(secs, math.MaxInt32))
}

// awaitStop waits until a container whose stop request the caller's context
// cut is down. The daemon carries such a stop out all the same, and a start
// sent before it ends does nothing: the container would go down afterwards
// and stay down. The wait is passive and has a context of its own.
func (c *Client) awaitStop(ctr ContainerInfo, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout+c.stopSlack)
	defer cancel()
	wait := c.cli.ContainerWait(
		ctx,
		ctr.ID,
		dockerclient.ContainerWaitOptions{Condition: container.WaitConditionNotRunning},
	)
	select {
	case err := <-wait.Error:
		if err != nil {
			c.logger.WarnContext(ctx, "cut stop not awaited", "container", ctr.Name, "error", err)
		}
	case <-wait.Result:
	}
}

// startContainers starts every container in the list and returns the ones
// that started. It keeps going after a failure and reports them all.
func (c *Client) startContainers(ctx context.Context, ctrs []ContainerInfo) ([]ContainerInfo, error) {
	c.logger.InfoContext(ctx, "starting containers", "count", len(ctrs))

	var started []ContainerInfo
	var errs []error
	for _, ctr := range ctrs {
		_, err := c.cli.ContainerStart(ctx, ctr.ID, dockerclient.ContainerStartOptions{})
		switch {
		case err != nil && ctr.autoRemove:
			errs = append(errs, fmt.Errorf(
				"arkdocker: start %s: created with --rm, Docker removed it when it stopped: %w", ctr.Name, err))
		case err != nil:
			errs = append(errs, fmt.Errorf("arkdocker: start %s: %w", ctr.Name, err))
		default:
			started = append(started, ctr)
			c.logger.InfoContext(ctx, "container started", "container", ctr.Name)
		}
	}
	return started, joinLine(errs...)
}

// awaited is a started container waitRunning still polls.
type awaited struct {
	ctr       ContainerInfo
	running   bool   // the last poll saw it running
	startedAt string // State.StartedAt of that poll
	last      error  // why the last poll did not count, nil when it ran
}

// waitRunning polls until every container is back or the context ends. A
// container is back when two polls in a row see it running since the same
// start: one that dies and is started again by its restart policy does not
// pass in between. One that exited, is dead or is gone fails at once and
// leaves the others waited for. An inspect that fails for another reason is
// tried again at the next poll.
func (c *Client) waitRunning(ctx context.Context, ctrs []ContainerInfo) error {
	ticker := time.NewTicker(c.restartPoll)
	defer ticker.Stop()

	pending := make([]*awaited, len(ctrs))
	for i, ctr := range ctrs {
		pending[i] = &awaited{ctr: ctr}
	}
	var errs []error
	for {
		var still []*awaited
		for _, a := range pending {
			back, err := c.pollRunning(ctx, a)
			if err != nil {
				errs = append(errs, err)
			} else if !back {
				still = append(still, a)
			}
		}
		if pending = still; len(pending) == 0 {
			return joinLine(errs...)
		}
		select {
		case <-ctx.Done():
			for _, a := range pending {
				err := ctx.Err()
				if a.last != nil {
					err = fmt.Errorf("%w: %w", a.last, err)
				}
				errs = append(errs, fmt.Errorf("arkdocker: %s is not running: %w", a.ctr.Name, err))
			}
			return joinLine(errs...)
		case <-ticker.C:
		}
	}
}

// pollRunning inspects a once. It reports whether the container is back, or
// the error that ends the wait for it.
func (c *Client) pollRunning(ctx context.Context, a *awaited) (back bool, _ error) {
	resp, err := c.cli.ContainerInspect(ctx, a.ctr.ID, dockerclient.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return false, fmt.Errorf("arkdocker: %s is gone after the start: %w", a.ctr.Name, err)
	}
	if err != nil {
		// cut by the end of the wait: what the poll before saw stands
		if ctx.Err() == nil {
			a.running, a.last = false, fmt.Errorf("inspect: %w", err)
		}
		return false, nil
	}

	state := resp.Container.State
	if state.Status == container.StateExited || state.Status == container.StateDead {
		return false, fmt.Errorf("arkdocker: %s %s with code %d after the start",
			a.ctr.Name, state.Status, state.ExitCode)
	}
	if state.Status != container.StateRunning {
		a.running, a.last = false, fmt.Errorf("status %s", state.Status)
		return false, nil
	}
	if a.running && a.startedAt == state.StartedAt {
		return true, nil
	}
	a.last = nil
	if a.running {
		a.last = errors.New("it keeps restarting")
	}
	a.running, a.startedAt = true, state.StartedAt
	return false, nil
}
