package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
	"k8s.io/client-go/tools/clientcmd"
)

func buildResetChallengeRegistry(t *testing.T, id string) *challenges.Registry {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, id)
	writeServerFixtureFile(t, filepath.Join(dir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(dir, "reset-delete.yaml"))
	writeServerFixtureFile(t, filepath.Join(dir, "reset-apply.yaml"))
	writeServerFixtureFile(t, filepath.Join(dir, "solution.yaml"))
	if err := os.WriteFile(filepath.Join(dir, "hint.md"), []byte("test hint\n"), 0o600); err != nil {
		t.Fatalf("write hint fixture: %v", err)
	}
	challengeYAML := "apiVersion: cktrain.dev/v1alpha1\nkind: Challenge\n" +
		"metadata:\n  id: " + id + "\n  title: Test\n  difficulty: beginner\n  tags: []\n" +
		"spec:\n  cluster: kind\n  summary: test\n  instructions: [step]\n" +
		"  setup:\n    apply: [setup.yaml]\n" +
		"  reset:\n    delete: [reset-delete.yaml]\n    apply: [reset-apply.yaml]\n" +
		"  hints:\n    - title: Hint 1\n      file: hint.md\n  solution:\n    file: solution.yaml\n" +
		"  checks:\n    - id: c1\n      type: resource_exists\n      message: must exist\n" +
		"      resource:\n        apiVersion: v1\n        kind: Namespace\n        name: test\n"
	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}
	registry, err := challenges.LoadDir(root)
	if err != nil {
		t.Fatalf("load challenges: %v", err)
	}
	return registry
}

type hookRunner struct {
	fakeRunner
	onDelete func()
}

func (h *hookRunner) Delete(ctx context.Context, files []string) error {
	if h.onDelete != nil {
		h.onDelete()
	}
	return h.fakeRunner.Delete(ctx, files)
}

func decodeAPIError(t *testing.T, rec *httptest.ResponseRecorder) apiErrorResponse {
	t.Helper()
	var body apiErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body
}

func assertRequestIDMatches(t *testing.T, rec *httptest.ResponseRecorder, body apiErrorResponse) {
	t.Helper()
	header := rec.Header().Get(requestIDHeader)
	if header == "" || body.RequestID != header {
		t.Fatalf("requestId mismatch: header=%q body=%q", header, body.RequestID)
	}
	if body.OK {
		t.Fatal("expected ok=false in error response")
	}
}

func TestServerAcquiresOneValidatedTargetPerOperation(t *testing.T) {
	t.Parallel()

	registry := buildResetChallengeRegistry(t, "basic-workload")
	progressStore := &fakeProgressStore{}
	runner := &fakeRunner{}
	verifier := &fakeVerifier{}

	var loads atomic.Int64
	var runnerPaths []string
	var verifierPaths []string
	server := &Server{
		challenges: registry,
		progress:   progressStore,
		loadTarget: func(context.Context) (*kube.Target, error) {
			return newFakeTarget("op-" + string(rune('a'+loads.Add(1)-1))), nil
		},
		runnerFactory: func(path string) manifestRunner {
			runnerPaths = append(runnerPaths, path)
			runner.kubeconfigPath = path
			return runner
		},
		verifierFactory: func(target *kube.Target) (challengeVerifier, error) {
			verifierPaths = append(verifierPaths, target.KubeconfigPath)
			return verifier, nil
		},
	}
	handler := server.Routes()

	for _, path := range []string{"/api/challenges/basic-workload/start", "/api/challenges/basic-workload/reset", "/api/challenges/basic-workload/verify"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080"+path))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s: got %d want 200, body=%s", path, rec.Code, rec.Body.String())
		}
	}

	if loads.Load() != 3 {
		t.Fatalf("expected one target load per logical operation, got %d", loads.Load())
	}
	if len(runnerPaths) != 2 || len(verifierPaths) != 1 {
		t.Fatalf("unexpected factory calls: runner=%v verifier=%v", runnerPaths, verifierPaths)
	}
	if runnerPaths[0] != "/approved/op-a/kubeconfig" || runnerPaths[1] != "/approved/op-b/kubeconfig" || verifierPaths[0] != "/approved/op-c/kubeconfig" {
		t.Fatalf("expected one distinct validated target per operation, got runner=%v verifier=%v", runnerPaths, verifierPaths)
	}
	if len(progressStore.startCalls) != 1 || len(progressStore.recordResetCalls) != 1 || len(progressStore.recordVerificationIDs) != 1 {
		t.Fatalf("unexpected progress calls: %+v", progressStore)
	}
}

