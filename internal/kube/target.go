package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

// targetReadyzTimeout caps the /readyz preflight for one logical operation.
// The effective timeout is always derived from the caller's context.
var targetReadyzTimeout = 5 * time.Second

type TargetOptions struct {
	KubeconfigPath string
	ClusterName    string
}

// Target is a validated, single-context kubeconfig snapshot for the configured
// kind cluster. It is created per logical operation and must be closed by the
// caller when the operation finishes.
type Target struct {
	KindClusterName string
	Server          string
	KubeconfigPath  string

	dir        string
	restConfig *rest.Config
}

// LoadTarget loads the configured kubeconfig, validates the active context and
// cluster binding, rejects credential plugins, materializes a private snapshot,
// and checks API readiness through a bounded /readyz request.
func LoadTarget(ctx context.Context, options TargetOptions) (*Target, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	clusterName := options.ClusterName
	if clusterName == "" {
		clusterName = resolveKindClusterName()
	}
	if clusterName == "" {
		return nil, errors.New("kind cluster name is empty")
	}
	expectedContext := "kind-" + clusterName

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	if options.KubeconfigPath != "" {
		loadingRules.ExplicitPath = options.KubeconfigPath
	}
	kubeconfig, err := loadingRules.Load()
	if err != nil || kubeconfig == nil {
		return nil, errors.New("kubeconfig could not be loaded")
	}

	if err := validateTargetConfig(kubeconfig, expectedContext); err != nil {
		return nil, err
	}

	serverEndpoint := kubeconfig.Clusters[expectedContext].Server
	readyURL, err := readyzURL(serverEndpoint)
	if err != nil {
		return nil, err
	}

	if err := prepareTargetSnapshot(kubeconfig, expectedContext); err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp("", "ck-train-target-")
	if err != nil {
		return nil, errors.New("kubeconfig snapshot directory could not be created")
	}
	cleanupDir := func() {
		//nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		_ = os.Chmod(dir, 0o700)
		_ = os.RemoveAll(dir)
	}
	snapshotPath := filepath.Join(dir, "kubeconfig")

	if err := clientcmd.WriteToFile(*kubeconfig, snapshotPath); err != nil {
		cleanupDir()
		return nil, errors.New("kubeconfig snapshot could not be written")
	}
	if err := os.Chmod(snapshotPath, 0o400); err != nil {
		cleanupDir()
		return nil, errors.New("kubeconfig snapshot could not be protected")
	}
	//nolint:gosec // read/execute-only directory protects the 0400 snapshot and still allows traversal.
	if err := os.Chmod(dir, 0o500); err != nil {
		cleanupDir()
		return nil, errors.New("kubeconfig snapshot directory could not be protected")
	}

	cleanupOnError := func() {
		//nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		_ = os.Chmod(dir, 0o700)
		_ = os.RemoveAll(dir)
	}

	restConfig, err := clientcmd.BuildConfigFromFlags("", snapshotPath)
	if err != nil {
		cleanupOnError()
		return nil, errors.New("kubeconfig snapshot could not be parsed")
	}

	if err := preflightReadyz(ctx, restConfig, readyURL); err != nil {
		cleanupOnError()
		return nil, err
	}

	return &Target{
		KindClusterName: clusterName,
		Server:          serverEndpoint,
		KubeconfigPath:  snapshotPath,
		dir:             dir,
		restConfig:      restConfig,
	}, nil
}

func validateTargetConfig(kubeconfig *api.Config, expectedContext string) error {
	if kubeconfig.CurrentContext == "" {
		return errors.New("kubeconfig has no active context")
	}
	if kubeconfig.CurrentContext != expectedContext {
		return fmt.Errorf("kubeconfig active context %q does not match expected context %q", kubeconfig.CurrentContext, expectedContext)
	}

	contextConfig, ok := kubeconfig.Contexts[expectedContext]
	if !ok || contextConfig == nil {
		return fmt.Errorf("kubeconfig context %q is missing", expectedContext)
	}
	if contextConfig.Cluster != expectedContext {
		return fmt.Errorf("kubeconfig context %q references cluster %q instead of %q", expectedContext, contextConfig.Cluster, expectedContext)
	}

	clusterConfig, ok := kubeconfig.Clusters[expectedContext]
	if !ok || clusterConfig == nil {
		return fmt.Errorf("kubeconfig cluster %q is missing", expectedContext)
	}
	if _, err := validateServerEndpoint(clusterConfig.Server); err != nil {
		return err
	}

	if contextConfig.AuthInfo != "" {
		userConfig, ok := kubeconfig.AuthInfos[contextConfig.AuthInfo]
		if !ok || userConfig == nil {
			return errors.New("kubeconfig user entry is missing")
		}
		if userConfig.Exec != nil || userConfig.AuthProvider != nil {
			return errors.New("kubeconfig user uses an unsupported credential plugin")
		}
	}

	return nil
}

