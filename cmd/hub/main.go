// Command hub records runs, dispatches them and serves bridges and runners.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/hub"
	"github.com/lspaya05/nomad-mcp/internal/version"
)

// defaultListen is loopback only: the hub is reached through a TLS proxy such as
// tailscale serve.
const defaultListen = "127.0.0.1:8780"

const usage = `usage:
  hub serve [-data DIR] [-config FILE] [-listen ADDR] -hub-url URL
            -nomad-addr URL -nomad-token-file FILE -nomad-ca FILE
            -nomad-cert FILE -nomad-key FILE [-nomad-namespace NAME]
  hub client add [-data DIR] NAME
  hub client revoke [-data DIR] NAME
  hub spawn release [-data DIR] RUN_ID
  hub pin set [-data DIR] CLIENT VERSION MANIFEST_SHA256
  hub pin clear [-data DIR] CLIENT
  hub hosts [-data DIR]
  hub version
  hub setup [-yes]
  hub invite [-worker]
  hub uninstall [-yes] [-delete-data]
  hub doctor
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, newNomad)
	stop()
	os.Exit(code)
}

var errUsage = errors.New("usage")

// schedulerFunc builds the scheduler that serve uses.
type schedulerFunc func(settings) (hub.Scheduler, error)

func run(ctx context.Context, args []string, stdout, stderr io.Writer, scheduler schedulerFunc) int {
	var err error
	switch {
	case len(args) >= 1 && args[0] == "serve":
		err = serve(ctx, args[1:], stderr, scheduler)
	case len(args) >= 2 && args[0] == "client" && (args[1] == "add" || args[1] == "revoke"):
		err = client(ctx, args[1], args[2:], stdout, stderr)
	case len(args) >= 2 && args[0] == "spawn" && args[1] == "release":
		err = releaseRun(ctx, args[2:], stderr)
	case len(args) >= 2 && args[0] == "pin" && (args[1] == "set" || args[1] == "clear"):
		err = pin(ctx, args[1], args[2:], stderr)
	case len(args) >= 1 && args[0] == "hosts":
		err = hosts(ctx, args[1:], stdout, stderr)
	case len(args) >= 1 && (args[0] == "setup" || args[0] == "invite" || args[0] == "uninstall" || args[0] == "doctor"):
		err = manage(ctx, args[0], args[1:], stderr)
	case len(args) >= 1 && args[0] == "db-copy":
		err = dbCopy(ctx, args[1:], stdout, stderr)
	case len(args) >= 1 && args[0] == "cert-list":
		err = certList(ctx, args[1:], stdout, stderr)
	case len(args) >= 1 && args[0] == "invite-store":
		err = inviteStore(ctx, args[1:], os.Stdin, stderr)
	case len(args) == 1 && args[0] == "version":
		return version.Main("hub", args, stdout, stderr)
	default:
		err = errUsage
	}
	switch {
	case errors.Is(err, errUsage):
		fmt.Fprint(stderr, usage)
		return 2
	case err != nil:
		fmt.Fprintln(stderr, "hub:", err)
		return 1
	}
	return 0
}

// flags parses a command's flags, including -data, which every command takes.
func flags(f *flag.FlagSet, args []string, stderr io.Writer) (dataDir string, err error) {
	f.SetOutput(stderr)
	def := ""
	if dir, err := os.UserConfigDir(); err == nil {
		def = filepath.Join(dir, "pane-cluster-hub")
	}
	f.StringVar(&dataDir, "data", def, "data directory")
	if err := f.Parse(args); err != nil {
		return "", errUsage
	}
	if dataDir == "" {
		return "", errors.New("set -data: there is no default data directory here")
	}
	return dataDir, nil
}

func client(ctx context.Context, verb string, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("client "+verb, flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	if f.NArg() != 1 {
		return errUsage
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	if verb == "revoke" {
		return store.RevokeClient(ctx, f.Arg(0))
	}
	token, err := store.AddClient(ctx, f.Arg(0))
	if err != nil {
		return err
	}
	fmt.Fprintln(stderr, "This credential is shown only once:")
	fmt.Fprintln(stdout, token)
	return nil
}

func serve(ctx context.Context, args []string, stderr io.Writer, scheduler schedulerFunc) error {
	f := flag.NewFlagSet("serve", flag.ContinueOnError)
	config := f.String("config", "", "policy file (default policy.json in the data directory)")
	listen := f.String("listen", defaultListen, "address to listen on")
	var nomadSettings settings
	nomadSettings.register(f)
	nodeToken := f.String("nomad-node-token-file", "", "file holding a Nomad token with node write access, needed for spawn")
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errUsage
	}
	if *config == "" {
		*config = filepath.Join(dir, "policy.json")
	}
	data, err := os.ReadFile(*config)
	if err != nil {
		return err
	}
	policy, err := hub.ParsePolicy(data)
	if err != nil {
		return err
	}
	sched, err := scheduler(nomadSettings)
	if err != nil {
		return err
	}
	nodes, err := newNodes(nomadSettings, *nodeToken, policy)
	if err != nil {
		return err
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	// Listening first makes a second server fail before it touches any run.
	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := store.RemovePartialUploads(); err != nil {
		return err
	}

	log := slog.New(slog.NewTextHandler(stderr, nil))
	h := hub.New(store, policy, sched, clock.System{}, log)
	if nodes != nil {
		h.SetNodes(nodes)
	}
	h.ServerCertExpiry = nomadSettings.certExpiry()
	ctx, cancel := context.WithCancel(ctx)
	driven := make(chan struct{})
	go func() {
		defer close(driven)
		h.Run(ctx)
	}()
	log.Info("listening", "addr", listener.Addr().String())
	err = serveUntil(ctx, hub.NewServer(*listen, h.Handler()), listener)
	cancel()
	<-driven
	return err
}

// serveUntil serves until ctx ends, then shuts down.
func serveUntil(ctx context.Context, server *http.Server, listener net.Listener) error {
	// Ending ctx also ends the status waits, so shutdown does not sit them out.
	server.BaseContext = func(net.Listener) context.Context { return ctx }
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()

	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
		shutdown, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		err = server.Shutdown(shutdown)
		<-served
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
