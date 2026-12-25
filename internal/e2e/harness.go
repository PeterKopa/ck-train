package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PeterKopa/ck-train/internal/app"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var namespaceGVR = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

type namespaceClient interface {
	Create(ctx context.Context, namespace *unstructured.Unstructured, opts metav1.CreateOptions) (*unstructured.Unstructured, error)
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*unstructured.Unstructured, error)
	Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error
}

type dynamicNamespaceClient struct {
	client dynamic.Interface
}

func newDynamicNamespaceClient(client dynamic.Interface) namespaceClient {
	if client == nil {
		return nil
	}
	return &dynamicNamespaceClient{client: client}
}

func (c *dynamicNamespaceClient) Create(ctx context.Context, namespace *unstructured.Unstructured, opts metav1.CreateOptions) (*unstructured.Unstructured, error) {
	return c.client.Resource(namespaceGVR).Create(ctx, namespace, opts)
}

func (c *dynamicNamespaceClient) Get(ctx context.Context, name string, opts metav1.GetOptions) (*unstructured.Unstructured, error) {
	return c.client.Resource(namespaceGVR).Get(ctx, name, opts)
}

func (c *dynamicNamespaceClient) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	return c.client.Resource(namespaceGVR).Delete(ctx, name, opts)
}

type namespaceOwner struct {
	Name string
	UID  types.UID
}

const (
	namespaceDeletionConfirmed       = "confirmed"
	namespaceDeletionAlreadyAbsent   = "already-absent"
	namespaceDeletionAcceptedTimeout = "accepted-timeout"
	namespaceDeletionRetained        = "retained"
	namespaceDeletionConflict        = "conflict"
	namespaceDeletionNotAttempted    = "not-attempted"
)

type namespaceDeletion struct {
	Attempted bool
	Accepted  bool
	Confirmed bool
	State     string
	Err       error
}

type namespaceCleanupOptions struct {
	Timeout      time.Duration
	PollInterval time.Duration
}

type namespaceLifecycleError struct {
	category string
	message  string
	cause    error
}

func (e *namespaceLifecycleError) Error() string {
	if e == nil {
		return "namespace operation failed"
	}
	return e.message
}

func (e *namespaceLifecycleError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func newNamespaceLifecycleError(category, message string, cause error) error {
	return &namespaceLifecycleError{category: category, message: message, cause: cause}
}

func namespaceLifecycleCategory(err error) string {
	var lifecycle *namespaceLifecycleError
	if errors.As(err, &lifecycle) && lifecycle.category != "" {
		return lifecycle.category
	}
	return "api_error"
}

func normalizeNamespaceCleanup(options namespaceCleanupOptions) namespaceCleanupOptions {
	if options.Timeout <= 0 {
		options.Timeout = 90 * time.Second
	}
	if options.PollInterval <= 0 {
		options.PollInterval = 200 * time.Millisecond
	}
	return options
}

func createOwnedNamespace(ctx context.Context, client namespaceClient, object *unstructured.Unstructured) (namespaceOwner, error) {
	if client == nil {
		return namespaceOwner{}, newNamespaceLifecycleError("incomplete", "namespace client is required", nil)
	}
	if object == nil {
		return namespaceOwner{}, newNamespaceLifecycleError("incomplete", "namespace object is required", nil)
	}
	name := object.GetName()
	if name == "" {
		return namespaceOwner{}, newNamespaceLifecycleError("incomplete", "namespace object has no name", nil)
	}
	created, err := client.Create(ctx, object.DeepCopy(), metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return namespaceOwner{}, newNamespaceLifecycleError("already_exists", fmt.Sprintf("namespace %q already exists; refusing to adopt it", name), err)
		}
		return namespaceOwner{}, newNamespaceLifecycleError(apiErrorCategory(err), fmt.Sprintf("namespace %q could not be created (%s)", name, apiErrorCategory(err)), err)
	}
	if created == nil {
		return namespaceOwner{}, newNamespaceLifecycleError("create_failed", fmt.Sprintf("namespace %q creation returned no object", name), nil)
	}
	if created.GetName() != name {
		return namespaceOwner{}, newNamespaceLifecycleError("create_failed", fmt.Sprintf("namespace %q creation returned an unexpected name", name), nil)
	}
	if created.GetUID() == "" {
		return namespaceOwner{}, newNamespaceLifecycleError("missing_uid", fmt.Sprintf("namespace %q was created without a UID", name), nil)
	}
	return namespaceOwner{Name: name, UID: created.GetUID()}, nil
}

