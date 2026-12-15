package mediaproc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"
)

func TestFakeFFprobe(t *testing.T) {
	switch os.Getenv("ETHER_FAKE_PROBE") {
	case "parent":
		child := exec.Command(os.Args[0], "-test.run=^TestFakeFFprobe$")
		child.Env = append(os.Environ(), "ETHER_FAKE_PROBE=child")
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	case "child":
		if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
			os.Exit(3)
		}
		// Hang while the test holds stdin open. Closing it during cleanup
		// also lets the child exit if process-tree cancellation regresses.
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
}

// Deadline and explicit cancellation both kill a hung probe and its child,
// including a child holding stdout/stderr open after its parent is terminated.
func TestProbeDeadlineKillsTree(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input, keepOpen, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer input.Close()
				defer keepOpen.Close()
				output, writer, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer output.Close()
				defer writer.Close()

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				const timeout = time.Second
				cmd := CommandContext(ctx, timeout, os.Args[0], "-test.run=^TestFakeFFprobe$")
				cmd.Env = append(os.Environ(), "ETHER_FAKE_PROBE=parent")
				cmd.Stdin = input
				cmd.Stdout = writer
				cmd.Stderr = writer
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				waited := false
				defer func() {
					if !waited {
						cancel()
						_ = keepOpen.Close()
						_ = cmd.Wait()
					}
				}()
				_ = input.Close()
				_ = writer.Close()

				reader := bufio.NewReader(output)
				// Waiting on the OS pipe keeps the fake clock frozen until
				// the grandchild itself has signaled that it is running.
				ready, err := reader.ReadString('\n')
				if err != nil || ready != "ready\n" {
					t.Fatalf("probe child readiness = %q, %v", ready, err)
				}
				want := context.Canceled
				if mode == "deadline" {
					time.Sleep(timeout) // Advance the fake clock to the command deadline.
					want = context.DeadlineExceeded
				} else {
					cancel()
				}

				// Both processes hold the output pipe open. EOF before Wait
				// proves cancellation killed both, with stdin still open.
				if b, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
					t.Fatalf("probe output after cancellation = %q, %v; want EOF", b, err)
				}
				err = cmd.Wait()
				waited = true
				if !errors.Is(err, want) {
					t.Fatalf("probe Wait = %v, want %v", err, want)
				}
			})
		})
	}
}
