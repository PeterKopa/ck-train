package kube

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

type targetFixture struct {
	path        string
	serverURL   string
	readyzCalls atomic.Int64
}

func newReadyzServer(t *testing.T, status int, onRequest func()) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onRequest != nil {
			onRequest()
		}
		if strings.HasSuffix(r.URL.Path, "/readyz") {
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

func writeTargetKubeconfig(t *testing.T, path string, clusterName string, serverURL string, caData []byte) {
	t.Helper()
	if clusterName == "" {
		clusterName = "test"
	}
	ctx := "kind-" + clusterName
	config := api.Config{
		CurrentContext: ctx,
		Clusters: map[string]*api.Cluster{
			ctx:     {Server: serverURL, CertificateAuthorityData: caData},
			"other": {Server: "https://other.invalid:6443"},
		},
		Contexts: map[string]*api.Context{
			ctx:     {Cluster: ctx, AuthInfo: ctx},
			"other": {Cluster: "other", AuthInfo: "other"},
		},
		AuthInfos: map[string]*api.AuthInfo{
			ctx:     {Token: "kind-test-token"},
			"other": {Token: "other-token"},
		},
	}
	if err := clientcmd.WriteToFile(config, path); err != nil {
		t.Fatalf("write target kubeconfig: %v", err)
	}
}

func newTargetFixture(t *testing.T, clusterName string, status int) *targetFixture {
	t.Helper()
	fixture := &targetFixture{}
	server := newReadyzServer(t, status, func() { fixture.readyzCalls.Add(1) })
	t.Cleanup(server.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "kubeconfig")
	writeTargetKubeconfig(t, path, clusterName, server.URL, nil)
	fixture.path = path
	fixture.serverURL = server.URL
	return fixture
}

func TestLoadTargetValidHTTP(t *testing.T) {
	t.Parallel()

	var readyzCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			readyzCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "input")
	writeTargetKubeconfig(t, path, "test", server.URL, nil)

	target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: path, ClusterName: "test"})
	if err != nil {
		t.Fatalf("LoadTarget failed: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })

	if target.KindClusterName != "test" || target.Server != server.URL {
		t.Fatalf("unexpected target identity: %+v", target)
	}
	if target.KubeconfigPath == path {
		t.Fatal("expected materialized snapshot distinct from input kubeconfig")
	}
	if readyzCalls.Load() != 1 {
		t.Fatalf("expected one /readyz preflight, got %d", readyzCalls.Load())
	}

	info, err := os.Stat(target.KubeconfigPath)
	if err != nil {
		t.Fatalf("stat snapshot: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o400 {
		t.Fatalf("expected snapshot mode 0400, got %04o", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(target.KubeconfigPath))
	if err != nil {
		t.Fatalf("stat snapshot dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o500 {
		t.Fatalf("expected snapshot dir mode 0500, got %04o", perm)
	}

	snapshot, err := clientcmd.LoadFromFile(target.KubeconfigPath)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if snapshot.CurrentContext != "kind-test" || len(snapshot.Contexts) != 1 || len(snapshot.Clusters) != 1 || len(snapshot.AuthInfos) != 1 {
		t.Fatalf("expected single-context snapshot, got current=%q contexts=%d clusters=%d users=%d",
			snapshot.CurrentContext, len(snapshot.Contexts), len(snapshot.Clusters), len(snapshot.AuthInfos))
	}
	if snapshot.AuthInfos["kind-test"].Exec != nil || snapshot.AuthInfos["kind-test"].AuthProvider != nil {
		t.Fatal("snapshot must not contain credential plugins")
	}

	restConfig, err := target.RESTConfig()
	if err != nil {
		t.Fatalf("RESTConfig failed: %v", err)
	}
	if restConfig.Host != server.URL {
		t.Fatalf("unexpected REST config host: %q", restConfig.Host)
	}
	restConfig.Host = "mutated"
	again, err := target.RESTConfig()
	if err != nil || again.Host != server.URL {
		t.Fatalf("RESTConfig must return an independent copy, got %v, %v", again, err)
	}

	snapshotDir := filepath.Dir(target.KubeconfigPath)
	if err := target.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := os.Stat(snapshotDir); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot dir to be removed, stat err = %v", err)
	}
	if err := target.Close(); err != nil {
		t.Fatalf("idempotent Close failed: %v", err)
	}
}

func TestLoadTargetValidTLSWithCAFile(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatalf("write CA file: %v", err)
	}

	kubeconfigPath := filepath.Join(dir, "kubeconfig")
	writeTargetKubeconfig(t, kubeconfigPath, "test", server.URL, nil)
	config, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	config.Clusters["kind-test"].CertificateAuthorityData = nil
	config.Clusters["kind-test"].CertificateAuthority = caPath
	config.AuthInfos["kind-test"].Token = "tls-kind-token"
	if err := clientcmd.WriteToFile(*config, kubeconfigPath); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}

	target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: kubeconfigPath, ClusterName: "test"})
	if err != nil {
		t.Fatalf("LoadTarget with TLS CA file failed: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	if target.Server != server.URL {
		t.Fatalf("unexpected server %q, want %q", target.Server, server.URL)
	}
	restConfig, err := target.RESTConfig()
	if err != nil {
		t.Fatalf("RESTConfig failed: %v", err)
	}
	if restConfig.BearerToken != "tls-kind-token" || len(restConfig.CAData) == 0 {
		t.Fatalf("expected TLS credentials in REST config, got token=%q caDataLen=%d", restConfig.BearerToken, len(restConfig.CAData))
	}
}