func validateServerEndpoint(raw string) (*url.URL, error) {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t ") {
		return nil, errors.New("kubeconfig cluster server endpoint is invalid")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil {
		return nil, errors.New("kubeconfig cluster server endpoint is invalid")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("kubeconfig cluster server endpoint has an unsupported scheme")
	}
	if parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil {
		return nil, errors.New("kubeconfig cluster server endpoint is invalid")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("kubeconfig cluster server endpoint is invalid")
	}
	return parsed, nil
}

func readyzURL(serverEndpoint string) (string, error) {
	parsed, err := validateServerEndpoint(serverEndpoint)
	if err != nil {
		return "", err
	}
	ready := *parsed
	ready.Path = strings.TrimRight(parsed.Path, "/") + "/readyz"
	return ready.String(), nil
}

func prepareTargetSnapshot(kubeconfig *api.Config, expectedContext string) error {
	if contextConfig := kubeconfig.Contexts[expectedContext]; contextConfig != nil && contextConfig.AuthInfo != "" {
		if userConfig := kubeconfig.AuthInfos[contextConfig.AuthInfo]; userConfig != nil && userConfig.TokenFile != "" {
			token, err := os.ReadFile(userConfig.TokenFile)
			if err != nil {
				return errors.New("kubeconfig token file could not be read")
			}
			userConfig.Token = strings.TrimSpace(string(token))
			userConfig.TokenFile = ""
		}
	}

	if err := api.MinifyConfig(kubeconfig); err != nil {
		return errors.New("kubeconfig could not be reduced to the configured target")
	}
	if err := api.FlattenConfig(kubeconfig); err != nil {
		return errors.New("kubeconfig credential files could not be loaded")
	}
	return nil
}

func preflightReadyz(ctx context.Context, restConfig *rest.Config, readyURL string) error {
	httpConfig := rest.CopyConfig(restConfig)
	baseClient, err := rest.HTTPClientFor(httpConfig)
	if err != nil {
		return errors.New("cluster API client could not be configured")
	}
	// rest.HTTPClientFor may return a shared client; copy it before setting
	// per-request policy so concurrent preflights never mutate shared state.
	client := &http.Client{}
	if baseClient != nil {
		*client = *baseClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	readyCtx, cancel := context.WithTimeout(ctx, targetReadyzTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(readyCtx, http.MethodGet, readyURL, nil)
	if err != nil {
		return errors.New("cluster API readiness request could not be created")
	}

	response, err := client.Do(request)
	if err != nil {
		return errors.New("cluster API readiness check failed")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		_ = response.Body.Close()
	}()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("cluster API readiness check failed with status %d", response.StatusCode)
	}
	return nil
}

// RESTConfig returns a copy of the REST config derived from the target snapshot.
func (t *Target) RESTConfig() (*rest.Config, error) {
	if t == nil || t.restConfig == nil {
		return nil, errors.New("target is not initialized")
	}
	return rest.CopyConfig(t.restConfig), nil
}

// Close removes the private snapshot directory. It is safe to call more than once.
func (t *Target) Close() error {
	if t == nil || t.dir == "" {
		return nil
	}
	dir := t.dir
	t.dir = ""
	//nolint:gosec // owner-only directory permission; execute bit is required for removal.
	_ = os.Chmod(dir, 0o700)
	if err := os.RemoveAll(dir); err != nil {
		return errors.New("kubeconfig snapshot cleanup failed")
	}
	return nil
}
