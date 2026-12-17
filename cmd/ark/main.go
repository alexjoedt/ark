package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"

	ark "github.com/alexjoedt/ark"
	"github.com/alexjoedt/ark/arkprofile"
	"github.com/alexjoedt/ark/arkrest"
	"github.com/alexjoedt/ark/arks3"
	"github.com/alexjoedt/ark/arkuri"
	"github.com/alexjoedt/ark/cmd/ark/internal/config"
	"github.com/alexjoedt/ark/cmd/ark/internal/exitcode"
	"github.com/alexjoedt/ark/cmd/ark/internal/out"
	"github.com/alexjoedt/ark/cmd/ark/internal/version"
)

func main() {
	registerSchemes()
	os.Exit(run(os.Args))
}

// registerSchemes adds the location schemes of the backends outside arkuri.
// It runs once per process: arkuri panics on a second registration.
func registerSchemes() {
	arkuri.Register("rest", arkuri.Scheme{Check: arkrest.CheckLocation, Open: arkrest.Open})
	arkuri.Register("s3", arkuri.Scheme{Check: arks3.CheckLocation, Open: arks3.Open})
}

// quitSignals stop a run as Ctrl-C does and, sent a second time, end the
// process at once.
var quitSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM}

// hupIgnored is set when ark started with SIGHUP ignored: Notify would undo
// the ignore that nohup set.
var hupIgnored = signal.Ignored(syscall.SIGHUP)

// unread is notified and never read. SIGPIPE: a write to a closed stdout or
// stderr pipe then returns EPIPE instead of killing ark before its defers
// run, and the commands ark starts still get the default action, which an
// ignore would hand down to them. SIGHUP: see run.
var unread = make(chan os.Signal, 1)

// run executes the CLI and returns the process exit code. Errors are
// printed here, once, as the JSON error shape or a plain line on stderr.
func run(args []string) int {
	signal.Notify(unread, syscall.SIGPIPE)
	stop := quitSignals
	if !hupIgnored {
		// SIGHUP stops the run as well, but stays caught afterwards: a
		// dropped ssh session sends it twice, the kernel to the foreground
		// job and the shell to its jobs, and the second one must not kill
		// the cleanup the first one started.
		signal.Notify(unread, syscall.SIGHUP)
		stop = append(slices.Clone(stop), syscall.SIGHUP)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), stop...)
	defer cancel()
	// After the first signal a second SIGINT or SIGTERM ends the process,
	// also while a cleanup hook that ignores the cancel still runs.
	context.AfterFunc(ctx, cancel)
	// A closed stdout or stderr pipe cancels the run like a signal; nobody
	// reads what ark would print about it.
	ctx, cancelPipe := context.WithCancel(ctx)
	defer cancelPipe()
	out.WatchPipe(cancelPipe)

	// Load --env-file before app.Run so the flag env sources see the values.
	err := config.PreloadEnvFile(args, takesValue)
	if err == nil {
		err = runProfiled(ctx, args)
	}
	if err == nil {
		if werr := out.StdoutError(); werr != nil {
			err = fmt.Errorf("writing to stdout: %w", werr)
		}
	}
	// A command that returned without Done or Fail must not leave the live
	// block drawing over its results or the error line.
	if pr := activeProgress.Swap(nil); pr != nil {
		pr.Fail()
	}
	// A closed pipe is a failure without a line, whatever the cancelled
	// command returned. An error with a code of its own is not the pipe's.
	code, kind := exitcode.Of(err)
	if out.PipeBroken() && (code == exitcode.OK || code == exitcode.Failure) {
		return exitcode.Failure
	}
	if err == nil {
		return exitcode.OK
	}

	msg := err.Error()
	// With fs.ErrPermission the server took the token and refuses the operation.
	if errors.Is(err, arkrest.ErrRefused) && !errors.Is(err, fs.ErrPermission) {
		msg += " (check ARK_REST_TOKEN)"
	}
	switch {
	case exitcode.IsSilent(err):
	case jsonRequested(args):
		outputJSON(map[string]any{
			"error": map[string]string{"code": kind, "message": msg},
		})
	default:
		fmt.Fprintf(out.Stderr, "ark: %s\n", out.ErrText(msg))
	}
	return code
}

