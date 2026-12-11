package debug

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	cfg "github.com/ftechmax/krun/internal/config"
	"github.com/ftechmax/krun/internal/contracts"
	"github.com/ftechmax/krun/internal/helperipc"
	deploy "github.com/ftechmax/krun/internal/krun/deploy"
	"github.com/ftechmax/krun/internal/kube"
	"github.com/ftechmax/krun/internal/managerauth"
	"github.com/ftechmax/krun/internal/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	// healthTimeout bounds the liveness probe; listTimeout the cheap reads.
	// commandTimeout covers enable/disable, whose helper-side work includes
	// a 10s ready-verify per dependency port-forward, a 10s manager session
	// call, and the sidecar injection — well beyond a generic 5s budget.
	healthTimeout       = 2 * time.Second
	listTimeout         = 5 * time.Second
	commandTimeout      = 60 * time.Second
	managerTokenFileEnv = "KRUN_MANAGER_TOKEN_FILE"
	runtimeNamespace    = "krun-system"
	managerName         = "krun-traffic-manager"
)

func List(config cfg.Config) error {
	if err := ensureHelperStarted(config); err != nil {
		return fmt.Errorf("helper unreachable: %w", err)
	}

	sessions, err := helperListSessions()
	if err != nil {
		return fmt.Errorf("cannot list debug sessions via helper: %w", err)
	}

	if len(sessions) == 0 {
		utils.Warnf("No active debug sessions")
		return nil
	}

	fmt.Println("Active debug sessions")
	fmt.Println("---------------------")
	for _, session := range sessions {
		fmt.Printf("Service: %s (namespace: %s)\n", session.Context.Name, session.Context.Namespace)
		if session.State == contracts.HelperSessionStateCleanupPending {
			utils.Warnf("State: cleanup pending")
		}
		fmt.Printf("Intercept port: %d\n", session.Context.InterceptPort)
		fmt.Println("Service dependencies:")

		if len(session.Context.ServiceDependencies) == 0 {
			fmt.Println("  (none)")
		} else {
			for _, dependency := range session.Context.ServiceDependencies {
				fmt.Printf("  - %s:%d\n", dependency.Host, dependency.Port)
			}
		}
		fmt.Println("")
	}
	return nil
}

func Enable(service cfg.Service, config cfg.Config, containerName string) error {
	if err := ensureHostsDaemon(); err != nil {
		return fmt.Errorf("cannot start hosts writer: %w", err)
	}

	if err := ensureHelperStarted(config); err != nil {
		return fmt.Errorf("cannot start helper: %w", err)
	}

	_, err := helperCall[contracts.HelperResponse](http.MethodPost, "/v1/debug/enable", service, commandTimeout)
	if err != nil {
		return fmt.Errorf("cannot apply debug enable via helper: %w", err)
	}

	utils.Okf("Session created")

	if err := deploy.CreateEnvFile(service, config, containerName); err != nil {
		utils.Warnf("warning: could not create env file: %v", err)
	}
	return nil
}

func Disable(service cfg.Service, config cfg.Config) error {
	if err := ensureHostsDaemon(); err != nil {
		return fmt.Errorf("cannot start hosts writer: %w", err)
	}

	if err := ensureHelperStarted(config); err != nil {
		return fmt.Errorf("cannot start helper: %w", err)
	}

	response, err := helperCall[contracts.HelperResponse](http.MethodPost, "/v1/debug/disable", service, commandTimeout)
	if err != nil {
		return fmt.Errorf("cannot apply debug disable via helper: %w", err)
	}

	if response.Message == "no active session" {
		utils.Warnf("No active debug session found")
	} else {
		utils.Okf("Session removed")
		if err := deploy.RemoveEnvFile(service, config); err != nil {
			utils.Warnf("warning: could not remove env file: %v", err)
		}
	}
	return nil
}