func TestLoadTargetPreservesServerPathPrefix(t *testing.T) {
	t.Parallel()

	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/prefix/readyz" {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "kubeconfig")
	writeTargetKubeconfig(t, path, "test", server.URL+"/prefix/", nil)

	target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: path, ClusterName: "test"})
	if err != nil {
		t.Fatalf("LoadTarget failed: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	if hits.Load() != 1 {
		t.Fatalf("expected /prefix/readyz preflight, got %d hits", hits.Load())
	}
}

func TestLoadTargetRejectsInvalidConfigurations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(config *api.Config)
		wantErr string
	}{
		{
			name:    "empty active context",
			mutate:  func(c *api.Config) { c.CurrentContext = "" },
			wantErr: "no active context",
		},
		{
			name:    "wrong active context",
			mutate:  func(c *api.Config) { c.CurrentContext = "kind-other" },
			wantErr: "does not match expected context",
		},
		{
			name:    "missing context entry",
			mutate:  func(c *api.Config) { delete(c.Contexts, "kind-test") },
			wantErr: "context \"kind-test\" is missing",
		},
		{
			name:    "context references different cluster",
			mutate:  func(c *api.Config) { c.Contexts["kind-test"].Cluster = "other" },
			wantErr: "references cluster",
		},
		{
			name:    "missing cluster entry",
			mutate:  func(c *api.Config) { delete(c.Clusters, "kind-test") },
			wantErr: "cluster \"kind-test\" is missing",
		},
		{
			name:    "missing user entry",
			mutate:  func(c *api.Config) { c.Contexts["kind-test"].AuthInfo = "missing-user" },
			wantErr: "user entry is missing",
		},
		{
			name: "exec credential plugin",
			mutate: func(c *api.Config) {
				c.AuthInfos["kind-test"].Exec = &api.ExecConfig{Command: "echo", Args: []string{"secret"}}
			},
			wantErr: "unsupported credential plugin",
		},
		{
			name: "auth-provider credential plugin",
			mutate: func(c *api.Config) {
				c.AuthInfos["kind-test"].AuthProvider = &api.AuthProviderConfig{Name: "gcp"}
			},
			wantErr: "unsupported credential plugin",
		},
		{
			name:    "empty server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "newline in server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "https://127.0.0.1:6443\nEVIL" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "whitespace in server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "https://127.0.0.1:6443 path" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "unsupported scheme",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "file:///tmp/config" },
			wantErr: "unsupported scheme",
		},
		{
			name:    "userinfo in server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "https://user:pass@127.0.0.1:6443" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "query in server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "https://127.0.0.1:6443?token=secret" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "fragment in server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "https://127.0.0.1:6443#frag" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "missing host in server endpoint",
			mutate:  func(c *api.Config) { c.Clusters["kind-test"].Server = "https:///readyz" },
			wantErr: "server endpoint is invalid",
		},
		{
			name:    "unreadable token file",
			mutate:  func(c *api.Config) { c.AuthInfos["kind-test"].TokenFile = "/nonexistent/ck-train-token" },
			wantErr: "token file could not be read",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var preflights atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				preflights.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)

			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			path := filepath.Join(tmp, "kubeconfig")
			writeTargetKubeconfig(t, path, "test", server.URL, nil)
			config, err := clientcmd.LoadFromFile(path)
			if err != nil {
				t.Fatalf("load kubeconfig: %v", err)
			}
			tc.mutate(config)
			if err := clientcmd.WriteToFile(*config, path); err != nil {
				t.Fatalf("write kubeconfig: %v", err)
			}

			target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: path, ClusterName: "test"})
			if err == nil {
				_ = target.Close()
				t.Fatalf("expected error containing %q, got target %+v", tc.wantErr, target)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if preflights.Load() != 0 {
				t.Fatalf("expected zero /readyz preflight requests, got %d", preflights.Load())
			}
			entries, readErr := os.ReadDir(tmp)
			if readErr != nil {
				t.Fatalf("read temp dir: %v", readErr)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "ck-train-target-") {
					t.Fatalf("snapshot directory leaked after failure: %s", entry.Name())
				}
			}
		})
	}
}