// runProfiled runs the app between startProfiles and its stop. A failed
// profile write is returned only when the command itself succeeded; otherwise
// it goes to stderr so the command's error stays the one reported.
func runProfiled(ctx context.Context, args []string) error {
	stop, err := startProfiles(os.Getenv("ARK_CPUPROFILE"), os.Getenv("ARK_MEMPROFILE"))
	if err != nil {
		return err
	}
	err = newApp().Run(ctx, args)
	// urfave/cli's only exit error is the help command's unknown topic, at
	// any level and after --help too. It comes unwrapped; a wrapped one, as
	// a password command's exec.ExitError, is not urfave's.
	if _, ok := err.(cli.ExitCoder); ok { //nolint:errorlint // only an unwrapped urfave/cli exit error
		err = exitcode.Usagef("%w", err)
	}
	if stopErr := stop(); stopErr != nil {
		if err == nil {
			return stopErr
		}
		fmt.Fprintf(out.Stderr, "ark: %s\n", out.ErrText(stopErr.Error()))
	}
	return err
}

// startCPUProfile writes a CPU profile of the whole run to path, for
// finding bottlenecks with go tool pprof. An empty path profiles nothing.
// The returned func ends the profile and reports a failed write.
func startCPUProfile(path string) (func() error, error) {
	if path == "" {
		return func() error { return nil }, nil
	}
	f, err := os.Create(path) //nolint:gosec // G703: the path is the caller's own ARK_CPUPROFILE
	if err != nil {
		return nil, fmt.Errorf("create cpu profile: %w", err)
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("start cpu profile %s: %w", path, err)
	}
	return func() error {
		pprof.StopCPUProfile()
		if err := f.Close(); err != nil {
			return fmt.Errorf("write cpu profile %s: %w", path, err)
		}
		return nil
	}, nil
}

// startProfiles starts the CPU and heap profile of the run; an empty path
// skips that profile. The returned func ends both and reports the first
// failed write.
func startProfiles(cpuPath, memPath string) (func() error, error) {
	if cpuPath != "" && cpuPath == memPath {
		return nil, errors.New("ARK_CPUPROFILE and ARK_MEMPROFILE must name different files")
	}
	stopCPU, err := startCPUProfile(cpuPath)
	if err != nil {
		return nil, err
	}
	stopMem, err := startMemProfile(memPath)
	if err != nil {
		_ = stopCPU()
		return nil, err
	}
	return func() error {
		cpuErr := stopCPU()
		if memErr := stopMem(); cpuErr == nil {
			return memErr
		}
		return cpuErr
	}, nil
}