func TestServerTargetFailureBlocksMutationsAndProgress(t *testing.T) {
	logs := captureSlogLogs(t)

	registry := buildResetChallengeRegistry(t, "basic-workload")
	progressStore := &fakeProgressStore{}
	runner := &fakeRunner{}
	verifier := &fakeVerifier{}
	server := &Server{
		challenges: registry,
		progress:   progressStore,
		loadTarget: func(context.Context) (*kube.Target, error) {
			return nil, errors.New("SECRET_TARGET_DIAGNOSTIC_MARKER: context switch detected")
		},
		runnerFactory:   func(string) manifestRunner { return runner },
		verifierFactory: func(*kube.Target) (challengeVerifier, error) { return verifier, nil },
	}
	handler := server.Routes()

	for path, wantMessage := range map[string]string{
		"/api/challenges/basic-workload/start":  "challenge start failed",
		"/api/challenges/basic-workload/reset":  "challenge reset failed",
		"/api/challenges/basic-workload/verify": "challenge verify failed",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080"+path))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("POST %s: got %d want 502, body=%s", path, rec.Code, rec.Body.String())
		}
		body := decodeAPIError(t, rec)
		assertRequestIDMatches(t, rec, body)
		if body.Error != wantMessage {
			t.Fatalf("POST %s: unexpected error %q, want %q", path, body.Error, wantMessage)
		}
		if strings.Contains(rec.Body.String(), "SECRET_TARGET_DIAGNOSTIC_MARKER") {
			t.Fatalf("POST %s leaked diagnostic detail: %s", path, rec.Body.String())
		}
	}

	if len(runner.applies) != 0 || len(runner.deletes) != 0 || len(verifier.checks) != 0 {
		t.Fatalf("runner or verifier invoked despite target failure")
	}
	if len(progressStore.startCalls) != 0 || len(progressStore.recordResetCalls) != 0 || len(progressStore.recordVerificationIDs) != 0 {
		t.Fatalf("progress mutated despite target failure: %+v", progressStore)
	}
	if strings.Contains(logs.String(), "SECRET_TARGET_DIAGNOSTIC_MARKER") {
		t.Fatalf("diagnostic detail leaked into server logs: %s", logs.String())
	}
}

func TestServerResetUsesSameTargetForDeleteAndApply(t *testing.T) {
	t.Parallel()

	registry := buildResetChallengeRegistry(t, "basic-workload")
	var loads atomic.Int64
	var factoryPaths []string
	runner := &hookRunner{}
	runner.onDelete = func() {
		// Simulate a config or loader change between the delete and apply phases.
		loads.Store(99)
	}
	server := &Server{
		challenges: registry,
		progress:   &fakeProgressStore{},
		loadTarget: func(context.Context) (*kube.Target, error) {
			n := loads.Add(1)
			return newFakeTarget("reset-" + string(rune('a'+min(n, 26)-1))), nil
		},
		runnerFactory: func(path string) manifestRunner {
			factoryPaths = append(factoryPaths, path)
			runner.kubeconfigPath = path
			return runner
		},
	}
	handler := server.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/basic-workload/reset"))
	if rec.Code != http.StatusOK {
		t.Fatalf("reset failed: got %d, body=%s", rec.Code, rec.Body.String())
	}
	if loads.Load() != 99 {
		t.Fatalf("expected only the initial target load, got %d", loads.Load())
	}
	if len(factoryPaths) != 1 || factoryPaths[0] != "/approved/reset-a/kubeconfig" {
		t.Fatalf("expected one runner bound to the initial target, got %v", factoryPaths)
	}
	if len(runner.deletes) != 1 || len(runner.applies) != 1 {
		t.Fatalf("expected delete and apply on same runner, got %+v", runner.fakeRunner)
	}
}

func TestServerVerifierIsNotCachedAcrossRequests(t *testing.T) {
	t.Parallel()

	registry := buildResetChallengeRegistry(t, "basic-workload")
	progressStore := &fakeProgressStore{}
	var loads atomic.Int64
	var verifiedPaths []string
	server := &Server{
		challenges: registry,
		progress:   progressStore,
		loadTarget: func(context.Context) (*kube.Target, error) {
			return newFakeTarget("verify-" + string(rune('a'+loads.Add(1)-1))), nil
		},
		verifierFactory: func(target *kube.Target) (challengeVerifier, error) {
			verifiedPaths = append(verifiedPaths, target.KubeconfigPath)
			return &fakeVerifier{}, nil
		},
	}
	handler := server.Routes()

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/basic-workload/verify"))
		if rec.Code != http.StatusOK {
			t.Fatalf("verify %d: got %d, body=%s", i, rec.Code, rec.Body.String())
		}
	}

	if len(verifiedPaths) != 2 || verifiedPaths[0] == verifiedPaths[1] {
		t.Fatalf("expected fresh verifier per request, got %v", verifiedPaths)
	}
	if len(progressStore.recordVerificationIDs) != 2 {
		t.Fatalf("expected verification progress recorded twice, got %v", progressStore.recordVerificationIDs)
	}
}

