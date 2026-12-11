package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"testing"
	"time"
)

// Once detached, output must neither reach the starting CLI nor kill the
// writer after that CLI has gone.
func TestDetachOutputSurvivesClosedCaller(t *testing.T) {
	const childEnv = "KRUN_TEST_DETACH_OUTPUT"
	if os.Getenv(childEnv) != "" {
		fmt.Println("before")
		if err := detachOutput(); err != nil {
			t.Fatal(err)
		}
		// The parent has closed its end by the time stdin reaches EOF.
		_, _ = io.Copy(io.Discard, os.Stdin)
		fmt.Println("after")
		fmt.Fprintln(os.Stderr, "after")
		log.Print("after")
		os.Exit(0)
	}

	output, childOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDetachOutputSurvivesClosedCaller$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	cmd.Stdout = childOutput
	cmd.Stderr = childOutput
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = childOutput.Close()

	// The child is still running, so EOF proves it released the pipe.
	if err := output.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(output)
	if err != nil {
		t.Errorf("the child kept its caller's output open: %v", err)
	}
	if string(data) != "before\n" {
		t.Errorf("output = %q, want only the line before detaching", data)
	}
	_ = output.Close()
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("writing after the caller went away: %v", err)
	}
}