func confirmOwnedNamespaceUID(ctx context.Context, client namespaceClient, owner namespaceOwner) error {
	if client == nil {
		return newNamespaceLifecycleError("incomplete", "namespace client is required", nil)
	}
	if owner.Name == "" || owner.UID == "" {
		return newNamespaceLifecycleError("incomplete", "namespace ownership is incomplete", nil)
	}
	current, err := client.Get(ctx, owner.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return newNamespaceLifecycleError("disappeared", fmt.Sprintf("owned namespace %q disappeared after Start", owner.Name), err)
		}
		return newNamespaceLifecycleError(apiErrorCategory(err), fmt.Sprintf("owned namespace %q could not be confirmed after Start (%s)", owner.Name, apiErrorCategory(err)), err)
	}
	if current == nil {
		return newNamespaceLifecycleError("confirm_failed", fmt.Sprintf("owned namespace %q confirmation returned no object", owner.Name), nil)
	}
	if current.GetUID() != owner.UID {
		return newNamespaceLifecycleError("uid_changed", fmt.Sprintf("owned namespace %q UID changed after Start", owner.Name), nil)
	}
	return nil
}

func deleteOwnedNamespace(client namespaceClient, owner namespaceOwner, options namespaceCleanupOptions) namespaceDeletion {
	return deleteOwnedNamespaceContext(context.Background(), client, owner, options)
}

