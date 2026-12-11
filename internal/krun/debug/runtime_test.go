package debug

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cfg "github.com/ftechmax/krun/internal/config"
	"github.com/ftechmax/krun/internal/managerauth"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	legacyRolePath    = "/apis/rbac.authorization.k8s.io/v1/namespaces/krun-system/roles/krun-traffic-manager-auth"
	legacyBindingPath = "/apis/rbac.authorization.k8s.io/v1/namespaces/krun-system/rolebindings/krun-traffic-manager-auth"
	managerPath       = "/apis/apps/v1/namespaces/krun-system/deployments/krun-traffic-manager"
)

const runtimeManifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: krun-traffic-manager
  namespace: krun-system
spec:
  template:
    spec:
      containers:
        - name: manager
          image: docker.io/ftechmax/krun-traffic-manager:9.9.9
          env:
            - name: KRUN_AGENT_IMAGE
              value: docker.io/ftechmax/krun-traffic-agent:9.9.9
`

// fakeCluster serves the few API endpoints the runtime commands use. Its
// objects are keyed by request path.
type fakeCluster struct {
	mu       sync.Mutex
	objects  map[string]bool
	denied   map[string]bool
	requests []string
	applied  string
}

func (c *fakeCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/runtime.yaml":
		_, _ = io.WriteString(w, runtimeManifest)
		return
	case "/api":
		_, _ = io.WriteString(w, `{"kind":"APIVersions","versions":[]}`)
		return
	case "/apis":
		_, _ = io.WriteString(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}]}`)
		return
	case "/apis/apps/v1":
		_, _ = io.WriteString(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"apps/v1","resources":[{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get","patch","delete"]}]}`)
		return
	}

	c.requests = append(c.requests, r.Method+" "+r.URL.Path)
	switch {
	case c.denied[r.URL.Path]:
		writeStatus(w, http.StatusForbidden, "Forbidden")
	case r.Method == http.MethodPatch:
		body, _ := io.ReadAll(r.Body)
		c.applied = string(body)
		c.objects[r.URL.Path] = true
		_, _ = w.Write(body)
	case !c.objects[r.URL.Path]:
		writeStatus(w, http.StatusNotFound, "NotFound")
	case r.Method == http.MethodDelete:
		delete(c.objects, r.URL.Path)
		_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
	default:
		_, _ = io.WriteString(w, `{"kind":"Deployment","apiVersion":"apps/v1","metadata":{"name":"krun-traffic-manager","namespace":"krun-system"},"spec":{"replicas":1},"status":{"replicas":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}`)
	}
}

func writeStatus(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "message": reason, "code": code,
	})
}

