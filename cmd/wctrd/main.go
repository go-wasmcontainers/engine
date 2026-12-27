// Command wctrd is the engine's daemon: it serves an API compatible with
// (a subset of) the Docker Engine API on a unix socket and runs wasip1
// containers with wazero.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	units "github.com/docker/go-units"
	"github.com/spf13/cobra"

	"github.com/go-wasmcontainers/engine/api"
	"github.com/go-wasmcontainers/engine/api/server"
	"github.com/go-wasmcontainers/engine/audio"
	"github.com/go-wasmcontainers/engine/container"
	"github.com/go-wasmcontainers/engine/daemon"
	"github.com/go-wasmcontainers/engine/image"
	"github.com/go-wasmcontainers/engine/internal/datalock"
	"github.com/go-wasmcontainers/engine/netdriver"
	"github.com/go-wasmcontainers/engine/network"
	"github.com/go-wasmcontainers/engine/portmap"
	"github.com/go-wasmcontainers/engine/runtime"
	"github.com/go-wasmcontainers/engine/runtime/wazero"
	"github.com/go-wasmcontainers/engine/state"
	"github.com/go-wasmcontainers/engine/wasi"
)

var (
	osExit  = os.Exit
	version = "dev"
	commit  = ""
)

// init takes the module version `go install …@vX.Y.Z` recorded, when no
// -ldflags set one.
func init() {
	if bi, ok := debug.ReadBuildInfo(); ok && version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version
	}
}

func main() {
	cmd := RootCmd()
	if err := cmd.Execute(); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "wctrd:", err)
		osExit(1)
	}
}

func defaultDataRoot() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "wasmcontainers")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "share", "wasmcontainers")
	}
	return filepath.Join(os.TempDir(), "wasmcontainers")
}

// Config is the daemon's command-line configuration.
type Config struct {
	Host           string
	DataRoot       string
	Memory         string
	Timeout        time.Duration
	Insecure       []string
	MaxContainers  int
	ContainerQuota string
	// WASI is the host serving wasi_snapshot_preview1: "engine" (the
	// engine's own, with sockets) or "wazero" (wazero's, no network).
	WASI string
	// Relay joins a class network: the relay's API base URL, a file
	// holding the join code (never on the command line), the network name
	// containers use (--network NAME), and a CA certificate file to trust.
	Relay, RelayCodeFile, RelayNetwork, RelayCA string
}

// RootCmd builds the command; ready, when not nil, receives the socket
// path once it accepts connections (tests use it).
func RootCmd() *cobra.Command { return rootCmd(nil) }

func rootCmd(ready chan<- string) *cobra.Command {
	var cfg Config
	cmd := &cobra.Command{
		Use:           "wctrd",
		Short:         "Serve the go-wasmcontainers engine: WebAssembly (wasip1) containers behind an API compatible with the Docker Engine API",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			// Only the first signal asks for a clean stop: the next one ends
			// the process, whatever it is still waiting for.
			context.AfterFunc(ctx, stop)
			return serve(ctx, cfg, cmd.OutOrStdout(), ready)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&cfg.Host, "host", "H", "unix://"+api.DefaultSocket, "unix socket to listen on (unix:///path)")
	f.StringVar(&cfg.DataRoot, "data-root", defaultDataRoot(), "directory holding images, containers, volumes, networks and the relay session token")
	f.StringVar(&cfg.Memory, "memory", "256m", "default linear-memory limit per container")
	f.DurationVar(&cfg.Timeout, "run-timeout", 10*time.Minute, "wall-clock limit of one container run (0 = none)")
	f.StringSliceVar(&cfg.Insecure, "insecure-registry", nil, "registry host:port reached over plain HTTP (loopback always is)")
	f.IntVar(&cfg.MaxContainers, "max-containers", 256, "maximum number of containers")
	f.StringVar(&cfg.ContainerQuota, "storage-quota", "256m", "bytes one container may write to its filesystem")
	f.StringVar(&cfg.WASI, "wasi", "engine", "WASI host: engine (with sockets: networks) or wazero (no network)")
	f.StringVar(&cfg.Relay, "relay", "", "join a class network through this relay (https://host:port)")
	f.StringVar(&cfg.RelayCodeFile, "relay-join-code-file", "", "file holding the class's join code (read once; the session token is kept in the data root)")
	f.StringVar(&cfg.RelayNetwork, "relay-network", "class", "name of the class network (run --network NAME)")
	f.StringVar(&cfg.RelayCA, "relay-ca", "", "PEM file of the CA that signed the relay's certificate (wctr-relay ca export)")
	return cmd
}