// startMemProfile creates the heap profile file at path before the run, so a
// bad path fails early. The returned func writes the profile after a GC; it
// holds the alloc_* and inuse_* sample views. An empty path profiles nothing.
func startMemProfile(path string) (func() error, error) {
	if path == "" {
		return func() error { return nil }, nil
	}
	f, err := os.Create(path) //nolint:gosec // G703: the path is the caller's own ARK_MEMPROFILE
	if err != nil {
		return nil, fmt.Errorf("create heap profile: %w", err)
	}
	return func() error {
		runtime.GC()
		if err := pprof.Lookup("heap").WriteTo(f, 0); err != nil {
			_ = f.Close()
			return fmt.Errorf("write heap profile %s: %w", path, err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("write heap profile %s: %w", path, err)
		}
		return nil
	}, nil
}

func newApp() *cli.Command {
	// -v belongs to --verbose, the built-in version flag keeps only its long form.
	cli.VersionFlag = &cli.BoolFlag{Name: "version", Usage: "print the version"}
	cli.VersionPrinter = func(cmd *cli.Command) { fmt.Fprintln(cmd.Root().Writer, version.Line()) }
	app := &cli.Command{
		Name:    "ark",
		Usage:   "deduplicated backups for directories and Docker volumes",
		Version: version.GetVersion(),
		// help, the version and usage errors: their EPIPE counts like any other
		Writer:    out.Stdout,
		ErrWriter: out.Stderr,
		// urfave/cli would end the process on its own exit errors; run decides.
		ExitErrHandler: func(context.Context, *cli.Command, error) {},
		Flags: []cli.Flag{
			// repo, password-file, password-command and insecure-no-password read their variables
			// in openRepo, after the profile: a flag Source would count as set.
			&cli.StringFlag{
				Name:    "repo",
				Aliases: []string{"r"},
				Usage:   "repository path or `URI`, e.g. /srv/ark, sftp://user@host/srv/ark or rest:https://host/path [$ARK_REPOSITORY]",
			},
			&cli.StringFlag{
				Name:    "profile",
				Aliases: []string{"P"},
				Usage:   "fill the flags from profile `NAME` in $XDG_CONFIG_HOME/ark/profiles",
			},
			&cli.StringFlag{
				Name:    "profile-file",
				Aliases: []string{"f"},
				Usage:   "fill the flags from the profile in `FILE`",
			},
			&cli.StringFlag{
				Name:  "password-file",
				Usage: "read the repository password from `FILE`, else $ARK_PASSWORD, else a prompt [$ARK_PASSWORD_FILE]",
			},
			&cli.StringFlag{
				Name:  "password-command",
				Usage: "read the repository password from the output of shell `COMMAND` [$ARK_PASSWORD_COMMAND]",
			},
			&cli.BoolFlag{
				Name:  "insecure-no-password",
				Usage: "the repository has no password, anyone with backend access can read it [$ARK_INSECURE_NO_PASSWORD]",
			},
			&cli.BoolFlag{
				Name:    "json",
				Aliases: []string{"j"},
				Usage:   "machine readable output on stdout, logs on stderr",
			},
			&cli.BoolFlag{
				Name:    "verbose",
				Aliases: []string{"v"},
				Usage:   "debug logs and per file progress",
			},
			&cli.BoolFlag{
				Name:    "quiet",
				Aliases: []string{"q"},
				Usage:   "errors only, no progress",
			},
			&cli.StringFlag{
				Name:  "env-file",
				Usage: "load environment variables from `FILE` before parsing flags",
			},
			&cli.DurationFlag{
				Name:      "lock-wait",
				Usage:     "wait up to `DURATION` for a repository lock, as in 30s or 5m (m is minutes)",
				Validator: notNegative,
			},
			&cli.IntFlag{
				Name:      "concurrency",
				Usage:     "max concurrent repository operations",
				Value:     2 * runtime.NumCPU(),
				Validator: atLeastOne,
			},
		},
		Before: func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
			if cmd.Bool("verbose") && cmd.Bool("quiet") {
				return ctx, exitcode.Usagef("--verbose and --quiet exclude each other")
			}
			slog.SetDefault(newLogger(cmd))
			return ctx, nil
		},
		Commands: []*cli.Command{
			initCommand(),
			backupCommand(),
			restoreCommand(),
			snapshotsCommand(),
			lsCommand(),
			findCommand(),
			mountCommand(),
			inspectCommand(),
			debugCommand(),
			infoCommand(),
			forgetCommand(),
			pruneCommand(),
			repairCommand(),
			verifyCommand(),
			checkCommand(),
			exportCommand(),
			importCommand(),
			unlockCommand(),
			serveCommand(),
			dockerCommand(),
			keyCommand(),
			profileCommand(),
			versionCommand(),
		},
	}
	setUsageErrors(app)
	setProfileLoad(app)
	setNoArgs(app)
	return app
}

// atLeastOne refuses an integer flag value below 1; urfave/cli names the
// flag and the value.
func atLeastOne(n int) error {
	if n < 1 {
		return errors.New("want 1 or more")
	}
	return nil
}

// notNegative refuses a negative duration flag value.
func notNegative(d time.Duration) error {
	if d < 0 {
		return errors.New("want 0 or more")
	}
	return nil
}

// setNoArgs makes every leaf command without an ArgsUsage refuse a positional
// argument with exit 2, before its other Before hooks run. A command that takes
// arguments names them in ArgsUsage and counts them itself.
func setNoArgs(cmd *cli.Command) {
	if len(cmd.Commands) == 0 && cmd.ArgsUsage == "" {
		own := cmd.Before
		cmd.Before = func(ctx context.Context, c *cli.Command) (context.Context, error) {
			if c.NArg() != 0 {
				hint := ""
				if c.Name == "init" {
					hint = "; name the repository with --repo or ARK_REPOSITORY"
				}
				return ctx, exitcode.Usagef("%s takes no arguments, got %q%s", c.FullName(), c.Args().First(), hint)
			}
			if own == nil {
				return ctx, nil
			}
			return own(ctx, c)
		}
	}
	for _, sub := range cmd.Commands {
		setNoArgs(sub)
	}
}

