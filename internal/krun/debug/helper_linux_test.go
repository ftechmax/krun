package debug

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	cfg "github.com/ftechmax/krun/internal/config"
	"github.com/ftechmax/krun/internal/contracts"
	"github.com/ftechmax/krun/internal/helperipc"
)

// serveHelper runs a stand-in helper on a private runtime directory. Only the
// read-only commands are tested here: enable, disable and stop also reach the
// hosts writer, whose socket path is shared by the whole machine.
func serveHelper(t *testing.T, handler http.Handler) {
	t.Helper()
	// Unix socket paths are short, so t.TempDir is not an option.
	dir, err := os.MkdirTemp("", "krun")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)

	listener, err := helperipc.Listen(helperipc.DefaultEndpoint())
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func helperHandler(sessionsStatus int, sessions string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"version":"9.9.9"}`))
	})
	mux.HandleFunc("GET /v1/debug/sessions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(sessionsStatus)
		_, _ = w.Write([]byte(sessions))
	})
	return mux
}

func TestHelperSessionCommands(t *testing.T) {
	active := `{"sessions":[{"session_key":"app/api","state":"` + contracts.HelperSessionStateCleanupPending +
		`","context":{"name":"api","namespace":"default","intercept_port":5000,"service_dependencies":[{"host":"db.default.svc","port":5432}]}}]}`
	for _, tc := range []struct {
		name    string
		handler http.Handler
		fails   bool
	}{
		{"no sessions", helperHandler(http.StatusOK, `{"sessions":[]}`), false},
		{"active session", helperHandler(http.StatusOK, active), false},
		{"helper error", helperHandler(http.StatusInternalServerError, `{"message":"broken"}`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveHelper(t, tc.handler)
			config := cfg.Config{Version: "9.9.9"}
			if err := List(config); (err != nil) != tc.fails {
				t.Errorf("List error = %v, want failure %v", err, tc.fails)
			}
			if err := HelperStatus(config); (err != nil) != tc.fails {
				t.Errorf("HelperStatus error = %v, want failure %v", err, tc.fails)
			}
		})
	}
}

func TestHelperStatusReportsStoppedHelper(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if err := HelperStatus(cfg.Config{}); err != nil {
		t.Fatalf("a stopped helper is a status, not a failure: %v", err)
	}
}

func TestListFailsWithoutManagerToken(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv(managerTokenFileEnv, t.TempDir()+"/missing")
	if err := List(cfg.Config{}); err == nil {
		t.Fatal("expected an error when the helper cannot be started")
	}
}

// stop ends a session's local side, so its .env goes as on disable, but only
// where the configuration places it.
func TestRemoveSessionEnvFiles(t *testing.T) {
	root := t.TempDir()
	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("A=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	known := write(filepath.Join(root, "shop", "src", "api", ".env"))
	unknown := write(filepath.Join(root, "gone", ".env"))
	session := func(project, path string) contracts.HelperDebugSession {
		return contracts.HelperDebugSession{Context: cfg.Service{Name: project + "-api", Project: project, Path: path}}
	}
	sessions := []contracts.HelperDebugSession{
		session("shop", "api"),
		session("gone", "gone"),    // Without the project check this resolves to unknown.
		session("shop", "missing"), // Already removed: not an error.
	}

	removeSessionEnvFiles(nil, sessions)
	if _, err := os.Stat(known); err != nil {
		t.Fatalf("without a configuration the .env must stay: %v", err)
	}

	config := &cfg.Config{Projects: map[string]cfg.Project{"shop": {Path: "shop/src"}}}
	config.Path = root
	removeSessionEnvFiles(config, sessions)
	if _, err := os.Stat(known); !os.IsNotExist(err) {
		t.Fatalf("the session's .env remains: %v", err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Fatalf("a .env of an unknown project was touched: %v", err)
	}
}