func deleteOwnedNamespaceContext(parent context.Context, client namespaceClient, owner namespaceOwner, options namespaceCleanupOptions) namespaceDeletion {
	result := namespaceDeletion{Attempted: true, State: namespaceDeletionRetained}
	if client == nil || owner.Name == "" || owner.UID == "" {
		result.Err = newNamespaceLifecycleError("incomplete", "namespace ownership is incomplete", nil)
		return result
	}
	if parent == nil {
		parent = context.Background()
	}
	options = normalizeNamespaceCleanup(options)
	ctx, cancel := context.WithTimeout(parent, options.Timeout)
	defer cancel()

	uid := owner.UID
	err := client.Delete(ctx, owner.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if err != nil {
		switch {
		case apierrors.IsNotFound(err):
			result.Confirmed = true
			result.State = namespaceDeletionAlreadyAbsent
		case apierrors.IsConflict(err):
			result.State = namespaceDeletionConflict
			result.Err = newNamespaceLifecycleError("delete_conflict", fmt.Sprintf("namespace %q deletion conflicted with its UID precondition", owner.Name), err)
		default:
			result.Err = newNamespaceLifecycleError(apiErrorCategory(err), fmt.Sprintf("namespace %q deletion failed (%s)", owner.Name, apiErrorCategory(err)), err)
		}
		return result
	}
	result.Accepted = true

	ticker := time.NewTicker(options.PollInterval)
	defer ticker.Stop()
	for {
		current, getErr := client.Get(ctx, owner.Name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(getErr):
			result.Confirmed = true
			result.State = namespaceDeletionConfirmed
			return result
		case getErr != nil:
			if ctx.Err() != nil {
				result.State = namespaceDeletionAcceptedTimeout
				result.Err = newNamespaceLifecycleError("timeout", fmt.Sprintf("namespace %q deletion was accepted but disappearance was not confirmed", owner.Name), getErr)
				return result
			}
			result.Err = newNamespaceLifecycleError(apiErrorCategory(getErr), fmt.Sprintf("namespace %q deletion confirmation failed (%s)", owner.Name, apiErrorCategory(getErr)), getErr)
			return result
		case current == nil:
			result.Err = newNamespaceLifecycleError("confirm_failed", fmt.Sprintf("namespace %q deletion confirmation returned no object", owner.Name), nil)
			return result
		case current.GetUID() != owner.UID:
			result.State = namespaceDeletionConflict
			result.Err = newNamespaceLifecycleError("replacement_uid", fmt.Sprintf("namespace %q was replaced with a different UID during deletion polling", owner.Name), nil)
			return result
		}

		if ctx.Err() != nil {
			result.State = namespaceDeletionAcceptedTimeout
			result.Err = newNamespaceLifecycleError("timeout", fmt.Sprintf("namespace %q deletion was accepted but disappearance was not confirmed", owner.Name), ctx.Err())
			return result
		}
		select {
		case <-ctx.Done():
			result.State = namespaceDeletionAcceptedTimeout
			result.Err = newNamespaceLifecycleError("timeout", fmt.Sprintf("namespace %q deletion was accepted but disappearance was not confirmed", owner.Name), ctx.Err())
			return result
		case <-ticker.C:
		}
	}
}

func retainedNamespaceDeletion(created bool) namespaceDeletion {
	if created {
		return namespaceDeletion{State: namespaceDeletionRetained}
	}
	return namespaceDeletion{State: namespaceDeletionNotAttempted}
}

func apiErrorCategory(err error) string {
	switch {
	case apierrors.IsAlreadyExists(err):
		return "already_exists"
	case apierrors.IsConflict(err):
		return "conflict"
	case apierrors.IsNotFound(err):
		return "not_found"
	case apierrors.IsForbidden(err):
		return "forbidden"
	case apierrors.IsUnauthorized(err):
		return "unauthorized"
	case apierrors.IsTimeout(err):
		return "timeout"
	case apierrors.IsTooManyRequests(err):
		return "rate_limited"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "api_error"
	}
}

type envOps struct {
	Lookup func(string) (string, bool)
	Set    func(string, string) error
	Unset  func(string) error
}

func defaultEnvOps() envOps {
	return envOps{Lookup: os.LookupEnv, Set: os.Setenv, Unset: os.Unsetenv}
}

type savedEnvValue struct {
	value   string
	present bool
}

type envRestore struct {
	ops   envOps
	saved map[string]savedEnvValue
}

func (r *envRestore) restore() error {
	if r == nil {
		return nil
	}
	keys := []string{"KUBECONFIG", "CKTRAIN_KIND_CLUSTER"}
	var errs []error
	for _, key := range keys {
		saved, ok := r.saved[key]
		if !ok {
			continue
		}
		if saved.present {
			if err := r.ops.Set(key, saved.value); err != nil {
				errs = append(errs, fmt.Errorf("environment restore failed for %s", key))
			}
			continue
		}
		if err := r.ops.Unset(key); err != nil {
			errs = append(errs, fmt.Errorf("environment restore failed for %s", key))
		}
	}
	return errors.Join(errs...)
}

func pinSuiteEnvironment(ops envOps, kubeconfigPath, clusterName string) (*envRestore, error) {
	if ops.Lookup == nil || ops.Set == nil || ops.Unset == nil {
		return nil, errors.New("environment operations are required")
	}
	if strings.TrimSpace(kubeconfigPath) == "" || strings.TrimSpace(clusterName) == "" {
		return nil, errors.New("target kubeconfig and cluster name are required")
	}
	restore := &envRestore{ops: ops, saved: make(map[string]savedEnvValue, 2)}
	for _, key := range []string{"KUBECONFIG", "CKTRAIN_KIND_CLUSTER"} {
		value, present := ops.Lookup(key)
		restore.saved[key] = savedEnvValue{value: value, present: present}
	}
	if err := ops.Set("KUBECONFIG", kubeconfigPath); err != nil {
		_ = restore.restore()
		return nil, errors.New("environment pin failed for KUBECONFIG")
	}
	if err := ops.Set("CKTRAIN_KIND_CLUSTER", clusterName); err != nil {
		_ = restore.restore()
		return nil, errors.New("environment pin failed for CKTRAIN_KIND_CLUSTER")
	}
	return restore, nil
}

type requestTracker struct {
	mu             sync.Mutex
	active         int
	terminalActive int
	hijacked       map[net.Conn]struct{}
}

func newRequestTracker() *requestTracker {
	return &requestTracker{hijacked: make(map[net.Conn]struct{})}
}

func (t *requestTracker) begin(terminal bool) {
	t.mu.Lock()
	t.active++
	if terminal {
		t.terminalActive++
	}
	t.mu.Unlock()
}

func (t *requestTracker) end(terminal bool) {
	t.mu.Lock()
	t.active--
	if terminal {
		t.terminalActive--
	}
	t.mu.Unlock()
}

func (t *requestTracker) registerHijacked(conn net.Conn) {
	if conn == nil {
		return
	}
	t.mu.Lock()
	t.hijacked[conn] = struct{}{}
	t.mu.Unlock()
}

func (t *requestTracker) closeHijackedConnections() {
	t.mu.Lock()
	connections := make([]net.Conn, 0, len(t.hijacked))
	for conn := range t.hijacked {
		connections = append(connections, conn)
	}
	t.hijacked = make(map[net.Conn]struct{})
	t.mu.Unlock()
	for _, conn := range connections {
		_ = conn.Close()
	}
}

func (t *requestTracker) Active() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

func (t *requestTracker) TerminalActive() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.terminalActive
}

func (t *requestTracker) waitActive(timeout, poll time.Duration) bool {
	if timeout < 0 {
		timeout = 0
	}
	if poll <= 0 {
		poll = 20 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if t.Active() == 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(poll)
	}
}

