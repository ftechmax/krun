package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	cfg "github.com/ftechmax/krun/internal/config"
	"github.com/ftechmax/krun/internal/krun/build"
	"github.com/ftechmax/krun/internal/krun/debug"
	"github.com/ftechmax/krun/internal/krun/deploy"
	"github.com/ftechmax/krun/internal/utils"
	"github.com/spf13/cobra"
)

var (
	config   = cfg.Config{}
	version  = "debug" // will be set by the build system
	services = []cfg.Service{}
)

var kubeConfigPath string
var overlay string

func main() {
	if err := newRootCommand().Execute(); err != nil {
		utils.Errf("%s", err)
		os.Exit(1)
	}
}

func newRootCommand() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "krun",
		Short:         "krun CLI",
		Long:          `krun [global options] <command> [command options] <service>`,
		SilenceErrors: true, // main prints the error.
	}
	rootCmd.PersistentFlags().StringVar(&kubeConfigPath, "kubeconfig", "", "Path to kubeconfig file")

	rootCmd.AddCommand(
		&cobra.Command{
			Use:   "version",
			Short: "Show version information",
			Run: func(cmd *cobra.Command, args []string) {
				fmt.Println(version)
			},
		},
		&cobra.Command{
			Use:     "list",
			Short:   "List all services or projects",
			PreRunE: initialize,
			RunE:    handleList,
			Example: "krun list",
		},
	)

	buildCmd := &cobra.Command{
		Use:     "build <project|service>",
		Short:   "Build a project or specific service",
		Args:    cobra.MinimumNArgs(1),
		PreRunE: initialize,
		RunE:    handleBuild,
	}
	buildCmd.Flags().Bool("force", false, "Force build even if up to date")
	buildCmd.Flags().Bool("flush", false, "Delete build cache")
	rootCmd.AddCommand(buildCmd)

	deployCmd := &cobra.Command{
		Use:     "deploy <project>",
		Short:   "Deploy a project",
		Args:    cobra.MinimumNArgs(1),
		PreRunE: initialize,
		RunE:    handleDeploy,
	}
	deployCmd.Flags().Bool("use-remote-registry", false, "Use remote registry for deploy")
	deployCmd.Flags().Bool("no-restart", false, "Skip rollout restart after apply")
	deployCmd.Flags().Bool("create-namespace", false, "Create target namespaces if they do not exist")
	deployCmd.Flags().StringVar(&overlay, "overlay", "local", "Overlay name under the project's overlays_dir")
	rootCmd.AddCommand(deployCmd)

	deleteCmd := &cobra.Command{
		Use:     "delete <project>",
		Aliases: []string{"remove"},
		Short:   "Delete a project",
		Args:    cobra.MinimumNArgs(1),
		PreRunE: initialize,
		RunE:    handleDelete,
		Example: "krun delete myproject",
	}
	deleteCmd.Flags().StringVar(&overlay, "overlay", "local", "Overlay name under the project's overlays_dir")
	rootCmd.AddCommand(deleteCmd)

	debugCmd := &cobra.Command{
		Use:               "debug",
		Short:             "Debug commands",
		PersistentPreRunE: initialize,
	}
	debugListCmd := &cobra.Command{
		Use:   "list",
		Short: "List active debug sessions",
		RunE:  func(*cobra.Command, []string) error { return debug.List(config) },
	}
	debugEnableCmd := &cobra.Command{
		Use:   "enable <service>",
		Short: "Enable debug mode for a service",
		Args:  cobra.MinimumNArgs(1),
		RunE:  handleDebugEnable,
	}
	debugEnableCmd.Flags().String("container", "", "Container to export the environment from (overrides krun.json)")
	debugDisableCmd := &cobra.Command{
		Use:   "disable <service>",
		Short: "Disable debug mode for a service",
		Args:  cobra.MinimumNArgs(1),
		RunE:  handleDebugDisable,
	}
	debugHelperCmd := &cobra.Command{
		Use:   "helper",
		Short: "Inspect local debug helper daemon",
	}
	debugHelperStatusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check local debug helper daemon status",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return debug.HelperStatus(config) },
	}
	debugRuntimeCmd := &cobra.Command{
		Use:   "runtime",
		Short: "Manage krun debug runtime components",
	}
	debugRuntimeInstallCmd := &cobra.Command{
		Use:   "install",
		Short: "Install or upgrade debug runtime in the cluster",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return debug.RuntimeInstall(config, version) },
	}
	debugRuntimeStatusCmd := &cobra.Command{
		Use:   "status",
		Short: "Check debug runtime status in the cluster",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return debug.RuntimeStatus(config) },
	}
	debugRuntimeUninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Uninstall debug runtime from the cluster",
		Args:  cobra.NoArgs,
		RunE:  func(*cobra.Command, []string) error { return debug.RuntimeUninstall(config, version) },
	}
	debugRuntimeCmd.AddCommand(debugRuntimeInstallCmd, debugRuntimeStatusCmd, debugRuntimeUninstallCmd)
	var stopConfig *cfg.Config
	debugHelperStopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the local debug helper daemon",
		Args:  cobra.NoArgs,
		// stop must work even when the configuration cannot be loaded; it then
		// only skips removing the sessions' .env files.
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			if err := initialize(cmd, args); err != nil {
				utils.Warnf("warning: %v", err)
				return
			}
			stopConfig = &config
		},
		RunE: func(*cobra.Command, []string) error { return debug.HelperStop(stopConfig) },
	}
	debugHelperCmd.AddCommand(debugHelperStatusCmd, debugHelperStopCmd)
	debugCmd.AddCommand(debugListCmd, debugEnableCmd, debugDisableCmd, debugHelperCmd, debugRuntimeCmd)
	rootCmd.AddCommand(debugCmd)

	return rootCmd
}

