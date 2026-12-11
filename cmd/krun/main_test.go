package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testProject = `{"services":[{"name":"api","path":"."}]}`

// useSource points krun at a source directory. Test binaries run from a
// go-build directory, where krun reads krun-config.json from the working
// directory.
func useSource(t *testing.T, source string) {
	t.Helper()
	dir := t.TempDir()
	config := fmt.Sprintf(`{"source":{"path":%q,"search_depth":1},"local_registry":"registry:5000","remote_registry":"registry:5000"}`, source)
	if err := os.WriteFile(filepath.Join(dir, "krun-config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
}

func newSource(t *testing.T) string {
	t.Helper()
	source := t.TempDir()
	overlay := filepath.Join(source, "app", "k8s", "overlays", "local")
	if err := os.MkdirAll(overlay, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(source, "app", "krun.json"):    testProject,
		filepath.Join(overlay, "kustomization.yaml"): "resources: [config.yaml]\n",
		filepath.Join(overlay, "config.yaml"):        "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app\n  namespace: default\n",
	}
	for path, contents := range files {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return source
}

// failingKubeconfig returns a kubeconfig for an API server that refuses every
// request.
func failingKubeconfig(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	contents := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %q}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`, server.URL)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func runCommand(args ...string) error {
	command := newRootCommand()
	command.SetArgs(args)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	return command.Execute()
}

func TestCommandsFailForUnknownTargets(t *testing.T) {
	useSource(t, newSource(t))
	for _, args := range [][]string{
		{"build", "missing"},
		{"deploy", "missing"},
		{"delete", "missing"},
		{"debug", "enable", "missing"},
		{"debug", "disable", "missing"},
	} {
		err := runCommand(args...)
		if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "missing") {
			t.Errorf("krun %s: error = %v, want an unknown target error", strings.Join(args, " "), err)
		}
	}
}

func TestCommandsFailWhenClusterRefuses(t *testing.T) {
	useSource(t, newSource(t))
	kubeconfig := failingKubeconfig(t)
	t.Setenv("KRUN_MANAGER_TOKEN_FILE", filepath.Join(t.TempDir(), "krun", "manager-token"))
	t.Setenv("KRUN_MANIFEST_URL", "http://127.0.0.1:1/manifest.yaml")
	for _, args := range [][]string{
		{"deploy", "app"},
		{"delete", "app"},
		{"build", "app"},
		{"debug", "runtime", "install"},
		{"debug", "runtime", "status"},
		{"debug", "runtime", "uninstall"},
	} {
		if err := runCommand(append([]string{"--kubeconfig", kubeconfig}, args...)...); err == nil {
			t.Errorf("krun %s succeeded against a failing cluster", strings.Join(args, " "))
		}
	}
}

func TestCommandsFailWhenSetupFails(t *testing.T) {
	t.Run("missing source directory", func(t *testing.T) {
		useSource(t, filepath.Join(t.TempDir(), "missing"))
		if err := runCommand("list"); err == nil || !strings.Contains(err.Error(), "discover services") {
			t.Fatalf("error = %v, want a service discovery error", err)
		}
	})
	t.Run("missing config", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := runCommand("list"); err == nil || !strings.Contains(err.Error(), "krun-config.json") {
			t.Fatalf("error = %v, want a config error", err)
		}
	})
}

func TestListSucceeds(t *testing.T) {
	useSource(t, newSource(t))
	if err := runCommand("list"); err != nil {
		t.Fatal(err)
	}
}