func startCluster(t *testing.T, paths ...string) (*fakeCluster, cfg.Config) {
	t.Helper()
	cluster := &fakeCluster{objects: map[string]bool{}, denied: map[string]bool{}}
	for _, path := range paths {
		cluster.objects[path] = true
	}
	server := httptest.NewServer(cluster)
	t.Cleanup(server.Close)

	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	contents := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %q}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`, server.URL)
	if err := os.WriteFile(kubeconfig, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KRUN_MANIFEST_URL", server.URL+"/runtime.yaml")
	t.Setenv(managerTokenFileEnv, filepath.Join(dir, "krun", "manager-token"))
	return cluster, cfg.Config{KubeConfig: kubeconfig}
}

// An upgrade from 0.3.1 leaves the Secret permissions behind unless install
// deletes them.
func TestRuntimeInstallRemovesOldSecretPermissions(t *testing.T) {
	cluster, config := startCluster(t, legacyRolePath, legacyBindingPath)
	if err := RuntimeInstall(config, "9.9.9"); err != nil {
		t.Fatal(err)
	}
	if cluster.objects[legacyRolePath] || cluster.objects[legacyBindingPath] {
		t.Fatalf("old Secret permissions remain: %v", cluster.objects)
	}
	if !cluster.objects[managerPath] {
		t.Fatal("the traffic manager was not applied")
	}

	tokenPath, err := resolveManagerTokenPath()
	if err != nil {
		t.Fatal(err)
	}
	token, err := managerauth.ReadLocalToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cluster.applied, managerauth.Digest(token)) {
		t.Fatalf("the applied manager lacks the token verifier: %s", cluster.applied)
	}
	if strings.Contains(cluster.applied, token) {
		t.Fatal("the bearer token itself was sent to the cluster")
	}
	if !strings.Contains(cluster.applied, "krun-traffic-agent:9.9.9") {
		t.Fatalf("the pinned agent image was lost: %s", cluster.applied)
	}
}

func TestRuntimeInstallOnFreshCluster(t *testing.T) {
	_, config := startCluster(t)
	if err := RuntimeInstall(config, "9.9.9"); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeInstallFailsWhenPermissionsCannotBeRemoved(t *testing.T) {
	cluster, config := startCluster(t, legacyRolePath, legacyBindingPath)
	cluster.denied[legacyBindingPath] = true
	if err := RuntimeInstall(config, "9.9.9"); err == nil || !strings.Contains(err.Error(), "krun-traffic-manager-auth") {
		t.Fatalf("error = %v, want the RoleBinding that could not be removed", err)
	}
}

func TestRuntimeInstallFailsWhenApplyIsDenied(t *testing.T) {
	cluster, config := startCluster(t, legacyRolePath, legacyBindingPath)
	cluster.denied[managerPath] = true
	if err := RuntimeInstall(config, "9.9.9"); err == nil || !strings.Contains(err.Error(), "apply manifests") {
		t.Fatalf("error = %v, want an apply error", err)
	}
	if !cluster.objects[legacyRolePath] {
		t.Fatal("a failed install removed permissions the running manager may still need")
	}
}

func TestRuntimeInstallFailsWithoutManifest(t *testing.T) {
	cluster, config := startCluster(t)
	t.Setenv("KRUN_MANIFEST_URL", os.Getenv("KRUN_MANIFEST_URL")+".missing")
	if err := RuntimeInstall(config, "9.9.9"); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatalf("error = %v, want a manifest download error", err)
	}
	if slices.ContainsFunc(cluster.requests, func(request string) bool { return strings.HasPrefix(request, "PATCH ") }) {
		t.Fatalf("install changed the cluster without a manifest: %v", cluster.requests)
	}
}

func TestRuntimeStatus(t *testing.T) {
	cluster, config := startCluster(t)
	if err := RuntimeStatus(config); err != nil {
		t.Fatalf("a missing runtime is a status, not a failure: %v", err)
	}
	cluster.objects[managerPath] = true
	if err := RuntimeStatus(config); err != nil {
		t.Fatal(err)
	}
	cluster.denied[managerPath] = true
	if err := RuntimeStatus(config); err == nil {
		t.Fatal("a refused status request must fail")
	}
}

func TestRuntimeUninstall(t *testing.T) {
	cluster, config := startCluster(t, managerPath)
	if err := RuntimeUninstall(config, "9.9.9"); err != nil {
		t.Fatal(err)
	}
	if cluster.objects[managerPath] {
		t.Fatal("the traffic manager was not deleted")
	}
	if err := RuntimeUninstall(config, "9.9.9"); err != nil {
		t.Fatalf("repeated uninstall: %v", err)
	}
	cluster.denied[managerPath] = true
	if err := RuntimeUninstall(config, "9.9.9"); err == nil {
		t.Fatal("a refused delete must fail")
	}
}

func TestRemoveLegacyAuthRBAC(t *testing.T) {
	ctx := context.Background()
	meta := metav1.ObjectMeta{Name: "krun-traffic-manager-auth", Namespace: "krun-system"}
	other := metav1.ObjectMeta{Name: "someone-elses", Namespace: "krun-system"}

	clientset := kubefake.NewClientset(
		&rbacv1.Role{ObjectMeta: meta}, &rbacv1.RoleBinding{ObjectMeta: meta},
		&rbacv1.Role{ObjectMeta: other}, &rbacv1.RoleBinding{ObjectMeta: other},
	)
	for range 2 { // The second run finds nothing to delete.
		if err := removeLegacyAuthRBAC(ctx, clientset); err != nil {
			t.Fatal(err)
		}
	}
	roles, err := clientset.RbacV1().Roles("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := clientset.RbacV1().RoleBindings("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(roles.Items) != 1 || roles.Items[0].Name != other.Name || len(bindings.Items) != 1 || bindings.Items[0].Name != other.Name {
		t.Fatalf("remaining roles %v, bindings %v; want only %s", roles.Items, bindings.Items, other.Name)
	}

	for _, resource := range []string{"roles", "rolebindings"} {
		denied := k8serrors.NewForbidden(schema.GroupResource{Resource: resource}, meta.Name, errors.New("denied"))
		clientset := kubefake.NewClientset()
		clientset.PrependReactor("delete", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, denied
		})
		if err := removeLegacyAuthRBAC(ctx, clientset); !errors.Is(err, denied) {
			t.Errorf("%s: error = %v, want %v", resource, err, denied)
		}
	}
}

func managerDeployment(generation int64, pullPolicy corev1.PullPolicy) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: managerName, Namespace: runtimeNamespace, Generation: generation},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "manager", Image: "registry:5000/krun-traffic-manager:latest", ImagePullPolicy: pullPolicy}},
		}}},
	}
}

// Reinstalling a moving :latest tag must pull the new image; reinstalling a
// pinned release must not restart the manager and end its sessions.
func TestRestartManagerIfUnchanged(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		live        *appsv1.Deployment
		before      int64
		wantRestart bool
	}{
		{"fresh install", managerDeployment(1, corev1.PullAlways), 0, false},
		{"template changed", managerDeployment(3, corev1.PullAlways), 2, false},
		{"pinned image unchanged", managerDeployment(2, corev1.PullIfNotPresent), 2, false},
		{"moving tag unchanged", managerDeployment(2, corev1.PullAlways), 2, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			clientset := kubefake.NewClientset(test.live)
			restarted, err := restartManagerIfUnchanged(ctx, clientset, test.before, now)
			if err != nil {
				t.Fatal(err)
			}
			if restarted != test.wantRestart {
				t.Fatalf("restarted = %v, want %v", restarted, test.wantRestart)
			}
			dep, err := clientset.AppsV1().Deployments(runtimeNamespace).Get(ctx, managerName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got := dep.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"]
			want := ""
			if test.wantRestart {
				want = now.Format(time.RFC3339)
			}
			if got != want {
				t.Fatalf("restartedAt = %q, want %q", got, want)
			}
		})
	}

	t.Run("refused restart", func(t *testing.T) {
		clientset := kubefake.NewClientset(managerDeployment(2, corev1.PullAlways))
		denied := k8serrors.NewForbidden(schema.GroupResource{Resource: "deployments"}, managerName, errors.New("denied"))
		clientset.PrependReactor("patch", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, denied
		})
		if _, err := restartManagerIfUnchanged(ctx, clientset, 2, now); !errors.Is(err, denied) {
			t.Fatalf("error = %v, want %v", err, denied)
		}
	})
}

func TestManagerGeneration(t *testing.T) {
	ctx := context.Background()
	if got := managerGeneration(ctx, kubefake.NewClientset()); got != 0 {
		t.Fatalf("generation on a fresh cluster = %d, want 0", got)
	}
	if got := managerGeneration(ctx, kubefake.NewClientset(managerDeployment(4, corev1.PullAlways))); got != 4 {
		t.Fatalf("generation = %d, want 4", got)
	}
}

func TestManagerRolledOut(t *testing.T) {
	tests := []struct {
		name   string
		status appsv1.DeploymentStatus
		want   bool
	}{
		{"not observed yet", appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}, false},
		{"new pod starting, old pod serving", appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}, false},
		{"new pod not available", appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1}, false},
		{"rolled out", appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dep := managerDeployment(2, corev1.PullAlways)
			dep.Status = test.status
			if got := managerRolledOut(dep); got != test.want {
				t.Fatalf("managerRolledOut = %v, want %v", got, test.want)
			}
		})
	}
}