// HelperStatus reports the helper's state without side effects: unlike the
// other commands it never starts the helper.
func HelperStatus(config cfg.Config) error {
	helperVersion, err := helperCheckHealth()
	if err != nil {
		utils.Warnf("helper is not running")
		fmt.Printf("endpoint: %s\n", helperipc.DefaultEndpoint())
		fmt.Println(hostsStatusLine())
		return nil
	}

	utils.Okf("helper is running")
	fmt.Printf("endpoint: %s\n", helperipc.DefaultEndpoint())
	fmt.Printf("kubeconfig: %s\n", config.KubeConfig)
	fmt.Println(hostsStatusLine())
	if strings.TrimSpace(helperVersion) != "" {
		fmt.Printf("helper version: %s\n", helperVersion)
	}
	warnOnHelperSkew(config.Version, helperVersion)

	sessions, err := helperListSessions()
	if err != nil {
		return fmt.Errorf("list debug sessions: %w", err)
	}
	if len(sessions) == 0 {
		fmt.Println("Active debug sessions: none")
		return nil
	}
	fmt.Println("Active debug sessions:")
	for _, session := range sessions {
		suffix := ""
		if session.State == contracts.HelperSessionStateCleanupPending {
			suffix = " [cleanup pending]"
		}
		fmt.Printf("  - %s (intercept port %d)%s\n", session.Context.Name, session.Context.InterceptPort, suffix)
	}
	return nil
}

// HelperStop stops the hosts writer and the helper. Sessions stay in the
// cluster, but their local side ends, so their .env files are removed as
// disable removes them. config is nil when krun-config.json could not be
// loaded; stop must still work then, and leaves the .env files in place.
func HelperStop(config *cfg.Config) error {
	// Stop the privileged writer first: it strips krun's hosts block as it
	// exits, so this is also how a developer reclaims their hosts file. A
	// writer that cannot be stopped must not keep the helper running.
	stopped, hostsErr := stopHostsDaemon()
	switch {
	case hostsErr != nil:
		hostsErr = fmt.Errorf("stop hosts writer: %w", hostsErr)
	case stopped:
		utils.Okf("hosts writer stopped")
	default:
		fmt.Println(hostsStatusLine())
	}

	if _, err := helperCheckHealth(); err != nil {
		utils.Warnf("helper is not running")
		return hostsErr
	}

	sessions, listErr := helperListSessions()
	if _, err := helperCall[contracts.HelperResponse](http.MethodPost, "/v1/shutdown", nil, listTimeout); err != nil {
		return errors.Join(hostsErr, fmt.Errorf("stop helper: %w", err))
	}
	utils.Okf("helper is shutting down")

	if listErr != nil {
		utils.Warnf("warning: could not list debug sessions, so their .env files remain: %v", listErr)
	} else {
		removeSessionEnvFiles(config, sessions)
	}
	return hostsErr
}

// removeSessionEnvFiles removes the .env file of each session whose project
// the config still knows. A file it cannot place is left alone.
func removeSessionEnvFiles(config *cfg.Config, sessions []contracts.HelperDebugSession) {
	for _, session := range sessions {
		service := session.Context
		if config == nil {
			utils.Warnf("warning: krun-config.json not loaded, so the .env file of %s remains", service.Name)
			continue
		}
		if _, ok := config.Projects[service.Project]; !ok {
			utils.Warnf("warning: project %q of %s not found, so its .env file remains", service.Project, service.Name)
			continue
		}
		if err := deploy.RemoveEnvFile(service, *config); err != nil {
			utils.Warnf("warning: could not remove env file of %s: %v", service.Name, err)
		}
	}
}

