package arkdocker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dockerclient "github.com/moby/moby/client"

	ark "github.com/alexjoedt/ark"
)

// DefaultHelperImage is the image the helper containers run. Backup and
// restore move data through the daemon's archive endpoint, so the image only
// runs the shell and the find that empty a volume before a restore.
const DefaultHelperImage = "busybox:stable"

// containerTimeout bounds every daemon call around a stream: the helper
// image pull, the container creates, the clear and probe containers and
// their waits. The archive stream itself runs as long as the volume needs,
// under the caller's context alone.
const containerTimeout = 30 * time.Minute

// cleanupTimeout bounds a container stop or removal after the work is over.
// They run off the caller's context, which may be cancelled by then, so
// without a bound a daemon that stopped answering would keep a cancelled
// call from returning.
const cleanupTimeout = time.Minute

// volumeStream is the tar stream of a volume. Close removes the helper
// container behind it, so a caller that returns after Close leaves nothing
// behind.
type volumeStream struct {
	io.ReadCloser
	cleanup func()
}

func (s *volumeStream) Close() error {
	err := s.ReadCloser.Close()
	s.cleanup()
	return err
}

// streamVolume creates a helper container with the volume mounted read only
// and returns the daemon's tar archive of the mount, entries rooted at
// "data/". The container never starts: the archive endpoint streams far
// faster than the stdout of a container running tar, which goes through the
// attach stream. The caller reads and closes the stream; the container is
// removed on Close.
func (c *Client) streamVolume(ctx context.Context, volume string) (io.ReadCloser, error) {
	logger := c.logger.With("volume", volume)
	logger.InfoContext(ctx, "starting streaming backup")

	setupCtx, cancelSetup := context.WithTimeout(ctx, c.timeout)
	defer cancelSetup()

	if err := c.ensureHelperImage(setupCtx); err != nil {
		return nil, err
	}

	hostConfig := &container.HostConfig{
		Mounts: []mount.Mount{{
			Type:     mount.TypeVolume,
			Source:   volume,
			Target:   "/data",
			ReadOnly: true,
		}},
	}
	resp, err := c.cli.ContainerCreate(
		setupCtx,
		dockerclient.ContainerCreateOptions{Config: c.helperConfig("true"), HostConfig: hostConfig},
	)
	if err != nil {
		return nil, fmt.Errorf("arkdocker: failed to create stream container: %w", err)
	}
	containerID := resp.ID
	// The body outlives this call, so the stream gets a context of its own
	// that only the caller or Close cancels.
	ctx, cancel := context.WithCancel(ctx)
	cleanup := func() {
		c.removeContainer(containerID)
		cancel()
	}

	res, err := c.cli.CopyFromContainer(ctx, containerID, dockerclient.CopyFromContainerOptions{SourcePath: "/data"})
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("arkdocker: failed to read volume archive: %w", err)
	}
	logger.InfoContext(ctx, "volume archive stream opened", "container_id", containerID[:12])

	return &volumeStream{ReadCloser: res.Content, cleanup: cleanup}, nil
}

// volumeMount mounts the volume read-write at /data.
func volumeMount(volume string) *container.HostConfig {
	return &container.HostConfig{
		Mounts: []mount.Mount{{
			Type:   mount.TypeVolume,
			Source: volume,
			Target: "/data",
		}},
	}
}

// maxOutputLen bounds what an error quotes of a helper container's output.
const maxOutputLen = 200

// clearScript empties the volume at /data. find walks it itself: a glob
// handed to rm exceeds the argument limit in a volume with very many
// entries. The exit status is whether the volume is empty afterwards,
// whatever find makes of a removal that failed.
const clearScript = `find /data -mindepth 1 -delete; [ -z "$(ls -A /data)" ]`

// errExited is a helper container that ran and exited non-zero.
var errExited = errors.New("exited")

// clearVolume removes everything the volume holds. When the helper ran and
// could not remove it all, the rest is gone all the same and the error says
// so.
func (c *Client) clearVolume(ctx context.Context, volume string) error {
	logger := c.logger.With("volume", volume)
	logger.InfoContext(ctx, "starting streaming restore")

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	if err := c.ensureHelperImage(ctx); err != nil {
		return err
	}

	cleanupConfig := c.helperConfig("sh", "-c", clearScript)
	if _, err := c.runContainer(ctx, cleanupConfig, volumeMount(volume)); err != nil {
		if errors.Is(err, errExited) {
			return fmt.Errorf(
				"arkdocker: could not clear volume %s, it is incomplete: "+
					"only what could not be removed is left and nothing was restored into it: %w", volume, err)
		}
		return fmt.Errorf("arkdocker: could not clear volume %s: %w", volume, err)
	}
	logger.InfoContext(ctx, "volume cleanup completed")
	return nil
}