// setUsageErrors turns flag and argument parse errors into exit 2 on every
// command. urfave/cli does not inherit OnUsageError, so the tree is walked.
// A command that only groups others exits 2 on an unknown or missing
// subcommand; urfave/cli would print help and exit 0 or 3. ark alone still
// prints help.
func setUsageErrors(cmd *cli.Command) {
	if cmd.OnUsageError == nil {
		cmd.OnUsageError = func(_ context.Context, _ *cli.Command, err error, _ bool) error {
			return exitcode.Usagef("%v", err)
		}
	}
	if len(cmd.Commands) > 0 && cmd.Action == nil {
		cmd.Action = func(_ context.Context, c *cli.Command) error {
			if c.Args().Present() {
				return exitcode.Usagef("unknown command %q, see %s --help", c.Args().First(), c.FullName())
			}
			if c.Root() == c {
				return cli.ShowRootCommandHelp(c)
			}
			return exitcode.Usagef("%s needs a command, see %s --help", c.FullName(), c.FullName())
		}
	}
	for _, sub := range cmd.Commands {
		setUsageErrors(sub)
	}
}

// newLogger builds the stderr logger: debug with --verbose, errors only with
// --quiet, warnings otherwise; the command's own output reports progress and
// results. No timestamps, a CLI run is short.
func newLogger(cmd *cli.Command) *slog.Logger {
	lvl := slog.LevelWarn
	switch {
	case cmd.Bool("verbose"):
		lvl = slog.LevelDebug
	case cmd.Bool("quiet"):
		lvl = slog.LevelError
	}
	w := out.Stderr
	if term.IsTerminal(int(os.Stderr.Fd())) {
		w = aboveBlock{w}
	}
	h := slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: lvl,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	})
	changedLog.take()
	return slog.New(changedEntryFilter{h})
}

// changedLog holds the entries the library logged as changed during the
// backup of this run, each as "<path>: <reason>".
var changedLog changedEntries

type changedEntries struct {
	mu    sync.Mutex
	lines []string
}

func (c *changedEntries) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	lines := c.lines
	c.lines = nil
	return lines
}

// changedEntryFilter keeps the library's log record for an entry that changed
// during a backup out of the log and in changedLog, at every log level. A
// stored snapshot names these entries in its warnings, which ark backup prints
// after the run; a backup that fails prints them from changedLog.
type changedEntryFilter struct{ slog.Handler }

func (f changedEntryFilter) Enabled(ctx context.Context, l slog.Level) bool {
	return l == slog.LevelWarn || f.Handler.Enabled(ctx, l)
}

func (f changedEntryFilter) Handle(ctx context.Context, r slog.Record) error {
	if r.Message != "entry changed during the backup" {
		if !f.Handler.Enabled(ctx, r.Level) {
			return nil
		}
		return f.Handler.Handle(ctx, r)
	}
	var path string
	var reason any
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "path":
			path = a.Value.String()
		case "error":
			reason = a.Value.Any()
		}
		return true
	})
	changedLog.mu.Lock()
	defer changedLog.mu.Unlock()
	changedLog.lines = append(changedLog.lines, fmt.Sprintf("%s: %v", path, reason))
	return nil
}

func (f changedEntryFilter) WithAttrs(a []slog.Attr) slog.Handler {
	return changedEntryFilter{f.Handler.WithAttrs(a)}
}

func (f changedEntryFilter) WithGroup(name string) slog.Handler {
	return changedEntryFilter{f.Handler.WithGroup(name)}
}

// aboveBlock prints each log record above the live progress block, so the
// block's next redraw does not erase it.
type aboveBlock struct{ w io.Writer }

func (a aboveBlock) Write(b []byte) (int, error) {
	if pr := activeProgress.Load(); pr != nil {
		return pr.Write(b)
	}
	return a.w.Write(b)
}

// takesValue says whether a flag of any command takes a value, so the early
// argument scans skip the value of --comment and the like.
var takesValue = func() func(string) bool {
	names := map[string]bool{}
	var walk func(*cli.Command)
	walk = func(c *cli.Command) {
		for _, f := range c.Flags {
			if v, ok := f.(interface{ TakesValue() bool }); ok && v.TakesValue() {
				for _, n := range f.Names() {
					names[n] = true
				}
			}
		}
		for _, sub := range c.Commands {
			walk(sub)
		}
	}
	walk(newApp())
	return func(name string) bool { return names[name] }
}()

// jsonRequested scans the raw arguments so an error before or during flag
// parsing still comes out in the requested shape. --json=false asks for text,
// the last of several wins, and a value that is no boolean changes nothing.
func jsonRequested(args []string) bool {
	on := false
	for _, f := range config.ScanFlags(args, takesValue) {
		if f.Name != "json" && f.Name != "j" {
			continue
		}
		if !f.HasValue {
			on = true
		} else if v, err := strconv.ParseBool(f.Value); err == nil {
			on = v
		}
	}
	return on
}