func TestLoadTargetReadyzFailuresCleanUpSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		wantErr string
	}{
		{"500 response", http.StatusInternalServerError, "status 500"},
		{"503 response", http.StatusServiceUnavailable, "status 503"},
		{"redirect response", http.StatusFound, "status 302"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			fixture := newTargetFixture(t, "test", tc.status)

			target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: fixture.path, ClusterName: "test"})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				if target != nil {
					_ = target.Close()
				}
				t.Fatalf("expected readiness error containing %q, got %v", tc.wantErr, err)
			}
			if fixture.readyzCalls.Load() != 1 {
				t.Fatalf("expected one /readyz preflight, got %d", fixture.readyzCalls.Load())
			}
			entries, readErr := os.ReadDir(tmp)
			if readErr != nil {
				t.Fatalf("read temp dir: %v", readErr)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), "ck-train-target-") {
					t.Fatalf("snapshot directory leaked after readiness failure: %s", entry.Name())
				}
			}
		})
	}
}

func TestLoadTargetReadyzTimeoutAndContextCancellation(t *testing.T) {
	original := targetReadyzTimeout
	targetReadyzTimeout = 60 * time.Millisecond
	t.Cleanup(func() { targetReadyzTimeout = original })

	blocked := make(chan struct{})
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-blocked:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		close(blocked)
		server.Close()
	})

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	path := filepath.Join(tmp, "kubeconfig")
	writeTargetKubeconfig(t, path, "test", server.URL, nil)

	start := time.Now()
	target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: path, ClusterName: "test"})
	if target != nil {
		_ = target.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "readiness check failed") {
		t.Fatalf("expected bounded readiness timeout error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("readiness timeout took too long: %s", elapsed)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	callsBefore := calls.Load()
	target, err = LoadTarget(ctx, TargetOptions{KubeconfigPath: path, ClusterName: "test"})
	if target != nil {
		_ = target.Close()
	}
	if err == nil {
		t.Fatal("expected canceled context to fail target load")
	}
	if calls.Load() != callsBefore {
		t.Fatal("canceled context should not issue a /readyz request")
	}

	entries, readErr := os.ReadDir(tmp)
	if readErr != nil {
		t.Fatalf("read temp dir: %v", readErr)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "ck-train-target-") {
			t.Fatalf("snapshot directory leaked after timeout: %s", entry.Name())
		}
	}
}