// extractVolume has the daemon extract the uncompressed tar stream r into
// the volume through the archive endpoint of a helper container that never
// starts. Entries are relative to the volume root.
func (c *Client) extractVolume(ctx context.Context, volume string, r io.Reader) error {
	logger := c.logger.With("volume", volume)

	setupCtx, cancelSetup := context.WithTimeout(ctx, c.timeout)
	defer cancelSetup()

	resp, err := c.cli.ContainerCreate(
		setupCtx,
		dockerclient.ContainerCreateOptions{Config: c.helperConfig("true"), HostConfig: volumeMount(volume)},
	)
	if err != nil {
		return fmt.Errorf("arkdocker: failed to create restore container: %w", err)
	}
	defer c.removeContainer(resp.ID)

	// CopyUIDGID stays false: it would chown every entry to the container
	// user instead of keeping the owners the tar headers carry.
	if _, err := c.cli.CopyToContainer(ctx, resp.ID, dockerclient.CopyToContainerOptions{
		DestinationPath: "/data",
		Content:         r,
	}); err != nil {
		return fmt.Errorf("arkdocker: failed to write tar stream to volume: %w", err)
	}

	logger.InfoContext(ctx, "streaming restore completed")
	return nil
}

// setVolumeRoot gives the root directory of the volume the owner, mode and
// mtime of root. The daemon sets them from a directory entry named after the
// mount point, extracted into the directory above it: an entry "./" extracted
// into the mount point itself is passed over.
func (c *Client) setVolumeRoot(ctx context.Context, volume string, root ark.FileInfo) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.cli.ContainerCreate(
		ctx,
		dockerclient.ContainerCreateOptions{Config: c.helperConfig("true"), HostConfig: volumeMount(volume)},
	)
	if err != nil {
		return fmt.Errorf("arkdocker: failed to create the container that sets the root of volume %s: %w", volume, err)
	}
	defer c.removeContainer(resp.ID)

	root.Path = "data"
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(fileInfoToTarHeader(root)); err != nil {
		return fmt.Errorf("arkdocker: root header: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("arkdocker: root archive: %w", err)
	}
	if _, err := c.cli.CopyToContainer(ctx, resp.ID, dockerclient.CopyToContainerOptions{
		DestinationPath: "/",
		Content:         &archive,
	}); err != nil {
		return fmt.Errorf("arkdocker: failed to set owner, mode and mtime of the root of volume %s: %w", volume, err)
	}
	return nil
}

// specialFiles reports which of fifo, character device and block device the
// daemon creates in the volume. It extracts one of each through the archive
// endpoint, the way a restore does, and looks for it afterwards: a daemon in
// a user namespace leaves out a node it may not create without an error, and
// a filesystem that cannot hold one fails the extraction. The probe entries
// are removed again, so the volume must not be cleared concurrently.
func (c *Client) specialFiles(ctx context.Context, volume string) (map[ark.FileType]bool, error) {
	logger := c.logger.With("volume", volume)

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	resp, err := c.cli.ContainerCreate(
		ctx,
		dockerclient.ContainerCreateOptions{Config: c.helperConfig("true"), HostConfig: volumeMount(volume)},
	)
	if err != nil {
		return nil, fmt.Errorf("arkdocker: failed to create probe container: %w", err)
	}
	defer c.removeContainer(resp.ID)

	// A random name keeps the probe off the entries the restore writes.
	var suffix [8]byte
	_, _ = rand.Read(suffix[:])
	prefix := ".ark-probe-" + hex.EncodeToString(suffix[:]) + "-"

	// Mode 0 on each; the block device 0,0 names no driver.
	probes := []ark.FileInfo{
		{Type: ark.FileTypeFifo},
		{Type: ark.FileTypeCharDevice, DevMajor: 1, DevMinor: 3},
		{Type: ark.FileTypeBlockDevice},
	}
	takes := make(map[ark.FileType]bool, len(probes))
	remove := []string{"rm", "-f"}
	for _, probe := range probes {
		probe.Path = prefix + string(probe.Type)
		remove = append(remove, "/data/"+probe.Path)

		var archive bytes.Buffer
		tw := tar.NewWriter(&archive)
		if err := tw.WriteHeader(fileInfoToTarHeader(probe)); err != nil {
			return nil, fmt.Errorf("arkdocker: probe header: %w", err)
		}
		if err := tw.Close(); err != nil {
			return nil, fmt.Errorf("arkdocker: probe archive: %w", err)
		}
		if _, err := c.cli.CopyToContainer(ctx, resp.ID, dockerclient.CopyToContainerOptions{
			DestinationPath: "/data",
			Content:         &archive,
		}); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			logger.InfoContext(ctx, "volume refuses a special file", "type", probe.Type, "error", err)
			continue
		}
		stat := dockerclient.ContainerStatPathOptions{Path: "/data/" + probe.Path}
		_, err := c.cli.ContainerStatPath(ctx, resp.ID, stat)
		takes[probe.Type] = err == nil
	}
	if _, err := c.runContainer(ctx, c.helperConfig(remove...), volumeMount(volume)); err != nil {
		return nil, fmt.Errorf("arkdocker: failed to remove the probe entries: %w", err)
	}
	return takes, nil
}