// removeStale removes a socket nobody answers on; that it is already gone,
// removed by its owner meanwhile, is no failure.
func removeStale(path string) error {
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// listenUnix binds the socket inside a fresh 0700 directory next to its
// final path, makes it 0600, and only then renames it into place: nobody
// else can reach the API at any moment, and the parent directory (often a
// shared one such as /var/run) is never created loosely nor re-permissioned.
func listenUnix(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	st, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket; refusing to replace it", path)
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("another daemon is listening on %s", path)
		}
		if err := removeStale(path); err != nil {
			return nil, err
		}
	}
	tmp, err := os.MkdirTemp(dir, ".wctrd-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o700); err != nil {
		return nil, err
	}
	staged := filepath.Join(tmp, "s")
	l, err := net.Listen("unix", staged)
	if err != nil {
		return nil, err
	}
	ul := l.(*net.UnixListener)
	// The listener's path changes with the rename; socketListener removes the
	// final one.
	ul.SetUnlinkOnClose(false)
	if err := os.Chmod(staged, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	// Which file is ours, for Close, read before the rename: at path it could
	// already be another's. A nil own matches nothing. Windows reads a file's
	// identity at its first comparison, hence the one here.
	own, _ := os.Lstat(staged)
	os.SameFile(own, own)
	if err := os.Rename(staged, path); err != nil {
		l.Close()
		return nil, err
	}
	return &socketListener{Listener: l, path: path, own: own}, nil
}

// socketListener removes its socket file when it closes, if the path still
// holds that file, and then never again. It does so while the socket still
// listens: another daemon takes the path only once nothing answers there, and
// while this socket is open no new file can pass for its own.
type socketListener struct {
	net.Listener
	path   string
	own    os.FileInfo
	remove sync.Once
}

func (l *socketListener) Close() error {
	l.remove.Do(func() {
		if now, err := os.Lstat(l.path); err == nil && os.SameFile(now, l.own) {
			os.Remove(l.path)
		}
	})
	return l.Listener.Close()
}

// serveHTTP is (*http.Server).Serve; a test replaces it.
var serveHTTP = (*http.Server).Serve

// newExecutor makes the daemon's executor; a test replaces it.
var newExecutor = func(o wazero.Options) runtime.Executor { return wazero.New(o) }

// closeExecutor closes e, waiting ten seconds at most: Close waits for the
// modules still compiling, which nothing can interrupt.
func closeExecutor(e runtime.Executor, out io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.Close(ctx); err != nil {
		fmt.Fprintln(out, "wctrd:", err)
	}
}

// lockWait is how long a starting daemon waits for the data root: long enough
// for the one it replaces to stop (ten seconds for its containers and clients,
// ten for its executor).
var lockWait = 30 * time.Second

// shutdownWait bounds the stopping of containers and requests.
var shutdownWait = 10 * time.Second

// heldUntilExit keeps the data root of a daemon that returned with something
// possibly still writing in it: the lock then goes with the process.
var heldUntilExit []func()

