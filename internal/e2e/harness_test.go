package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type fakeNamespaceClient struct {
	mu     sync.Mutex
	calls  []string
	create func(context.Context, *unstructured.Unstructured, metav1.CreateOptions) (*unstructured.Unstructured, error)
	get    func(context.Context, string, metav1.GetOptions) (*unstructured.Unstructured, error)
	delete func(context.Context, string, metav1.DeleteOptions) error
}

func (f *fakeNamespaceClient) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeNamespaceClient) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeNamespaceClient) Create(ctx context.Context, namespace *unstructured.Unstructured, opts metav1.CreateOptions) (*unstructured.Unstructured, error) {
	f.record("create")
	if f.create == nil {
		return nil, errors.New("unexpected create")
	}
	return f.create(ctx, namespace, opts)
}

func (f *fakeNamespaceClient) Get(ctx context.Context, name string, opts metav1.GetOptions) (*unstructured.Unstructured, error) {
	f.record("get")
	if f.get == nil {
		return nil, errors.New("unexpected get")
	}
	return f.get(ctx, name, opts)
}

func (f *fakeNamespaceClient) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	f.record("delete")
	if f.delete == nil {
		return errors.New("unexpected delete")
	}
	return f.delete(ctx, name, opts)
}

func namespaceObjectForTest(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": name},
	}}
}

func namespaceObjectWithUID(name string, uid types.UID) *unstructured.Unstructured {
	object := namespaceObjectForTest(name)
	object.SetUID(uid)
	return object
}

func TestCreateOwnedNamespaceRejectsAdoptionAndMissingUID(t *testing.T) {
	t.Run("already exists does not adopt", func(t *testing.T) {
		client := &fakeNamespaceClient{
			create: func(context.Context, *unstructured.Unstructured, metav1.CreateOptions) (*unstructured.Unstructured, error) {
				return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "namespaces"}, "ns")
			},
		}
		_, err := createOwnedNamespace(context.Background(), client, namespaceObjectForTest("ns"))
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls := client.Calls(); !reflect.DeepEqual(calls, []string{"create"}) {
			t.Fatalf("calls=%v", calls)
		}
	})
	t.Run("empty UID fails", func(t *testing.T) {
		client := &fakeNamespaceClient{
			create: func(_ context.Context, object *unstructured.Unstructured, _ metav1.CreateOptions) (*unstructured.Unstructured, error) {
				return object.DeepCopy(), nil
			},
		}
		_, err := createOwnedNamespace(context.Background(), client, namespaceObjectForTest("ns"))
		if err == nil || !strings.Contains(err.Error(), "UID") {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls := client.Calls(); !reflect.DeepEqual(calls, []string{"create"}) {
			t.Fatalf("calls=%v", calls)
		}
	})
	t.Run("success records UID", func(t *testing.T) {
		client := &fakeNamespaceClient{
			create: func(_ context.Context, object *unstructured.Unstructured, _ metav1.CreateOptions) (*unstructured.Unstructured, error) {
				created := object.DeepCopy()
				created.SetUID("uid-1")
				return created, nil
			},
		}
		owner, err := createOwnedNamespace(context.Background(), client, namespaceObjectForTest("ns"))
		if err != nil {
			t.Fatal(err)
		}
		if owner.Name != "ns" || owner.UID != "uid-1" {
			t.Fatalf("owner=%+v", owner)
		}
	})
}