func (t *requestTracker) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		terminal := isTerminalRequest(r)
		t.begin(terminal)
		defer t.end(terminal)
		next.ServeHTTP(&trackedResponseWriter{ResponseWriter: w, tracker: t}, r)
	})
}

func isTerminalRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, "/api/challenges/") || !strings.HasSuffix(r.URL.Path, "/terminal") {
		return false
	}
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

type trackedResponseWriter struct {
	http.ResponseWriter
	tracker *requestTracker
}

func (w *trackedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("underlying ResponseWriter does not implement http.Hijacker")
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.tracker.registerHijacked(conn)
	return conn, buffered, nil
}

func (w *trackedResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *trackedResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type httpDrainOptions struct {
	ShutdownTimeout   time.Duration
	DrainTimeout      time.Duration
	ForceCloseTimeout time.Duration
	PollInterval      time.Duration
}

func defaultHTTPDrainOptions() httpDrainOptions {
	return httpDrainOptions{
		ShutdownTimeout:   2 * time.Second,
		DrainTimeout:      5 * time.Second,
		ForceCloseTimeout: 2 * time.Second,
		PollInterval:      20 * time.Millisecond,
	}
}

func normalizeHTTPDrainOptions(options httpDrainOptions) httpDrainOptions {
	defaults := defaultHTTPDrainOptions()
	if options.ShutdownTimeout <= 0 {
		options.ShutdownTimeout = defaults.ShutdownTimeout
	}
	if options.DrainTimeout <= 0 {
		options.DrainTimeout = defaults.DrainTimeout
	}
	if options.ForceCloseTimeout <= 0 {
		options.ForceCloseTimeout = defaults.ForceCloseTimeout
	}
	if options.PollInterval <= 0 {
		options.PollInterval = defaults.PollInterval
	}
	return options
}

type trackedHTTPServer struct {
	Listener net.Listener
	Server   *http.Server
	Tracker  *requestTracker
	BaseURL  string
	Origin   string

	drain     httpDrainOptions
	closeOnce sync.Once
	closeErr  error
}

func newTrackedHTTPServer(handler http.Handler, drain httpDrainOptions) (*trackedHTTPServer, error) {
	if handler == nil {
		return nil, errors.New("HTTP handler is required")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("bind loopback listener: %w", err)
	}
	tracker := newRequestTracker()
	server := &http.Server{
		Handler:           tracker.Handler(handler),
		ReadHeaderTimeout: 10 * time.Second,
	}
	baseURL := "http://" + listener.Addr().String()
	wrapped := &trackedHTTPServer{
		Listener: listener,
		Server:   server,
		Tracker:  tracker,
		BaseURL:  baseURL,
		Origin:   baseURL,
		drain:    normalizeHTTPDrainOptions(drain),
	}
	go func() {
		_ = server.Serve(listener)
	}()
	return wrapped, nil
}

func (s *trackedHTTPServer) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		var errs []error
		shutdownCtx, cancel := context.WithTimeout(context.Background(), s.drain.ShutdownTimeout)
		shutdownErr := s.Server.Shutdown(shutdownCtx)
		cancel()
		if shutdownErr != nil && !errors.Is(shutdownErr, http.ErrServerClosed) && !errors.Is(shutdownErr, context.DeadlineExceeded) {
			errs = append(errs, fmt.Errorf("HTTP shutdown: %w", shutdownErr))
		}

		drained := s.Tracker.waitActive(s.drain.DrainTimeout, s.drain.PollInterval)
		if !drained {
			s.Tracker.closeHijackedConnections()
			drained = s.Tracker.waitActive(s.drain.ForceCloseTimeout, s.drain.PollInterval)
		}
		if !drained {
			_ = s.Server.Close()
			s.Tracker.closeHijackedConnections()
			drained = s.Tracker.waitActive(s.drain.ForceCloseTimeout, s.drain.PollInterval)
		}
		if !drained {
			errs = append(errs, fmt.Errorf("HTTP handlers did not drain: %d active", s.Tracker.Active()))
		}
		if err := s.Server.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, fmt.Errorf("HTTP close: %w", err))
		}
		s.closeErr = errors.Join(errs...)
	})
	return s.closeErr
}

type exampleFixtureConfig struct {
	Plan            *fixturePlan
	NamespaceClient namespaceClient
	RuntimeParent   string
	Drain           httpDrainOptions
	Cleanup         namespaceCleanupOptions
}

type exampleFixture struct {
	RuntimeDir      string
	Prepared        *preparedFixture
	Namespace       string
	NamespaceObject *unstructured.Unstructured
	ProgressFile    string

	HTTP    *trackedHTTPServer
	BaseURL string
	Origin  string

	namespaceClient  namespaceClient
	cleanup          namespaceCleanupOptions
	drain            httpDrainOptions
	owner            namespaceOwner
	namespaceCreated bool
}