func serve(ctx context.Context, cfg Config, out io.Writer, ready chan<- string) error {
	u, err := url.Parse(cfg.Host)
	if err != nil || u.Scheme != "unix" || u.Path == "" {
		return fmt.Errorf("unsupported --host %q: only unix:///path is supported (the API has no authentication, so it is never served over TCP)", cfg.Host)
	}
	mem, err := units.RAMInBytes(cfg.Memory)
	if err != nil {
		return fmt.Errorf("--memory: %w", err)
	}
	quota, err := units.RAMInBytes(cfg.ContainerQuota)
	if err != nil {
		return fmt.Errorf("--storage-quota: %w", err)
	}
	if cfg.WASI != "engine" && cfg.WASI != "wazero" {
		return fmt.Errorf("--wasi %q: engine or wazero", cfg.WASI)
	}
	// The engine's WASI host also serves the WASIX process calls, so that
	// a container's sh can start programs (RUN a && b, exec CONTAINER sh).
	var mods []wasi.HostModule
	if cfg.WASI == "engine" {
		mods = append(mods, wasi.WASIX)
		// wctr_audio_out with no provider: native wctr has no audio output
		// (docs/audio-design.md, "Native wctr"), so a container run with
		// --audio gets Unsupported rather than a link error.
		mods = append(mods, audio.New(nil))
	}
	// One daemon per data root, from before anything in it is read. Deferred
	// first, so that it is unlocked last.
	release, err := datalock.Acquire(ctx, cfg.DataRoot, lockWait, func() {
		fmt.Fprintf(out, "wctrd: another wctrd uses data root %s; waiting up to %s for it to stop\n", cfg.DataRoot, lockWait)
	})
	if err != nil {
		return err
	}
	quiet := true // nothing is left that could write in the data root
	defer func() {
		if quiet {
			release()
		} else {
			heldUntilExit = append(heldUntilExit, release)
		}
	}()
	// A wctrd up to v0.53.3 takes no lock: one that answers on the socket
	// is refused here, before anything in its data root is written.
	if c, err := net.DialTimeout("unix", u.Path, time.Second); err == nil {
		c.Close()
		return fmt.Errorf("another daemon is listening on %s", u.Path)
	}
	exec := newExecutor(wazero.Options{DefaultMemoryLimitBytes: mem, EngineWASI: cfg.WASI == "engine", HostModules: mods})
	defer closeExecutor(exec, out)
	var nopt network.Options
	if cfg.Relay != "" {
		if cfg.WASI != "engine" {
			return errors.New("--relay needs --wasi engine (sockets)")
		}
		j, err := joinRelay(ctx, cfg, out)
		if err != nil {
			return err
		}
		defer j.Close()
		nopt.Drivers = map[string]netdriver.NetworkDriver{cfg.RelayNetwork: j}
		nopt.DriverName = "relay"
	}
	copt := container.Options{Executor: exec, MemoryLimitBytes: mem, Timeout: cfg.Timeout, MaxContainers: cfg.MaxContainers,
		// Published ports listen on this machine's sockets, 127.0.0.1
		// unless a binding names another address.
		Ports: portmap.OS{}}
	copt.Quota.MaxBytes = quota
	// Containers, their logs and writable layers survive a restart.
	stateDir := filepath.Join(cfg.DataRoot, "containers")
	if copt.Store, err = state.OpenDir(stateDir); err != nil {
		return err
	}
	d, err := daemon.New(daemon.Options{
		Root:       cfg.DataRoot,
		Registry:   image.RegistryOptions{Insecure: cfg.Insecure, UserAgent: "wctrd/" + version},
		Containers: copt,
		Networks:   nopt,
	})
	if err != nil {
		return err
	}
	quiet = false // until the shutdown below has completed
	if r := d.Restored(); r.Restored > 0 || len(r.Repaired) > 0 {
		fmt.Fprintf(out, "wctrd: restored %d containers (%d were running and are now exited), removed %d --rm containers\n", r.Restored, r.Stopped, len(r.Removed))
		for _, m := range r.Repaired {
			fmt.Fprintln(out, "wctrd: repaired:", m)
		}
	}
	l, err := listenUnix(u.Path)
	if err != nil {
		return err
	}
	// The server closes l too, but perhaps after Shutdown has returned if it
	// had hardly started.
	defer l.Close()
	srv := &http.Server{
		Handler:           server.New(d, server.Info{Version: version, GitCommit: commit}),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	fmt.Fprintf(out, "wctrd %s listening on unix://%s (data root %s)\n", version, u.Path, cfg.DataRoot)
	errc := make(chan error, 1)
	go func(do func(*http.Server, net.Listener) error) { errc <- do(srv, l) }(serveHTTP)
	if ready != nil {
		ready <- u.Path
	}
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	fmt.Fprintln(out, "wctrd: shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	d.Close(sctx)
	// A request or a container that outlasted sctx may still write.
	quiet = srv.Shutdown(sctx) == nil && sctx.Err() == nil
	return nil
}