func TestConfirmOwnedNamespaceUID(t *testing.T) {
	owner := namespaceOwner{Name: "ns", UID: "uid-1"}
	cases := []struct {
		name    string
		get     func() (*unstructured.Unstructured, error)
		wantErr string
	}{
		{
			name: "same UID",
			get: func() (*unstructured.Unstructured, error) {
				return namespaceObjectWithUID("ns", "uid-1"), nil
			},
		},
		{
			name: "replacement UID",
			get: func() (*unstructured.Unstructured, error) {
				return namespaceObjectWithUID("ns", "uid-2"), nil
			},
			wantErr: "UID changed",
		},
		{
			name: "disappeared",
			get: func() (*unstructured.Unstructured, error) {
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "ns")
			},
			wantErr: "disappeared",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeNamespaceClient{get: func(context.Context, string, metav1.GetOptions) (*unstructured.Unstructured, error) {
				return tc.get()
			}}
			err := confirmOwnedNamespaceUID(context.Background(), client, owner)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestDeleteOwnedNamespaceUIDPreconditionAndPolling(t *testing.T) {
	t.Run("polls until NotFound with UID precondition", func(t *testing.T) {
		owner := namespaceOwner{Name: "ns", UID: "uid-1"}
		var preconditionUID types.UID
		gets := 0
		client := &fakeNamespaceClient{
			delete: func(_ context.Context, name string, opts metav1.DeleteOptions) error {
				if name != "ns" || opts.Preconditions == nil || opts.Preconditions.UID == nil {
					t.Fatalf("delete missing UID precondition: name=%q opts=%+v", name, opts)
				}
				preconditionUID = *opts.Preconditions.UID
				return nil
			},
			get: func(ctx context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
				if ctx.Err() != nil || !hasDeadline(ctx) {
					t.Fatalf("poll context not fresh/bounded: err=%v", ctx.Err())
				}
				gets++
				if gets == 1 {
					return namespaceObjectWithUID(name, "uid-1"), nil
				}
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
			},
		}
		result := deleteOwnedNamespace(client, owner, namespaceCleanupOptions{Timeout: time.Second, PollInterval: 5 * time.Millisecond})
		if preconditionUID != "uid-1" {
			t.Fatalf("precondition UID=%q", preconditionUID)
		}
		if result.State != namespaceDeletionConfirmed || !result.Accepted || !result.Confirmed || result.Err != nil {
			t.Fatalf("result=%+v", result)
		}
		if calls := client.Calls(); !reflect.DeepEqual(calls, []string{"delete", "get", "get"}) {
			t.Fatalf("calls=%v", calls)
		}
	})

	t.Run("delete conflict", func(t *testing.T) {
		client := &fakeNamespaceClient{
			delete: func(context.Context, string, metav1.DeleteOptions) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, "ns", errors.New("uid mismatch secret"))
			},
		}
		result := deleteOwnedNamespace(client, namespaceOwner{Name: "ns", UID: "uid-1"}, namespaceCleanupOptions{Timeout: time.Second, PollInterval: time.Millisecond})
		if result.State != namespaceDeletionConflict || result.Accepted || result.Confirmed || result.Err == nil {
			t.Fatalf("result=%+v", result)
		}
		if strings.Contains(result.Err.Error(), "secret") {
			t.Fatalf("raw API error leaked: %v", result.Err)
		}
	})

	t.Run("delete failure retained", func(t *testing.T) {
		client := &fakeNamespaceClient{
			delete: func(context.Context, string, metav1.DeleteOptions) error {
				return apierrors.NewInternalError(errors.New("sensitive internal detail"))
			},
		}
		result := deleteOwnedNamespace(client, namespaceOwner{Name: "ns", UID: "uid-1"}, namespaceCleanupOptions{Timeout: time.Second, PollInterval: time.Millisecond})
		if result.State != namespaceDeletionRetained || result.Accepted || result.Err == nil {
			t.Fatalf("result=%+v", result)
		}
		if strings.Contains(result.Err.Error(), "sensitive") {
			t.Fatalf("raw API error leaked: %v", result.Err)
		}
	})

	t.Run("already absent", func(t *testing.T) {
		client := &fakeNamespaceClient{
			delete: func(context.Context, string, metav1.DeleteOptions) error {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "ns")
			},
		}
		result := deleteOwnedNamespace(client, namespaceOwner{Name: "ns", UID: "uid-1"}, namespaceCleanupOptions{Timeout: time.Second, PollInterval: time.Millisecond})
		if result.State != namespaceDeletionAlreadyAbsent || result.Accepted || !result.Confirmed || result.Err != nil {
			t.Fatalf("result=%+v", result)
		}
		if calls := client.Calls(); !reflect.DeepEqual(calls, []string{"delete"}) {
			t.Fatalf("calls=%v", calls)
		}
	})

	t.Run("replacement UID during polling is conflict", func(t *testing.T) {
		client := &fakeNamespaceClient{
			delete: func(context.Context, string, metav1.DeleteOptions) error { return nil },
			get: func(_ context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
				return namespaceObjectWithUID(name, "uid-replacement"), nil
			},
		}
		result := deleteOwnedNamespace(client, namespaceOwner{Name: "ns", UID: "uid-1"}, namespaceCleanupOptions{Timeout: time.Second, PollInterval: time.Millisecond})
		if result.State != namespaceDeletionConflict || !result.Accepted || result.Confirmed || result.Err == nil {
			t.Fatalf("result=%+v", result)
		}
		if calls := client.Calls(); !reflect.DeepEqual(calls, []string{"delete", "get"}) {
			t.Fatalf("calls=%v", calls)
		}
	})

	t.Run("accepted but timeout", func(t *testing.T) {
		client := &fakeNamespaceClient{
			delete: func(context.Context, string, metav1.DeleteOptions) error { return nil },
			get: func(_ context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
				return namespaceObjectWithUID(name, "uid-1"), nil
			},
		}
		start := time.Now()
		result := deleteOwnedNamespace(client, namespaceOwner{Name: "ns", UID: "uid-1"}, namespaceCleanupOptions{Timeout: 35 * time.Millisecond, PollInterval: 5 * time.Millisecond})
		if result.State != namespaceDeletionAcceptedTimeout || !result.Accepted || result.Confirmed || result.Err == nil {
			t.Fatalf("result=%+v", result)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("timeout not bounded: %s", elapsed)
		}
	})
}

