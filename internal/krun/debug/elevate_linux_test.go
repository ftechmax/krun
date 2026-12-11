//go:build linux

package debug

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStartElevatedProcessUsesSudo(t *testing.T) {
	for _, exitCode := range []string{"0", "7"} {
		t.Run("sudo exit "+exitCode, func(t *testing.T) {
			dir := t.TempDir()
			capture := filepath.Join(dir, "args")
			stub := "#!/bin/sh\nprintf '%s\\000' \"$@\" > \"$KRUN_TEST_SUDO_ARGS\"\nexit \"$KRUN_TEST_SUDO_EXIT\"\n"
			if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			t.Setenv("KRUN_TEST_SUDO_ARGS", capture)
			t.Setenv("KRUN_TEST_SUDO_EXIT", exitCode)

			err := startElevatedProcess("/tmp/krun helper;literal", []string{"hosts-daemon", "--socket", "/tmp/hosts socket;literal"})
			if exitCode == "0" {
				if err != nil {
					t.Fatalf("start hosts writer: %v", err)
				}
			} else {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
					t.Fatalf("expected sudo exit status 7, got %v", err)
				}
			}

			data, err := os.ReadFile(capture)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
			want := []string{"-b", "--", "/tmp/krun helper;literal", "hosts-daemon", "--socket", "/tmp/hosts socket;literal"}
			if !slices.Equal(got, want) {
				t.Fatalf("sudo arguments = %q, want %q", got, want)
			}
		})
	}
}

func TestStartElevatedProcessRequiresSudo(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	err := startElevatedProcess("/tmp/krun-helper", []string{"hosts-daemon"})
	if err == nil || !strings.Contains(err.Error(), "install sudo") {
		t.Fatalf("expected an instruction to install sudo, got %v", err)
	}
}

// sudo -b leaves a process behind for as long as the hosts writer runs. It must
// not hold krun's own stdout or stderr, or `$(krun debug enable ...)` hangs.
func TestStartElevatedProcessReleasesCallerOutput(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	stub := "#!/bin/sh\necho 'sudo notice' >&2\n/bin/sleep 60 &\necho $! > \"$KRUN_TEST_PID\"\n"
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("KRUN_TEST_PID", pidFile)
	t.Cleanup(func() {
		if pid, err := os.ReadFile(pidFile); err == nil {
			_ = exec.Command("/bin/kill", strings.TrimSpace(string(pid))).Run()
		}
	})

	// The test binary stands in for krun, running in its own process so that
	// its output closes only when every holder has let go.
	const childEnv = "KRUN_TEST_ELEVATE_CHILD"
	output, childOutput, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = output.Close() }()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartElevatedProcessChild$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	cmd.Stdout = childOutput
	cmd.Stderr = childOutput
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = childOutput.Close()

	if err := output.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(output)
	if err != nil {
		t.Fatalf("output is still held after the CLI exited: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v\n%s", err, data)
	}
	if !strings.Contains(string(data), "sudo notice") {
		t.Fatalf("sudo's output was not relayed: %q", data)
	}
}

func TestStartElevatedProcessChild(t *testing.T) {
	if os.Getenv("KRUN_TEST_ELEVATE_CHILD") == "" {
		t.Skip("run by TestStartElevatedProcessReleasesCallerOutput")
	}
	if err := startElevatedProcess("/tmp/krun-helper", []string{"hosts-daemon"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // Let the relay copy sudo's output.
}

func TestStartElevatedProcessShowsSudoFailure(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\necho 'user is not in the sudoers file' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	captured, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = writer
	startErr := startElevatedProcess("/tmp/krun-helper", []string{"hosts-daemon"})
	os.Stderr = original
	_ = writer.Close()

	if startErr == nil {
		t.Fatal("expected sudo's failure to be returned")
	}
	data, err := io.ReadAll(captured)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "not in the sudoers file") {
		t.Fatalf("sudo's reason was lost: %q", data)
	}
}