func RuntimeInstall(config cfg.Config, version string) error {
	client, err := kube.NewClient(config.KubeConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}

	objs, err := loadManifestObjects(version)
	if err != nil {
		return fmt.Errorf("load manifests: %w", err)
	}

	managerTokenPath, err := resolveManagerTokenPath()
	if err != nil {
		return fmt.Errorf("resolve manager token path: %w", err)
	}
	managerToken, err := managerauth.EnsureLocalToken(managerTokenPath)
	if err != nil {
		return fmt.Errorf("initialize manager token: %w", err)
	}
	if err := configureManagerAuth(objs, managerauth.Digest(managerToken)); err != nil {
		return fmt.Errorf("configure manager authentication: %w", err)
	}

	ctx := context.Background()
	generation := managerGeneration(ctx, client.Clientset)
	if err := deploy.ApplyObjects(ctx, client, objs); err != nil {
		return fmt.Errorf("apply manifests: %w", err)
	}
	if err := removeLegacyAuthRBAC(ctx, client.Clientset); err != nil {
		return err
	}
	restarted, err := restartManagerIfUnchanged(ctx, client.Clientset, generation, time.Now())
	if err != nil {
		return err
	}
	if restarted {
		fmt.Println("Restarting the traffic manager to pull its image again...")
	}

	fmt.Println("Waiting for traffic manager to become ready...")

	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, false,
		func(ctx context.Context) (bool, error) {
			dep, err := client.Clientset.AppsV1().Deployments(runtimeNamespace).Get(ctx, managerName, metav1.GetOptions{})
			if err != nil {
				return false, nil
			}
			return managerRolledOut(dep), nil
		})
	if err != nil {
		return errors.New("traffic manager was applied but did not become ready")
	}

	utils.Okf("Traffic manager installed successfully")
	fmt.Printf("Manager token: %s\n", managerTokenPath)
	return nil
}

// managerGeneration returns the generation of the installed traffic-manager
// Deployment, or 0 when it cannot be read, as on a fresh cluster.
func managerGeneration(ctx context.Context, clientset kubernetes.Interface) int64 {
	dep, err := clientset.AppsV1().Deployments(runtimeNamespace).Get(ctx, managerName, metav1.GetOptions{})
	if err != nil {
		return 0
	}
	return dep.Generation
}