func hasDeadline(ctx context.Context) bool {
	_, ok := ctx.Deadline()
	return ok
}

func TestDeleteOwnedNamespaceUsesFreshContextIndependentOfScenarioCancellation(t *testing.T) {
	canceledScenario, cancel := context.WithCancel(context.Background())
	cancel()
	_ = canceledScenario
	client := &fakeNamespaceClient{
		delete: func(ctx context.Context, _ string, _ metav1.DeleteOptions) error {
			if ctx.Err() != nil || !hasDeadline(ctx) {
				t.Errorf("delete context was canceled or unbounded: err=%v", ctx.Err())
			}
			return nil
		},
		get: func(ctx context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
			if ctx.Err() != nil {
				t.Errorf("poll context was canceled: %v", ctx.Err())
			}
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
		},
	}
	result := deleteOwnedNamespace(client, namespaceOwner{Name: "ns", UID: "uid-1"}, namespaceCleanupOptions{Timeout: 200 * time.Millisecond, PollInterval: time.Millisecond})
	if result.State != namespaceDeletionConfirmed || result.Err != nil {
		t.Fatalf("result=%+v", result)
	}
}

func TestPinSuiteEnvironmentRestoresOriginalValues(t *testing.T) {
	values := map[string]string{"KUBECONFIG": "/developer/config"}
	ops := envOps{
		Lookup: func(key string) (string, bool) {
			value, ok := values[key]
			return value, ok
		},
		Set: func(key, value string) error {
			values[key] = value
			return nil
		},
		Unset: func(key string) error {
			delete(values, key)
			return nil
		},
	}
	restore, err := pinSuiteEnvironment(ops, "/suite/snapshot", "suite-cluster")
	if err != nil {
		t.Fatal(err)
	}
	if values["KUBECONFIG"] != "/suite/snapshot" || values["CKTRAIN_KIND_CLUSTER"] != "suite-cluster" {
		t.Fatalf("env not pinned: %v", values)
	}
	if err := restore.restore(); err != nil {
		t.Fatal(err)
	}
	if values["KUBECONFIG"] != "/developer/config" {
		t.Fatalf("KUBECONFIG not restored: %v", values)
	}
	if _, exists := values["CKTRAIN_KIND_CLUSTER"]; exists {
		t.Fatalf("CKTRAIN_KIND_CLUSTER should be unset: %v", values)
	}
}