func newExampleFixture(cfg exampleFixtureConfig) (*exampleFixture, error) {
	if cfg.Plan == nil {
		return nil, errors.New("fixture plan is required")
	}
	if cfg.NamespaceClient == nil {
		return nil, errors.New("namespace client is required")
	}
	runtimeDir, err := os.MkdirTemp(cfg.RuntimeParent, "ck-train-e2e-*")
	if err != nil {
		return nil, errors.New("private runtime directory could not be created")
	}
	if err := os.Chmod(runtimeDir, 0o700); err != nil { //nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		_ = os.RemoveAll(runtimeDir)
		return nil, errors.New("private runtime directory could not be protected")
	}
	cleanupRuntime := func() {
		_ = os.RemoveAll(runtimeDir)
	}
	prepared, err := cfg.Plan.materialize(filepath.Join(runtimeDir, "challenges"))
	if err != nil {
		cleanupRuntime()
		return nil, err
	}
	progressFile := filepath.Join(runtimeDir, "progress.json")
	server, err := app.NewServer(app.Config{
		Address:       "127.0.0.1:0",
		ChallengesDir: prepared.Root,
		ProgressFile:  progressFile,
	})
	if err != nil {
		cleanupRuntime()
		return nil, fmt.Errorf("create app server: %w", err)
	}
	httpServer, err := newTrackedHTTPServer(server.Routes(), cfg.Drain)
	if err != nil {
		cleanupRuntime()
		return nil, err
	}
	return &exampleFixture{
		RuntimeDir:       runtimeDir,
		Prepared:         prepared,
		Namespace:        prepared.Namespace,
		NamespaceObject:  prepared.NamespaceObject.DeepCopy(),
		ProgressFile:     progressFile,
		HTTP:             httpServer,
		BaseURL:          httpServer.BaseURL,
		Origin:           httpServer.Origin,
		namespaceClient:  cfg.NamespaceClient,
		cleanup:          normalizeNamespaceCleanup(cfg.Cleanup),
		drain:            normalizeHTTPDrainOptions(cfg.Drain),
		namespaceCreated: false,
	}, nil
}

func (f *exampleFixture) CreateNamespace(ctx context.Context) (namespaceOwner, error) {
	if f == nil {
		return namespaceOwner{}, errors.New("fixture is not initialized")
	}
	if f.namespaceCreated {
		return namespaceOwner{}, errors.New("namespace already created for fixture")
	}
	owner, err := createOwnedNamespace(ctx, f.namespaceClient, f.NamespaceObject)
	if err != nil {
		return namespaceOwner{}, err
	}
	f.owner = owner
	f.namespaceCreated = true
	return owner, nil
}

func (f *exampleFixture) ConfirmNamespace(ctx context.Context) error {
	if f == nil || !f.namespaceCreated {
		return errors.New("namespace has not been created")
	}
	return confirmOwnedNamespaceUID(ctx, f.namespaceClient, f.owner)
}

func (f *exampleFixture) Owner() namespaceOwner {
	if f == nil {
		return namespaceOwner{}
	}
	return f.owner
}

func (f *exampleFixture) DeleteNamespace() namespaceDeletion {
	if f == nil || !f.namespaceCreated {
		return namespaceDeletion{State: namespaceDeletionNotAttempted}
	}
	return deleteOwnedNamespace(f.namespaceClient, f.owner, f.cleanup)
}

func (f *exampleFixture) RetainNamespace() namespaceDeletion {
	if f == nil {
		return namespaceDeletion{State: namespaceDeletionNotAttempted}
	}
	return retainedNamespaceDeletion(f.namespaceCreated)
}

func (f *exampleFixture) DrainHTTP() error {
	if f == nil {
		return nil
	}
	if f.HTTP != nil {
		httpServer := f.HTTP
		f.HTTP = nil
		return httpServer.Close()
	}
	return nil
}

func (f *exampleFixture) RemoveRuntime() error {
	if f == nil {
		return nil
	}
	if f.RuntimeDir == "" {
		return nil
	}
	runtimeDir := f.RuntimeDir
	f.RuntimeDir = ""
	if err := os.RemoveAll(runtimeDir); err != nil {
		return fmt.Errorf("remove runtime directory failed")
	}
	return nil
}

func (f *exampleFixture) Close() error {
	if f == nil {
		return nil
	}
	return errors.Join(f.DrainHTTP(), f.RemoveRuntime())
}