func initialize(cmd *cobra.Command, _ []string) error {
	// The arguments are valid by now, so a failure is not a usage error.
	cmd.SilenceUsage = true

	krunConfig, err := cfg.ParseKrunConfig()
	if err != nil {
		return fmt.Errorf("parse krun-config.json: %w", err)
	}

	config = cfg.Config{
		KrunConfig: krunConfig,
		Version:    version,
		Overlay:    overlay,
	}

	if kubeConfigPath != "" {
		config.KubeConfig = filepath.ToSlash(kubeConfigPath)
	} else {
		dirname, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("get user home directory: %w", err)
		}
		// set default kubeconfig path
		config.KubeConfig = filepath.ToSlash(dirname + "/.kube/config")
	}

	config.Registry = config.LocalRegistry

	services, config.Projects, err = cfg.DiscoverServices(krunConfig.Path, krunConfig.SearchDepth)
	if err != nil {
		return fmt.Errorf("discover services: %w", err)
	}
	return nil
}

func handleList(cmd *cobra.Command, args []string) error {
	if len(services) == 0 {
		utils.Warnf("No services found")
		return nil
	}

	fmt.Println("Services")
	fmt.Println("--------")
	for _, service := range services {
		fmt.Println(service.Name)
	}
	fmt.Println("")

	fmt.Println("Projects")
	fmt.Println("--------")
	for _, project := range slices.Sorted(maps.Keys(config.Projects)) {
		fmt.Println(project)
	}
	fmt.Println("")
	return nil
}

func handleBuild(cmd *cobra.Command, args []string) error {
	forceBuild, _ := cmd.Flags().GetBool("force")
	flush, _ := cmd.Flags().GetBool("flush")
	argServiceName := args[0]
	serviceName, projectName, err := getServiceNameAndProject(argServiceName)
	if err != nil {
		return err
	}
	servicesToBuild := []cfg.Service{}
	for _, s := range services {
		if s.Project == projectName && (serviceName == "" || s.Name == serviceName) {
			servicesToBuild = append(servicesToBuild, s)
		}
	}
	return build.Build(projectName, servicesToBuild, forceBuild, flush, config)
}

func handleDeploy(cmd *cobra.Command, args []string) error {
	useRemote, _ := cmd.Flags().GetBool("use-remote-registry")
	noRestart, _ := cmd.Flags().GetBool("no-restart")
	createNamespace, _ := cmd.Flags().GetBool("create-namespace")
	argServiceName := args[0]
	if useRemote {
		config.Registry = config.RemoteRegistry
	}
	_, projectName, err := getServiceNameAndProject(argServiceName)
	if err != nil {
		return err
	}
	return deploy.Deploy(projectName, config, !noRestart, createNamespace)
}

func handleDelete(cmd *cobra.Command, args []string) error {
	argServiceName := args[0]
	_, projectName, err := getServiceNameAndProject(argServiceName)
	if err != nil {
		return err
	}
	return deploy.Delete(projectName, config)
}

func handleDebugEnable(cmd *cobra.Command, args []string) error {
	containerName, _ := cmd.Flags().GetString("container")

	service, err := findService(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("Enabling debug mode for service %s\n", service.Name)
	return debug.Enable(service, config, containerName)
}

func handleDebugDisable(cmd *cobra.Command, args []string) error {
	service, err := findService(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("Disabling debug mode for service %s\n", service.Name)
	return debug.Disable(service, config)
}

func findService(name string) (cfg.Service, error) {
	for _, service := range services {
		if service.Name == name {
			return service, nil
		}
	}
	return cfg.Service{}, fmt.Errorf("service not found: %s", name)
}

func getServiceNameAndProject(name string) (string, string, error) {
	for _, service := range services {
		if service.Name == name {
			return service.Name, service.Project, nil
		}
		if service.Project == name {
			return "", service.Project, nil
		}
	}
	return "", "", fmt.Errorf("service or project '%s' not found.\nRun krun list to show available options", name)
}
