// Package arkdocker backs up Docker volumes through an ark.Repository.
//
// Engine stops the containers that use a volume, streams the volume through
// the repository and starts them again. NewVolumeSource and NewVolumeSink
// expose the same streams for callers that compose with ark.Repository
// directly. Client answers volume and container queries.
package arkdocker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	ark "github.com/alexjoedt/ark"
)

// engineConfig holds Engine configuration.
type engineConfig struct {
	// DockerHost overrides the Docker daemon socket address.
	// Empty string means use DOCKER_HOST env var or the default Unix socket.
	DockerHost string

	// StopTimeout is how long to wait for containers to stop gracefully.
	// Zero means 30 seconds. The daemon counts whole seconds, so a fraction
	// rounds up. The restart afterwards has a minute of its own.
	StopTimeout time.Duration

	// SkipStop leaves the containers that use the volume running.
	SkipStop bool

	// HelperImage runs the helper containers. Empty means DefaultHelperImage.
	HelperImage string
}

// Engine orchestrates Docker container lifecycle and delegates actual
// backup/restore operations to an [ark.Repository]. It is safe for concurrent
// use: operations on one volume run one after another. Close closes its
// Docker client and leaves the Repository to the caller.
type Engine struct {
	repo   *ark.Repository
	docker *Client
	config engineConfig
	logger *slog.Logger

	// volumeLocks prevents concurrent backup/restore of the same volume.
	muVolumes sync.Mutex
	volumes   map[string]*sync.Mutex
}

// Option configures an Engine.
type Option func(*Engine)

// WithDockerHost sets the Docker daemon address.
func WithDockerHost(host string) Option {
	return func(e *Engine) { e.config.DockerHost = host }
}

// WithStopTimeout sets the graceful container stop timeout, in whole seconds
// rounded up; without it the timeout is 30 seconds. Zero gives no grace: the
// daemon kills the containers at once. A negative d keeps the default.
func WithStopTimeout(d time.Duration) Option {
	return func(e *Engine) {
		if d >= 0 {
			e.config.StopTimeout = d
		}
	}
}

// WithoutStop leaves the containers that use a volume running during
// backup and restore. The caller takes the consistency risk.
func WithoutStop() Option {
	return func(e *Engine) { e.config.SkipStop = true }
}

// WithHelperImage sets the image the helper containers run, for mirrors. It
// needs a POSIX sh with rm.
func WithHelperImage(ref string) Option {
	return func(e *Engine) { e.config.HelperImage = ref }
}

// WithLogger sets the logger for the engine and its client. Without it, or with nil, the engine
// logs nothing.
func WithLogger(l *slog.Logger) Option {
	return func(e *Engine) {
		if l != nil {
			e.logger = l
		}
	}
}

// BackupOption configures Engine.BackupVolume.
type BackupOption func(*backupConfig)

type backupConfig struct {
	ark []ark.BackupOption
}

// WithBackupOptions passes ark's backup options, such as ark.WithHost or
// ark.WithTags, to the backup of the volume.
func WithBackupOptions(opts ...ark.BackupOption) BackupOption {
	return func(c *backupConfig) { c.ark = append(c.ark, opts...) }
}

// RestoreOption configures Engine.RestoreVolume.
type RestoreOption func(*restoreConfig)

type restoreConfig struct {
	ark []ark.RestoreOption
}

// WithRestoreOptions passes ark's restore options, such as
// ark.WithRestorePaths, to the restore into the volume.
func WithRestoreOptions(opts ...ark.RestoreOption) RestoreOption {
	return func(c *restoreConfig) { c.ark = append(c.ark, opts...) }
}

// DryRunOption configures Engine.DryRunVolume. None exists yet.
type DryRunOption func(*dryRunConfig)

type dryRunConfig struct{}

// New creates a new Engine.
func New(repo *ark.Repository, opts ...Option) (*Engine, error) {
	e := &Engine{
		repo:    repo,
		config:  engineConfig{StopTimeout: 30 * time.Second, HelperImage: DefaultHelperImage},
		logger:  slog.New(slog.DiscardHandler),
		volumes: make(map[string]*sync.Mutex),
	}
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(e)
	}

	cli, err := NewClient(e.config.DockerHost,
		WithClientHelperImage(e.config.HelperImage), WithClientLogger(e.logger))
	if err != nil {
		return nil, err
	}
	e.docker = cli
	return e, nil
}

// BackupVolume stops the running containers that use the volume, streams
// its contents through the repository, then starts them again and waits up
// to a minute until they run. A container that fails to start, exits again
// or does not run by then is an error naming it, also one created with --rm,
// which Docker removes when it stops: after a stored backup BackupVolume
// returns the snapshot and that error, after a failed one no snapshot and an
// error holding both. A cancelled ctx still waits for a stop it cut and
// starts the containers again.
func (e *Engine) BackupVolume(ctx context.Context, volume string, opts ...BackupOption) (*ark.Snapshot, error) {
	var cfg backupConfig
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(&cfg)
	}
	unlock := e.lockVolume(volume)
	defer unlock()

	if err := ark.ValidateBackupOptions(cfg.ark...); err != nil {
		return nil, fmt.Errorf("arkdocker: backup failed for volume %s: %w", volume, err)
	}
	e.logger.InfoContext(ctx, "starting volume backup", "volume", volume)

	exists, err := e.docker.VolumeExists(ctx, volume)
	if err != nil {
		return nil, fmt.Errorf("arkdocker: preflight failed for %s: %w", volume, err)
	}
	if !exists {
		return nil, fmt.Errorf("arkdocker: volume %s does not exist", volume)
	}

	var snapshot *ark.Snapshot
	err = e.withContainersStopped(ctx, volume, func(ctrs []ContainerInfo) error {
		snap, err := e.repo.Backup(ctx, newVolumeSource(e.docker, volume, ctrs), cfg.ark...)
		if err == nil {
			snapshot = snap
		}
		return err
	})
	if snapshot == nil {
		return nil, fmt.Errorf("arkdocker: backup failed for volume %s: %w", volume, err)
	}

	e.logger.InfoContext(ctx, "volume backup completed",
		"volume", volume,
		"snapshot", snapshot.ID,
		"files", snapshot.Stats.FileCount,
		"size", snapshot.Stats.TotalSize,
	)
	if err != nil {
		return snapshot, fmt.Errorf("arkdocker: volume %s backed up as %s, but a container did not come back: %w",
			volume, snapshot.ID, err)
	}
	return snapshot, nil
}