// restartManagerIfUnchanged restarts the traffic manager when applying the
// manifests left its pod template unchanged while its image is pulled Always.
// Such an image uses a moving tag, as the local overlay's :latest does, so the
// tag may now point at a new image that no running pod would ever pull.
// Pinned release images are left alone: restarting the manager ends every
// debug session.
func restartManagerIfUnchanged(ctx context.Context, clientset kubernetes.Interface, generationBefore int64, now time.Time) (bool, error) {
	if generationBefore == 0 {
		return false, nil
	}
	deployments := clientset.AppsV1().Deployments(runtimeNamespace)
	dep, err := deployments.Get(ctx, managerName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("get traffic manager: %w", err)
	}
	if dep.Generation != generationBefore || !pullsAlways(dep) {
		return false, nil
	}

	// The annotation kubectl rollout restart sets. The apply does not own it,
	// so the next apply leaves it in place.
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`,
		now.Format(time.RFC3339))
	if _, err := deployments.Patch(ctx, managerName, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
		return false, fmt.Errorf("restart traffic manager: %w", err)
	}
	return true, nil
}

func pullsAlways(dep *appsv1.Deployment) bool {
	for _, container := range dep.Spec.Template.Spec.Containers {
		if container.Name == "manager" {
			return container.ImagePullPolicy == corev1.PullAlways
		}
	}
	return false
}

// managerRolledOut reports whether the latest pod template is fully rolled
// out, as kubectl rollout status does. Until the old pods are gone they still
// count as ready, so the ready count alone passes before the new pod is up.
func managerRolledOut(dep *appsv1.Deployment) bool {
	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	status := dep.Status
	return status.ObservedGeneration >= dep.Generation &&
		status.UpdatedReplicas >= desired &&
		status.Replicas == status.UpdatedReplicas &&
		status.AvailableReplicas >= status.UpdatedReplicas
}

// removeLegacyAuthRBAC deletes the Secret permissions that releases up to
// 0.3.1 granted the traffic manager. They are no longer in the manifests, and
// applying manifests does not prune what an earlier release created.
func removeLegacyAuthRBAC(ctx context.Context, clientset kubernetes.Interface) error {
	const name = "krun-traffic-manager-auth"
	rbac := clientset.RbacV1()
	if err := rbac.RoleBindings(runtimeNamespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("remove old RoleBinding %s: %w", name, err)
	}
	if err := rbac.Roles(runtimeNamespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("remove old Role %s: %w", name, err)
	}
	return nil
}

func RuntimeStatus(config cfg.Config) error {
	client, err := kube.NewClient(config.KubeConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}

	dep, err := client.Clientset.AppsV1().Deployments(runtimeNamespace).Get(context.Background(), managerName, metav1.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			utils.Warnf("Traffic manager is not installed")
			return nil
		}
		return fmt.Errorf("get deployment: %w", err)
	}

	desired := int32(1)
	if dep.Spec.Replicas != nil {
		desired = *dep.Spec.Replicas
	}
	ready := dep.Status.ReadyReplicas

	version := "unknown"
	if len(dep.Spec.Template.Spec.Containers) > 0 {
		image := dep.Spec.Template.Spec.Containers[0].Image
		if i := strings.LastIndex(image, ":"); i != -1 {
			version = image[i+1:]
		}
	}

	if ready == desired {
		utils.Okf("Traffic manager: healthy")
	} else {
		utils.Warnf("Traffic manager: not ready (%d/%d pods ready)", ready, desired)
	}

	fmt.Printf("Version: %s\n", version)
	return nil
}

func RuntimeUninstall(config cfg.Config, version string) error {
	client, err := kube.NewClient(config.KubeConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}

	objs, err := loadManifestObjects(version)
	if err != nil {
		return fmt.Errorf("load manifests: %w", err)
	}

	if err := deploy.DeleteObjects(context.Background(), client, objs); err != nil {
		return fmt.Errorf("delete manifests: %w", err)
	}

	utils.Okf("Traffic manager uninstalled successfully")
	if managerTokenPath, pathErr := resolveManagerTokenPath(); pathErr == nil {
		if _, statErr := os.Stat(managerTokenPath); statErr == nil {
			fmt.Printf("Local manager token retained at %s\n", managerTokenPath)
		} else if os.IsNotExist(statErr) {
			fmt.Println("No local manager token existed to retain")
		}
	}
	return nil
}

func resolveManagerTokenPath() (string, error) {
	if override := strings.TrimSpace(os.Getenv(managerTokenFileEnv)); override != "" {
		return filepath.Abs(override)
	}
	return managerauth.DefaultTokenPath()
}

func configureManagerAuth(objects []*unstructured.Unstructured, digest string) error {
	for _, object := range objects {
		if object.GetAPIVersion() != "apps/v1" || object.GetKind() != "Deployment" ||
			object.GetNamespace() != runtimeNamespace || object.GetName() != managerName {
			continue
		}

		containers, found, err := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "containers")
		if err != nil || !found {
			return errors.New("traffic-manager Deployment has no containers")
		}
		for index, item := range containers {
			container, ok := item.(map[string]any)
			if !ok || container["name"] != "manager" {
				continue
			}

			env, _, err := unstructured.NestedSlice(container, "env")
			if err != nil {
				return fmt.Errorf("read traffic-manager environment: %w", err)
			}
			filtered := make([]any, 0, len(env)+1)
			for _, value := range env {
				entry, ok := value.(map[string]any)
				if ok && entry["name"] == managerauth.TokenHashEnv {
					continue
				}
				filtered = append(filtered, value)
			}
			filtered = append(filtered, map[string]any{
				"name":  managerauth.TokenHashEnv,
				"value": digest,
			})
			container["env"] = filtered
			containers[index] = container
			if err := unstructured.SetNestedSlice(object.Object, containers, "spec", "template", "spec", "containers"); err != nil {
				return fmt.Errorf("configure traffic-manager environment: %w", err)
			}
			return nil
		}
		return errors.New("traffic-manager Deployment has no manager container")
	}
	return errors.New("traffic-manager Deployment not found in runtime manifests")
}

func loadManifestObjects(version string) ([]*unstructured.Unstructured, error) {
	if version == "debug" && os.Getenv("KRUN_MANIFEST_URL") == "" {
		return deploy.RenderKustomizeObjects("deploy/runtime/overlays/local")
	}
	return fetchRemoteManifestObjects(version)
}

func fetchRemoteManifestObjects(version string) ([]*unstructured.Unstructured, error) {
	url := fmt.Sprintf("https://github.com/ftechmax/krun/releases/download/%s/krun-traffic-manager.yaml", version)
	if override := os.Getenv("KRUN_MANIFEST_URL"); override != "" {
		url = override
	}
	resp, err := http.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest from %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch manifest from %s: status %d", url, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read manifest response: %w", err)
	}

	return deploy.DecodeManifestObjects(body)
}

func ensureHelperStarted(config cfg.Config) error {
	if helperVersion, err := helperCheckHealth(); err == nil {
		warnOnHelperSkew(config.Version, helperVersion)
		return nil
	}

	if err := startHelperProcess(config); err != nil {
		return err
	}

	pollErr := wait.PollUntilContextTimeout(context.Background(), 200*time.Millisecond, 5*time.Second, false,
		func(context.Context) (bool, error) {
			helperVersion, err := helperCheckHealth()
			if err != nil {
				return false, nil
			}
			warnOnHelperSkew(config.Version, helperVersion)
			return true, nil
		})
	if pollErr != nil {
		return fmt.Errorf("helper failed to become healthy on %s", helperipc.DefaultEndpoint())
	}
	return nil
}

func startHelperProcess(config cfg.Config) error {
	helperBinaryPath, err := resolveHelperBinaryPath()
	if err != nil {
		return err
	}

	managerTokenPath, err := resolveManagerTokenPath()
	if err != nil {
		return fmt.Errorf("resolve manager token path: %w", err)
	}
	if _, err := managerauth.ReadLocalToken(managerTokenPath); err != nil {
		return fmt.Errorf("load manager token (run `krun debug runtime install` first): %w", err)
	}
	if err := checkKubernetesAPI(config.KubeConfig); err != nil {
		return err
	}

	args := []string{"--manager-token-file", managerTokenPath, "--kubeconfig", config.KubeConfig}

	if err := startBackgroundProcess(helperBinaryPath, args); err != nil {
		return fmt.Errorf("failed to start helper: %w", err)
	}
	return nil
}

func checkKubernetesAPI(kubeConfigPath string) error {
	client, err := kube.NewClient(kubeConfigPath)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), healthTimeout)
	defer cancel()
	if err := client.Clientset.Discovery().RESTClient().Get().AbsPath("/version").Do(ctx).Error(); err != nil {
		return fmt.Errorf("check Kubernetes API at %s: %w", client.RestConfig.Host, err)
	}
	return nil
}

func resolveHelperBinaryPath() (string, error) {
	helperBinaryName := "krun-helper"
	if runtime.GOOS == "windows" {
		helperBinaryName = "krun-helper.exe"
	}

	krunBinaryPath, err := utils.GetExecutablePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(krunBinaryPath), helperBinaryName), nil
}

// helperCheckHealth reports the running helper's build version.
func helperCheckHealth() (string, error) {
	response, err := helperCall[contracts.HelperResponse](http.MethodGet, "/healthz", nil, healthTimeout)
	if err != nil {
		return "", err
	}
	return response.Version, nil
}

// warnOnHelperSkew reports mixed CLI/helper builds without rejecting them.
func warnOnHelperSkew(cliVersion string, helperVersion string) {
	if helperVersion == cliVersion {
		return
	}

	utils.Warnf("WARNING: version skew - krun is %q but the running helper is %q", cliVersion, helperVersion)
	utils.Warnf("         a different krun build started the helper; restart it with: krun debug helper stop")
}

// helperCall sends one request to the helper over the local IPC endpoint and
// decodes its JSON reply. A 4xx/5xx is returned as an error carrying the
// helper's own message, which is what the CLI shows the user.
func helperCall[T any](method string, path string, payload any, timeout time.Duration) (T, error) {
	return helperipc.Call[T](helperipc.NewClient(timeout), method, path, payload)
}

func helperListSessions() ([]contracts.HelperDebugSession, error) {
	response, err := helperCall[contracts.HelperDebugSessionsResponse](http.MethodGet, "/v1/debug/sessions", nil, listTimeout)
	return response.Sessions, err
}
