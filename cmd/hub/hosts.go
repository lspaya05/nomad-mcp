package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/hub"
)

// pin sets or removes the version a client is approved to run.
func pin(ctx context.Context, verb string, args []string, stderr io.Writer) error {
	f := flag.NewFlagSet("pin "+verb, flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	want := 1
	if verb == "set" {
		want = 3
	}
	if f.NArg() != want {
		return errUsage
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.SetPin(ctx, f.Arg(0), f.Arg(1), f.Arg(2))
}

// hosts reports which clients are behind.
func hosts(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("hosts", flag.ContinueOnError)
	dir, err := flags(f, args, stderr)
	if err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errUsage
	}
	store, err := hub.OpenStore(ctx, dir)
	if err != nil {
		return err
	}
	defer store.Close()
	stale, err := store.HostReport(ctx, stdout, time.Now())
	if err == nil {
		fmt.Fprintf(stderr, "%d stale\n", stale)
	}
	return err
}