func newFixtureForHarnessTest(t *testing.T, namespace string) *fixturePlan {
	t.Helper()
	challengesRoot := copyShippedChallenge(t, "basic-workload")
	plan, err := planFixture(fixtureOptions{
		ChallengesDir: challengesRoot,
		ChallengeID:   "basic-workload",
		Namespace:     namespace,
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestExampleFixtureLocalCleanupAndNamespaceLifecycle(t *testing.T) {
	namespace := "ck-train-e2e-harness-basic"
	plan := newFixtureForHarnessTest(t, namespace)
	var created *unstructured.Unstructured
	client := &fakeNamespaceClient{
		create: func(_ context.Context, object *unstructured.Unstructured, _ metav1.CreateOptions) (*unstructured.Unstructured, error) {
			created = object.DeepCopy()
			created.SetUID("uid-created")
			return created.DeepCopy(), nil
		},
		delete: func(_ context.Context, _ string, opts metav1.DeleteOptions) error {
			if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "uid-created" {
				return errors.New("missing UID precondition")
			}
			created = nil
			return nil
		},
		get: func(_ context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
			if created == nil {
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
			}
			return created.DeepCopy(), nil
		},
	}
	runtimeParent := t.TempDir()
	fixture, err := newExampleFixture(exampleFixtureConfig{
		Plan:            plan,
		NamespaceClient: client,
		RuntimeParent:   runtimeParent,
		Drain: httpDrainOptions{
			ShutdownTimeout:   100 * time.Millisecond,
			DrainTimeout:      100 * time.Millisecond,
			ForceCloseTimeout: 100 * time.Millisecond,
			PollInterval:      5 * time.Millisecond,
		},
		Cleanup: namespaceCleanupOptions{Timeout: 200 * time.Millisecond, PollInterval: 5 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fixture.BaseURL != fixture.Origin || !strings.HasPrefix(fixture.BaseURL, "http://127.0.0.1:") {
		t.Fatalf("URL/Origin mismatch: %q %q", fixture.BaseURL, fixture.Origin)
	}
	info, err := os.Stat(fixture.RuntimeDir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime mode=%o", info.Mode().Perm())
	}
	if !strings.HasPrefix(fixture.ProgressFile, fixture.RuntimeDir+string(filepath.Separator)) {
		t.Fatalf("progress file outside runtime: %q", fixture.ProgressFile)
	}
	response, err := http.Get(fixture.BaseURL + "/challenges")
	if err != nil {
		t.Fatalf("server not reachable: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("challenges status=%d", response.StatusCode)
	}

	owner, err := fixture.CreateNamespace(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if owner.UID != "uid-created" {
		t.Fatalf("owner=%+v", owner)
	}
	if err := fixture.ConfirmNamespace(context.Background()); err != nil {
		t.Fatalf("confirm: %v", err)
	}
	runtimeDir := fixture.RuntimeDir
	retained := fixture.RetainNamespace()
	if retained.State != namespaceDeletionRetained {
		t.Fatalf("retained=%+v", retained)
	}
	if err := fixture.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if fixture.RuntimeDir != "" {
		t.Fatalf("fixture.RuntimeDir was not cleared: %q", fixture.RuntimeDir)
	}
	if _, err := os.Stat(runtimeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime directory retained at saved path %q: %v", runtimeDir, err)
	}
	for _, call := range client.Calls() {
		if call == "delete" {
			t.Fatalf("failure retention must not delete namespace: %v", client.Calls())
		}
	}

	// Success path cleanup confirms disappearance.
	plan2 := newFixtureForHarnessTest(t, namespace)
	var created2 *unstructured.Unstructured
	client2 := &fakeNamespaceClient{
		create: func(_ context.Context, object *unstructured.Unstructured, _ metav1.CreateOptions) (*unstructured.Unstructured, error) {
			created2 = object.DeepCopy()
			created2.SetUID("uid-created-2")
			return created2.DeepCopy(), nil
		},
		delete: func(_ context.Context, _ string, opts metav1.DeleteOptions) error {
			if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "uid-created-2" {
				return errors.New("missing UID precondition")
			}
			created2 = nil
			return nil
		},
		get: func(_ context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
			if created2 == nil {
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
			}
			return created2.DeepCopy(), nil
		},
	}
	fixture2, err := newExampleFixture(exampleFixtureConfig{
		Plan:            plan2,
		NamespaceClient: client2,
		RuntimeParent:   runtimeParent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture2.CreateNamespace(context.Background()); err != nil {
		t.Fatal(err)
	}
	deletion := fixture2.DeleteNamespace()
	if deletion.State != namespaceDeletionConfirmed || !deletion.Accepted || !deletion.Confirmed || deletion.Err != nil {
		t.Fatalf("deletion=%+v", deletion)
	}
	if err := fixture2.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTrackedHTTPServerDrainsHijackedTerminalConnection(t *testing.T) {
	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("tracked writer does not implement http.Hijacker")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		close(started)
		buffer := make([]byte, 1)
		_, _ = conn.Read(buffer)
		_ = conn.Close()
	})
	server, err := newTrackedHTTPServer(handler, httpDrainOptions{
		ShutdownTimeout:   150 * time.Millisecond,
		DrainTimeout:      40 * time.Millisecond,
		ForceCloseTimeout: 200 * time.Millisecond,
		PollInterval:      5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(server.BaseURL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	request := "GET /api/challenges/basic-workload/terminal HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not hijack connection")
	}
	if server.Tracker.Active() != 1 || server.Tracker.TerminalActive() != 1 {
		t.Fatalf("tracker active=%d terminal=%d", server.Tracker.Active(), server.Tracker.TerminalActive())
	}
	start := time.Now()
	if err := server.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("close was not bounded: %s", elapsed)
	}
	if server.Tracker.Active() != 0 || server.Tracker.TerminalActive() != 0 {
		t.Fatalf("handlers still active: %d/%d", server.Tracker.Active(), server.Tracker.TerminalActive())
	}
}

func TestTrackedHTTPServerDrainsNormalHTTPHandler(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	server, err := newTrackedHTTPServer(handler, httpDrainOptions{
		ShutdownTimeout:   25 * time.Millisecond,
		DrainTimeout:      25 * time.Millisecond,
		ForceCloseTimeout: 200 * time.Millisecond,
		PollInterval:      5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		client := &http.Client{Timeout: time.Second}
		response, err := client.Get(server.BaseURL + "/")
		if err == nil {
			_ = response.Body.Close()
		}
	}()
	<-started
	shutdownStarted := make(chan struct{})
	server.Server.RegisterOnShutdown(func() {
		close(shutdownStarted)
	})
	start := time.Now()
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- server.Close()
	}()
	select {
	case <-shutdownStarted:
	case <-time.After(time.Second):
		t.Fatal("server shutdown did not start")
	}
	// The handler remains blocked between the shutdown barrier and release,
	// proving shutdown waits for the in-flight request without timing sleeps.
	close(release)
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server close did not finish after handler release")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("close was not bounded: %s", elapsed)
	}
	if server.Tracker.Active() != 0 {
		t.Fatalf("handler still active: %d", server.Tracker.Active())
	}
	select {
	case <-requestDone:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not finish")
	}
}