// ensureHelperImage pulls the helper image when it is not present locally.
func (c *Client) ensureHelperImage(ctx context.Context) error {
	if _, err := c.cli.ImageInspect(ctx, c.helperImage); err == nil {
		return nil
	}
	c.logger.InfoContext(ctx, "pulling helper image", "image", c.helperImage)
	reader, err := c.cli.ImagePull(ctx, c.helperImage, dockerclient.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("arkdocker: failed to pull image %s: %w", c.helperImage, err)
	}
	defer reader.Close()
	if err := reader.Wait(ctx); err != nil {
		return fmt.Errorf("arkdocker: failed to pull image %s: %w", c.helperImage, err)
	}
	return nil
}

// runContainer creates and starts a container, waits for it to exit and
// removes it. It returns the container's combined output. The removal is
// explicit rather than AutoRemove, which lets go of the volume only after
// the daemon gets around to it. The caller puts the package prefix and what
// the container was for in front of an error.
func (c *Client) runContainer(
	ctx context.Context,
	cfg *container.Config,
	hostCfg *container.HostConfig,
) (string, error) {
	resp, err := c.cli.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg})
	if err != nil {
		return "", fmt.Errorf("failed to create container: %w", err)
	}
	containerID := resp.ID
	defer c.removeContainer(containerID)

	if _, err := c.cli.ContainerStart(ctx, containerID, dockerclient.ContainerStartOptions{}); err != nil {
		return "", fmt.Errorf("failed to start container: %w", err)
	}
	c.logger.InfoContext(ctx, "container started", "id", containerID[:12])

	if err := c.waitContainer(ctx, containerID, c.logger); err != nil {
		return "", fmt.Errorf("container: %w", err)
	}
	out, err := c.containerLogs(ctx, containerID)
	if err != nil {
		return "", fmt.Errorf("container: %w", err)
	}
	return out, nil
}

// waitContainer blocks until the container stops. A non-zero exit is an
// errExited carrying the first line of the container's output; the whole
// output is written to the log.
func (c *Client) waitContainer(ctx context.Context, containerID string, logger *slog.Logger) error {
	wait := c.cli.ContainerWait(
		ctx,
		containerID,
		dockerclient.ContainerWaitOptions{Condition: container.WaitConditionNotRunning},
	)
	select {
	case err := <-wait.Error:
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		return nil
	case status := <-wait.Result:
		if status.StatusCode != 0 {
			if logs, err := c.containerLogs(ctx, containerID); err == nil && strings.TrimSpace(logs) != "" {
				logger.ErrorContext(ctx, "container failed", "logs", logs)
				return fmt.Errorf("%w with status %d: %s", errExited, status.StatusCode, firstLine(logs))
			}
			return fmt.Errorf("%w with status %d", errExited, status.StatusCode)
		}
		return nil
	case <-ctx.Done():
		stopCtx, cancel := c.cleanupContext()
		defer cancel()
		_, _ = c.cli.ContainerStop(stopCtx, containerID, dockerclient.ContainerStopOptions{})
		return fmt.Errorf("timed out: %w", ctx.Err())
	}
}

// firstLine is the first line of a helper container's output, cut to
// maxOutputLen: an error stays one bounded line for the CLI and ARK_ERROR,
// whatever the container wrote.
func firstLine(out string) string {
	line, rest, _ := strings.Cut(strings.TrimSpace(out), "\n")
	line = strings.TrimSpace(line)
	cut := len(line) > maxOutputLen
	if cut {
		line = strings.ToValidUTF8(line[:maxOutputLen], "")
	}
	if cut || rest != "" {
		line += " ... (more in the log)"
	}
	return line
}

// removeContainer force removes a container, best effort, off the caller's context.
func (c *Client) removeContainer(containerID string) {
	ctx, cancel := c.cleanupContext()
	defer cancel()
	_, _ = c.cli.ContainerRemove(ctx, containerID, dockerclient.ContainerRemoveOptions{Force: true})
}

// cleanupContext is the context of a cleanup call. A shortened container
// timeout shortens it too.
func (c *Client) cleanupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), min(c.timeout, cleanupTimeout))
}

// containerLogs returns the combined stdout and stderr of a container.
func (c *Client) containerLogs(ctx context.Context, containerID string) (string, error) {
	reader, err := c.cli.ContainerLogs(
		ctx,
		containerID,
		dockerclient.ContainerLogsOptions{ShowStdout: true, ShowStderr: true},
	)
	if err != nil {
		return "", fmt.Errorf("logs: %w", err)
	}
	defer reader.Close()

	var out bytes.Buffer
	if _, err := stdcopy.StdCopy(&out, &out, reader); err != nil {
		return "", fmt.Errorf("logs: %w", err)
	}
	return out.String(), nil
}