// repoURI is --repo, else the profile's repo, else ARK_REPOSITORY. There is
// no default location. A location arkuri cannot use exits 2.
func repoURI(ctx context.Context, cmd *cli.Command) (string, error) {
	uri, _ := repoSetting(cmd.Root(), profileFrom(ctx))
	if uri == "" {
		return "", exitcode.Usagef("no repository given, set --repo, a profile's repo or ARK_REPOSITORY")
	}
	if err := arkuri.Check(uri); err != nil {
		return "", exitcode.Usagef("%w", err)
	}
	return uri, nil
}

// repoSetting, lockWaitSetting and concurrencySetting resolve a global value
// and name the layer it comes from: cli, profile, env or default. A profile's
// zero lock-wait or concurrency is unset.
func repoSetting(root *cli.Command, lp *loadedProfile) (string, string) {
	switch {
	case root.IsSet("repo"):
		return root.String("repo"), "cli"
	case lp != nil && lp.Repo != "":
		return lp.Repo, "profile"
	}
	if env := os.Getenv("ARK_REPOSITORY"); env != "" {
		return env, "env"
	}
	return "", "default"
}

func lockWaitSetting(root *cli.Command, lp *loadedProfile) (time.Duration, string) {
	switch {
	case root.IsSet("lock-wait"):
		return root.Duration("lock-wait"), "cli"
	case lp != nil && lp.LockWait > 0:
		return lp.LockWait, "profile"
	}
	return root.Duration("lock-wait"), "default"
}

func concurrencySetting(root *cli.Command, lp *loadedProfile) (int, string) {
	switch {
	case root.IsSet("concurrency"):
		return root.Int("concurrency"), "cli"
	case lp != nil && lp.Concurrency > 0:
		return lp.Concurrency, "profile"
	}
	return root.Int("concurrency"), "default"
}

// readRepoPassword resolves the repository password with the profile's
// source between the flags and the variables.
func readRepoPassword(ctx context.Context, cmd *cli.Command, confirm bool) (ark.Password, error) {
	var prof *arkprofile.Profile
	if lp := profileFrom(ctx); lp != nil {
		prof = lp.Profile
	}
	return repoPassword.read(ctx, cmd.Root(), confirm, prof)
}

// openRepo opens the repository through arkprofile, so the CLI and an
// embedder open a profile's repository the same way. The flags beat the
// profile's lock-wait and concurrency.
//
//nolint:unparam // callers may pass options
func openRepo(ctx context.Context, cmd *cli.Command, repoOpts ...ark.Option) (*ark.Repository, error) {
	root := cmd.Root()
	uri, err := repoURI(ctx, cmd)
	if err != nil {
		return nil, err
	}
	pw, err := readRepoPassword(ctx, cmd, false)
	if err != nil {
		return nil, err
	}
	lp := profileFrom(ctx)
	eff := arkprofile.Profile{Repo: uri}
	eff.LockWait, _ = lockWaitSetting(root, lp)
	eff.Concurrency, _ = concurrencySetting(root, lp)
	opts := append([]ark.Option{ark.WithLogger(slog.Default())}, hookOptions(cmd, eff.LockWait > 0)...)
	repo, err := eff.Open(ctx, pw, append(opts, repoOpts...)...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", uri, err)
	}
	return repo, nil
}

// printer builds the output layer from the global flags plus the command's
// own --yes, where it has one.
func printer(cmd *cli.Command) *out.Printer {
	root := cmd.Root()
	return out.New(out.Mode{
		JSON:    root.Bool("json"),
		Verbose: root.Bool("verbose"),
		Quiet:   root.Bool("quiet"),
		Yes:     cmd.Bool("yes"),
	})
}

// outputJSON writes data as indented JSON to stdout.
func outputJSON(data any) {
	enc := json.NewEncoder(out.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(data)
}

func versionCommand() *cli.Command {
	return &cli.Command{
		Name:  "version",
		Usage: "print version information",
		Action: func(_ context.Context, cmd *cli.Command) error {
			p := printer(cmd)
			if p.Mode().JSON {
				return p.JSON(version.Get())
			}
			p.Linef("%s", version.Line())
			return nil
		},
	}
}