// RestoreVolume restores a snapshot into the volume, creating it when it
// does not exist and replacing its contents when it does. The running
// containers that use it are stopped first and started again after, also
// when the restore failed, with the same minute to run again as in
// BackupVolume. A container that does not come back is an error naming it:
// after a restore that succeeded RestoreVolume returns the result and that
// error, after a failed one no result and an error holding both. A snapshot
// of another source type fails with ark.ErrIncompatibleSourceType, an unknown
// snapshot ID or a path of ark.WithRestorePaths not in the snapshot with the
// error Restore returns; neither creates the volume or stops a container.
func (e *Engine) RestoreVolume(
	ctx context.Context,
	snapshotID ark.SnapshotID,
	volume string,
	opts ...RestoreOption,
) (*ark.RestoreResult, error) {
	var cfg restoreConfig
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(&cfg)
	}
	unlock := e.lockVolume(volume)
	defer unlock()

	e.logger.InfoContext(ctx, "starting volume restore", "volume", volume, "snapshot", snapshotID)

	// An unknown snapshot, a path not in it or another source type fails
	// before the volume is created or a container stopped.
	quiet := append(slices.Clone(cfg.ark), ark.WithRestoreProgress(func(ark.ProgressEvent) {}))
	if _, err := e.repo.Restore(ctx, snapshotID, checkSink{}, quiet...); !errors.Is(err, errChecked) {
		return nil, fmt.Errorf("arkdocker: restore failed for volume %s: %w", volume, err)
	}

	if err := e.docker.ensureVolume(ctx, volume); err != nil {
		return nil, fmt.Errorf("arkdocker: preflight failed for %s: %w", volume, err)
	}

	var result *ark.RestoreResult
	err := e.withContainersStopped(ctx, volume, func([]ContainerInfo) error {
		res, err := e.repo.Restore(ctx, snapshotID, NewVolumeSink(e.docker, volume), cfg.ark...)
		if err == nil {
			result = res
		}
		return err
	})
	if result == nil {
		return nil, fmt.Errorf("arkdocker: restore failed for volume %s: %w", volume, err)
	}

	e.logger.InfoContext(ctx, "volume restore completed",
		"volume", volume,
		"snapshot", snapshotID,
		"files", result.FilesRestored,
		"bytes", result.BytesRestored,
	)
	if err != nil {
		return result, fmt.Errorf("arkdocker: volume %s restored, but a container did not come back: %w", volume, err)
	}
	return result, nil
}

// DryRunVolumeResult describes what a restore would do without executing it.
type DryRunVolumeResult struct {
	TargetVolume       string
	SnapshotID         ark.SnapshotID
	SourceName         string
	ContainersAffected []string
	WillEraseData      bool
	Warnings           []string
}

// DryRunVolume analyses a restore without making any changes.
// It checks whether the target volume exists, which containers use it, and
// whether any data would be erased — all without touching the CAS.
func (e *Engine) DryRunVolume(
	ctx context.Context,
	snapshotID ark.SnapshotID,
	targetVolume string,
	opts ...DryRunOption,
) (*DryRunVolumeResult, error) {
	var cfg dryRunConfig
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(&cfg)
	}
	snap, err := e.repo.Snapshot(ctx, snapshotID)
	if err != nil {
		return nil, fmt.Errorf("arkdocker: failed to load snapshot %s: %w", snapshotID, err)
	}

	result := &DryRunVolumeResult{
		TargetVolume: targetVolume,
		SnapshotID:   snap.ID,
		SourceName:   snap.SourceName,
		Warnings:     []string{},
	}

	exists, err := e.docker.VolumeExists(ctx, targetVolume)
	if err != nil {
		return nil, fmt.Errorf("arkdocker: failed to check target volume %q: %w", targetVolume, err)
	}
	if exists {
		result.WillEraseData = true
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("target volume %q exists — all data will be erased", targetVolume))

		containers, err := e.docker.FindContainersUsingVolume(ctx, targetVolume)
		if err != nil {
			return nil, fmt.Errorf("arkdocker: failed to find containers using %q: %w", targetVolume, err)
		}
		if len(containers) > 0 {
			for _, c := range containers {
				result.ContainersAffected = append(result.ContainersAffected, c.Name)
			}
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("%d container(s) will be stopped and restarted", len(containers)))
		}
	}

	return result, nil
}

// Client returns the underlying Docker client.
func (e *Engine) Client() *Client { return e.docker }

// Close releases all resources held by the Engine.
func (e *Engine) Close() error {
	return e.docker.Close()
}

// lockVolume acquires the per-volume mutex and returns an unlock function.
// Concurrent BackupVolume/RestoreVolume calls on the same volume will block.
func (e *Engine) lockVolume(volume string) func() {
	e.muVolumes.Lock()
	mu, ok := e.volumes[volume]
	if !ok {
		mu = &sync.Mutex{}
		e.volumes[volume] = mu
	}
	e.muVolumes.Unlock()

	mu.Lock()
	return mu.Unlock
}