func TestLoadTargetUsesExplicitPathOverAmbientEnv(t *testing.T) {
	server := newReadyzServer(t, http.StatusOK, nil)
	t.Cleanup(server.Close)

	dir := t.TempDir()
	ambient := filepath.Join(dir, "ambient")
	explicit := filepath.Join(dir, "explicit")
	writeTargetKubeconfig(t, ambient, "test", "https://ambient.invalid:6443", nil)
	writeTargetKubeconfig(t, explicit, "test", server.URL, nil)
	t.Setenv("KUBECONFIG", ambient)

	target, err := LoadTarget(t.Context(), TargetOptions{KubeconfigPath: explicit, ClusterName: "test"})
	if err != nil {
		t.Fatalf("LoadTarget failed: %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	if target.Server != server.URL {
		t.Fatalf("expected explicit kubeconfig server %q, got %q", server.URL, target.Server)
	}
}

func TestLoadTargetRevalidatesAfterConfigChanges(t *testing.T) {
	var calls atomic.Int64
	var tokens []string
	record := func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		tokens = append(tokens, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}
	server1 := httptest.NewTLSServer(http.HandlerFunc(record))
	t.Cleanup(server1.Close)
	server2 := httptest.NewTLSServer(http.HandlerFunc(record))
	t.Cleanup(server2.Close)
	ca1 := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server1.Certificate().Raw})
	ca2 := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server2.Certificate().Raw})

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	path := filepath.Join(tmp, "kubeconfig")
	writeTargetKubeconfig(t, path, "test", server1.URL, ca1)
	t.Setenv("KUBECONFIG", path)

	first, err := LoadTarget(t.Context(), TargetOptions{ClusterName: "test"})
	if err != nil {
		t.Fatalf("first LoadTarget failed: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	if first.Server != server1.URL {
		t.Fatalf("unexpected first server: %q", first.Server)
	}

	// Cluster recreation with the same name but a different API server and credentials.
	config, err := clientcmd.LoadFromFile(path)
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	config.Clusters["kind-test"].Server = server2.URL
	config.Clusters["kind-test"].CertificateAuthorityData = ca2
	config.AuthInfos["kind-test"].Token = "recreated-token"
	if err := clientcmd.WriteToFile(*config, path); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}

	second, err := LoadTarget(t.Context(), TargetOptions{ClusterName: "test"})
	if err != nil {
		t.Fatalf("second LoadTarget failed: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	if second.Server != server2.URL {
		t.Fatalf("expected revalidated server %q, got %q", server2.URL, second.Server)
	}
	if second.KubeconfigPath == first.KubeconfigPath {
		t.Fatal("expected a fresh snapshot for the recreated cluster")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected two /readyz preflights, got %d", calls.Load())
	}
	if len(tokens) != 2 || tokens[0] != "Bearer kind-test-token" || tokens[1] != "Bearer recreated-token" {
		t.Fatalf("expected each load to use its own credentials, got %v", tokens)
	}

	firstConfig, err := first.RESTConfig()
	if err != nil {
		t.Fatalf("first RESTConfig: %v", err)
	}
	secondConfig, err := second.RESTConfig()
	if err != nil {
		t.Fatalf("second RESTConfig: %v", err)
	}
	if firstConfig.Host != server1.URL || firstConfig.BearerToken != "kind-test-token" {
		t.Fatalf("first target was retroactively retargeted: %+v", firstConfig)
	}
	if secondConfig.Host != server2.URL || secondConfig.BearerToken != "recreated-token" {
		t.Fatalf("second target did not use the new config: %+v", secondConfig)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first target: %v", err)
	}
}

func TestTargetNilCloseAndRESTConfig(t *testing.T) {
	t.Parallel()

	var target *Target
	if err := target.Close(); err != nil {
		t.Fatalf("nil target Close failed: %v", err)
	}
	if _, err := target.RESTConfig(); err == nil {
		t.Fatal("expected error from nil target RESTConfig")
	}
	if _, err := NewVerifierForTarget(nil); err == nil {
		t.Fatal("expected error from NewVerifierForTarget(nil)")
	}
}
