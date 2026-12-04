package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/braedonsaunders/ether/internal/app"
)

const ownerUsage = "Usage: ether owner reset [--data-dir DIR] [--username NAME]"

func runOwner(args []string, defaultDataDir string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "reset" {
		fmt.Fprintln(stderr, ownerUsage)
		return 2
	}
	fs := flag.NewFlagSet("ether owner reset", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", defaultDataDir, "Ether service data directory")
	username := fs.String("username", "", "local username for an owner who has never set one")
	fs.Usage = func() {
		fmt.Fprintln(stderr, ownerUsage)
		fmt.Fprintln(stderr, "Stop Ether and run as its service user. The command prints a generated console password.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	password := rand.Text()
	name, err := app.ResetOwnerPassword(ctx, *dataDir, *username, password)
	if err != nil {
		fmt.Fprintf(stderr, "ether owner reset: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintf(stdout, "Username: %s\nPassword: %s\n", name, password); err != nil {
		fmt.Fprintln(stderr, "ether owner reset: password updated but could not be printed")
		return 1
	}
	return 0
}