func TestServerProgressPreservedWhenOperationsFail(t *testing.T) {
	t.Parallel()

	registry := buildResetChallengeRegistry(t, "basic-workload")
	progressStore := &fakeProgressStore{startCalls: []string{"basic-workload"}}
	runner := &fakeRunner{applyErr: errors.New("apply failed with raw stderr")}
	verifier := &fakeVerifier{err: errors.New("cluster unavailable with raw stderr")}
	server := &Server{
		challenges:      registry,
		progress:        progressStore,
		loadTarget:      func(context.Context) (*kube.Target, error) { return newFakeTarget("stable"), nil },
		runnerFactory:   func(string) manifestRunner { return runner },
		verifierFactory: func(*kube.Target) (challengeVerifier, error) { return verifier, nil },
	}
	handler := server.Routes()

	for _, path := range []string{"/api/challenges/basic-workload/start", "/api/challenges/basic-workload/verify"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080"+path))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("POST %s: got %d want 502", path, rec.Code)
		}
		body := decodeAPIError(t, rec)
		assertRequestIDMatches(t, rec, body)
		if strings.Contains(rec.Body.String(), "raw stderr") {
			t.Fatalf("stderr leaked in response: %s", rec.Body.String())
		}
	}

	if !reflectEqualStrings(progressStore.startCalls, []string{"basic-workload"}) || len(progressStore.recordVerificationIDs) != 0 {
		t.Fatalf("previous progress was altered: %+v", progressStore)
	}
}

func reflectEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestServerRealLoadTargetCleansSnapshotsAndRevalidates(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("CKTRAIN_KIND_CLUSTER", "test")

	var calls atomic.Int64
	server1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server1.Close)
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server2.Close)

	kubeconfigPath := filepath.Join(tmp, "ambient-kubeconfig")
	writeAppKubeconfig(t, kubeconfigPath, "test", server1.URL, false)
	t.Setenv("KUBECONFIG", kubeconfigPath)

	registry := buildResetChallengeRegistry(t, "basic-workload")
	var runnerPaths []string
	var snapshotServers []string
	runner := &fakeRunner{}
	server := &Server{
		challenges: registry,
		progress:   &fakeProgressStore{},
		runnerFactory: func(path string) manifestRunner {
			runnerPaths = append(runnerPaths, path)
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o400 {
				t.Errorf("expected protected snapshot file, got %v, %v", info, err)
			}
			snapshotConfig, err := clientcmd.LoadFromFile(path)
			if err != nil {
				t.Errorf("load snapshot: %v", err)
			} else {
				snapshotServers = append(snapshotServers, snapshotConfig.Clusters["kind-test"].Server)
			}
			runner.kubeconfigPath = path
			return runner
		},
		verifierFactory: func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil },
	}
	handler := server.Routes()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/basic-workload/start"))
	if rec.Code != http.StatusOK {
		t.Fatalf("start failed: got %d body=%s", rec.Code, rec.Body.String())
	}
	if len(runnerPaths) != 1 || len(snapshotServers) != 1 || snapshotServers[0] != server1.URL {
		t.Fatalf("expected runner pinned to first server snapshot, got paths=%v servers=%v", runnerPaths, snapshotServers)
	}
	if leftovers := tempDirEntriesWithPrefix(tmp, "ck-train-target-"); len(leftovers) != 0 {
		t.Fatalf("target snapshot leaked after start: %v", leftovers)
	}

	writeAppKubeconfig(t, kubeconfigPath, "test", server2.URL, false)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/basic-workload/verify"))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify failed: got %d body=%s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected revalidation on second request, got %d /readyz calls", calls.Load())
	}
	if leftovers := tempDirEntriesWithPrefix(tmp, "ck-train-target-"); len(leftovers) != 0 {
		t.Fatalf("target snapshot leaked after verify: %v", leftovers)
	}
}
