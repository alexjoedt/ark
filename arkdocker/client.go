package arkdocker

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	dockerclient "github.com/moby/moby/client"
)

// Client answers volume and container queries and runs the helper containers
// behind the volume source and sink. Engine.Client returns the engine's. A Client
// is safe for concurrent use; the caller closes one it made with NewClient.
type Client struct {
	cli         *dockerclient.Client
	logger      *slog.Logger
	host        string
	helperImage string
	timeout     time.Duration // containerTimeout; tests shorten it

	restartTimeout time.Duration // restartTimeout; tests shorten it
	restartPoll    time.Duration // restartPoll; tests shorten it
	stopSlack      time.Duration // stopSlack; tests shorten it
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithClientHelperImage sets the image the helper containers run, for
// mirrors. It needs a POSIX sh with rm. Empty keeps DefaultHelperImage.
func WithClientHelperImage(ref string) ClientOption {
	return func(c *Client) {
		if ref != "" {
			c.helperImage = ref
		}
	}
}

// WithClientLogger sets the logger of the client. Without it, or with nil,
// the client logs nothing.
func WithClientLogger(l *slog.Logger) ClientOption {
	return func(c *Client) {
		if l != nil {
			c.logger = l
		}
	}
}

// NewClient connects to the daemon at dockerHost. Empty means DOCKER_HOST
// and friends, then the default socket. An ssh:// address, given or from
// DOCKER_HOST, is refused: use unix://, npipe:// or tcp://.
func NewClient(dockerHost string, opts ...ClientOption) (*Client, error) {
	if err := CheckDockerHost(dockerHost); err != nil {
		return nil, err
	}
	// API version negotiation is on by default, so Docker 20.10 and newer work.
	dopts := []dockerclient.Opt{dockerclient.FromEnv}
	if dockerHost != "" {
		dopts = append(dopts, dockerclient.WithHost(dockerHost))
	}

	cli, err := dockerclient.New(dopts...)
	if err != nil {
		return nil, fmt.Errorf("arkdocker: failed to create docker client: %w", err)
	}
	c := &Client{
		cli:         cli,
		logger:      slog.New(slog.DiscardHandler),
		host:        dockerHost,
		helperImage: DefaultHelperImage,
		timeout:     containerTimeout,

		restartTimeout: restartTimeout,
		restartPoll:    restartPoll,
		stopSlack:      stopSlack,
	}
	for _, o := range opts {
		if o == nil {
			continue
		}
		o(c)
	}
	return c, nil
}

// CheckDockerHost refuses an ssh:// address: dockerHost, or DOCKER_HOST when
// dockerHost is empty. NewClient runs it, so a caller needs it only to fail
// before other work.
func CheckDockerHost(dockerHost string) error {
	addr := dockerHost
	if addr == "" {
		addr = os.Getenv("DOCKER_HOST")
	}
	if isSSH(addr) {
		return fmt.Errorf("arkdocker: docker host %s: ssh:// is not supported, use unix://, npipe:// or tcp://", addr)
	}
	return nil
}

// isSSH reports whether the daemon address uses ssh://, case and surrounding
// space ignored. arkprofile keeps its own copy: the two modules share no
// internal package.
func isSSH(addr string) bool {
	addr = strings.TrimSpace(addr)
	return len(addr) >= 6 && strings.EqualFold(addr[:6], "ssh://")
}

// Ping verifies connectivity to the Docker daemon.
func (c *Client) Ping(ctx context.Context) error {
	if _, err := c.cli.Ping(ctx, dockerclient.PingOptions{}); err != nil {
		return fmt.Errorf("arkdocker: docker daemon not reachable: %w", err)
	}
	return nil
}

// ServerVersion returns the Docker daemon server version string.
func (c *Client) ServerVersion(ctx context.Context) (string, error) {
	info, err := c.cli.Info(ctx, dockerclient.InfoOptions{})
	if err != nil {
		return "", fmt.Errorf("arkdocker: failed to query docker info: %w", err)
	}
	return info.Info.ServerVersion, nil
}

// DaemonName returns the name the Docker daemon reports for itself, the
// hostname of the machine it runs on.
func (c *Client) DaemonName(ctx context.Context) (string, error) {
	info, err := c.cli.Info(ctx, dockerclient.InfoOptions{})
	if err != nil {
		return "", fmt.Errorf("arkdocker: failed to query docker info: %w", err)
	}
	return info.Info.Name, nil
}

// Close closes the Docker client connection.
func (c *Client) Close() error {
	if c.cli != nil {
		return c.cli.Close()
	}
	return nil
}
