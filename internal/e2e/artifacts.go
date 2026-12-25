package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/PeterKopa/ck-train/internal/challenges"
)

const (
	captureOff       = "off"
	captureOnFailure = "on-failure"
	captureAlways    = "always"
)

type CaptureLimits struct {
	MaxWidth         int
	MaxHeight        int
	MaxFPS           int
	MaxDuration      time.Duration
	MaxFrames        int
	MaxBytes         int64
	QueueDepth       int
	SuiteMediaBudget int64
}

func defaultCaptureLimits() CaptureLimits {
	return CaptureLimits{
		MaxWidth:         640,
		MaxHeight:        480,
		MaxFPS:           10,
		MaxDuration:      60 * time.Second,
		MaxFrames:        300,
		MaxBytes:         20 << 20,
		QueueDepth:       64,
		SuiteMediaBudget: 200 << 20,
	}
}

func normalizeCaptureLimits(limits CaptureLimits) CaptureLimits {
	defaults := defaultCaptureLimits()
	if limits.MaxWidth <= 0 {
		limits.MaxWidth = defaults.MaxWidth
	}
	if limits.MaxHeight <= 0 {
		limits.MaxHeight = defaults.MaxHeight
	}
	if limits.MaxFPS <= 0 {
		limits.MaxFPS = defaults.MaxFPS
	}
	if limits.MaxDuration <= 0 {
		limits.MaxDuration = defaults.MaxDuration
	}
	if limits.MaxFrames <= 0 {
		limits.MaxFrames = defaults.MaxFrames
	}
	if limits.MaxBytes <= 0 {
		limits.MaxBytes = defaults.MaxBytes
	}
	if limits.QueueDepth <= 0 {
		limits.QueueDepth = defaults.QueueDepth
	}
	if limits.SuiteMediaBudget <= 0 {
		limits.SuiteMediaBudget = defaults.SuiteMediaBudget
	}
	return limits
}

type CaptureOptions struct {
	Screenshots string
	Video       string
	Limits      CaptureLimits
}

type captureOutcome struct {
	Passed bool
}

type capturePublishResult struct {
	Artifacts    []string
	Errors       []string
	AllowedNames []string
}

type captureController interface {
	StopCapture(ctx context.Context, outcome captureOutcome) error
	PublishCapture(outcome captureOutcome) capturePublishResult
}

type captureError struct {
	code  string
	cause error
}

func (e *captureError) Error() string {
	if e == nil {
		return "capture_error"
	}
	return e.code
}

func (e *captureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func newCaptureError(code string, cause error) error {
	return &captureError{code: code, cause: cause}
}

func captureErrorIssue(err error) string {
	if err == nil {
		return ""
	}
	var captureErr *captureError
	if errors.As(err, &captureErr) && safeCaptureCode(captureErr.code) {
		return "capture_" + captureErr.code
	}
	return "capture_error"
}

func safeCaptureCode(code string) bool {
	switch code {
	case "backend_start_failed",
		"backend_stop_failed",
		"screenshot_failed",
		"checkpoint_failed",
		"checkpoint_dropped",
		"checkpoint_timeout",
		"stop_timeout",
		"media_ineligible",
		"limit_exceeded",
		"budget_exceeded",
		"not_started",
		"not_stopped",
		"publish_failed",
		"staging_failed",
		"frame_archive_failed",
		"unsupported_media",
		"diagnostics_failed":
		return true
	default:
		return false
	}
}

type suiteMediaBudget struct {
	mu    sync.Mutex
	limit int64
	used  int64
}

func newSuiteMediaBudget(limit int64) *suiteMediaBudget {
	if limit <= 0 {
		limit = defaultCaptureLimits().SuiteMediaBudget
	}
	return &suiteMediaBudget{limit: limit}
}

func (b *suiteMediaBudget) reserve(size int64) bool {
	if b == nil || size <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used+size > b.limit {
		return false
	}
	b.used += size
	return true
}

func (b *suiteMediaBudget) release(size int64) {
	if b == nil || size <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= size
	if b.used < 0 {
		b.used = 0
	}
}

func (b *suiteMediaBudget) Used() int64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

type artifactKind string

const (
	artifactScreenshot   artifactKind = "screenshot"
	artifactVideoArchive artifactKind = "video"
	artifactTranscript   artifactKind = "transcript"
	artifactVerification artifactKind = "verification"
)

type artifactDescriptor struct {
	Kind      artifactKind
	Name      string
	MediaType string
	Path      string
	Size      int64
	Media     bool
	Reserved  int64
}

func allowedArtifactMediaType(name string, kind artifactKind) (string, bool) {
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return "", false
	}
	lower := strings.ToLower(name)
	switch kind {
	case artifactScreenshot:
		switch {
		case strings.HasSuffix(lower, ".png"):
			return "image/png", true
		case strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".jpeg"):
			return "image/jpeg", true
		}
	case artifactVideoArchive:
		if strings.HasSuffix(lower, ".zip") {
			return "application/zip", true
		}
	case artifactTranscript:
		if strings.HasSuffix(lower, ".txt") {
			return "text/plain; charset=utf-8", true
		}
	case artifactVerification:
		if strings.HasSuffix(lower, ".json") {
			return "application/json", true
		}
	}
	return "", false
}

var generatedArtifactNamePatterns = map[artifactKind]*regexp.Regexp{
	artifactScreenshot:   regexp.MustCompile(`^(ready|verified|failure)-(terminal|status|results|viewport)\.(png|jpg|jpeg)$`),
	artifactVideoArchive: regexp.MustCompile(`^video-frames\.zip$`),
	artifactTranscript:   regexp.MustCompile(`^transcript\.txt$`),
	artifactVerification: regexp.MustCompile(`^verification\.json$`),
}

func generatedArtifactNameAllowed(name string, kind artifactKind) bool {
	pattern := generatedArtifactNamePatterns[kind]
	return pattern != nil && pattern.MatchString(name)
}

func sanitizeArtifactSegment(value string) string {
	var builder strings.Builder
	lastHyphen := false
	for _, r := range strings.ToLower(value) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			builder.WriteRune(r)
			lastHyphen = false
			continue
		}
		if !lastHyphen && builder.Len() > 0 {
			builder.WriteByte('-')
			lastHyphen = true
		}
	}
	result := strings.Trim(builder.String(), "-")
	if result == "" {
		return "example"
	}
	if len(result) > 120 {
		result = strings.TrimRight(result[:120], "-")
	}
	return result
}

type artifactManager struct {
	root   string
	budget *suiteMediaBudget
}

func newArtifactManager(root string, budget *suiteMediaBudget) (*artifactManager, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("artifact directory is required")
	}
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, errors.New("artifact directory could not be resolved")
	}
	return &artifactManager{root: absolute, budget: budget}, nil
}

func (m *artifactManager) newUploadDir(prefix string) (string, error) {
	if m == nil || m.root == "" {
		return "", errors.New("artifact manager is not configured")
	}
	if err := os.MkdirAll(m.root, 0o750); err != nil {
		return "", errors.New("artifact root could not be created")
	}
	rootInfo, err := os.Lstat(m.root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", errors.New("artifact root is not a safe directory")
	}
	uploadDir, err := os.MkdirTemp(m.root, sanitizeArtifactSegment(prefix)+"-*")
	if err != nil {
		return "", errors.New("upload directory could not be created")
	}
	if err := os.Chmod(uploadDir, 0o700); err != nil { //nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		_ = os.RemoveAll(uploadDir)
		return "", errors.New("upload directory could not be protected")
	}
	if err := validateContainedUploadDir(m.root, uploadDir); err != nil {
		_ = os.RemoveAll(uploadDir)
		return "", err
	}
	return uploadDir, nil
}

func validateContainedUploadDir(root, dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("upload directory is not a regular directory")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return errors.New("artifact root could not be resolved")
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return errors.New("upload directory could not be resolved")
	}
	relative, err := filepath.Rel(resolvedRoot, resolvedDir)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("upload directory escapes the artifact root")
	}
	return nil
}

func publishFileExclusive(directory, name string, content []byte) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "\\") || strings.Contains(name, "..") {
		return "", errors.New("unsafe artifact name")
	}
	info, err := os.Lstat(directory)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("destination directory is not a safe directory")
	}
	target := filepath.Join(directory, name)
	if filepath.Dir(target) != filepath.Clean(directory) {
		return "", errors.New("artifact escapes destination directory")
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // target is a validated generated name inside the owned upload directory.
	if err != nil {
		return "", errors.New("artifact could not be created exclusively")
	}
	_, writeErr := file.Write(content)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(target)
		return "", errors.New("artifact could not be written")
	}
	return target, nil
}

// mediaGuard fails closed for media eligibility over the whole capture interval.
type mediaGuard struct {
	mu                 sync.Mutex
	expectedURL        string
	allowedLines       map[string]struct{}
	trustedLines       map[string]struct{}
	allowedPatterns    []*regexp.Regexp
	approvedPage       bool
	navigationSeen     bool
	sawApprovedVisible bool
	disqualified       bool
	reason             string
	ptyPending         []byte
	ptyLine            []rune
	ptyCursor          int
	ptyEscape          int
	transcript         []string
}

const (
	ptyEscapeNone = iota
	ptyEscapeStart
	ptyEscapeCSI
	ptyEscapeOSC
	ptyEscapeOSCStart
)

var (
	ansiCSIExpr    = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCExpr    = regexp.MustCompile(`\x1b\][^\x07]*(?:\x07|\x1b\\)`)
	ansiSingleExpr = regexp.MustCompile(`\x1b[@-_]`)
)

func newMediaGuard(expectedURL string, allowedLines []string, allowedPatterns []*regexp.Regexp) *mediaGuard {
	guard := &mediaGuard{
		expectedURL:     expectedURL,
		allowedLines:    make(map[string]struct{}, len(allowedLines)),
		trustedLines:    make(map[string]struct{}),
		allowedPatterns: append([]*regexp.Regexp(nil), allowedPatterns...),
	}
	for _, line := range allowedLines {
		if normalized := strings.TrimSpace(line); normalized != "" {
			guard.allowedLines[normalized] = struct{}{}
		}
	}
	return guard
}

func (g *mediaGuard) AllowLine(line string) {
	if g == nil {
		return
	}
	normalized := strings.TrimSpace(line)
	if normalized == "" {
		return
	}
	g.mu.Lock()
	g.allowedLines[normalized] = struct{}{}
	g.mu.Unlock()
}

func (g *mediaGuard) AllowTrustedLine(line string) {
	if g == nil {
		return
	}
	normalized := strings.TrimSpace(line)
	if normalized == "" {
		return
	}
	g.mu.Lock()
	g.allowedLines[normalized] = struct{}{}
	g.trustedLines[normalized] = struct{}{}
	g.mu.Unlock()
}

func (g *mediaGuard) AllowPattern(pattern *regexp.Regexp) {
	if g == nil || pattern == nil {
		return
	}
	g.mu.Lock()
	g.allowedPatterns = append(g.allowedPatterns, pattern)
	g.mu.Unlock()
}

func (g *mediaGuard) ObserveNavigation(url string, status int) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disqualified {
		return
	}
	if url != g.expectedURL || status < 200 || status >= 300 {
		g.disqualifyLocked("unexpected_navigation")
		return
	}
	g.approvedPage = true
	g.navigationSeen = true
}

func (g *mediaGuard) Disqualify(reason string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.disqualifyLocked(reason)
	g.mu.Unlock()
}

func (g *mediaGuard) disqualifyLocked(reason string) {
	if g.disqualified {
		return
	}
	if !safeMediaReason(reason) {
		reason = "unknown_observation"
	}
	g.disqualified = true
	g.reason = reason
}

func safeMediaReason(reason string) bool {
	switch reason {
	case "unexpected_navigation",
		"unknown_visible_text",
		"sensitive_content",
		"incomplete_observation",
		"invalid_pty_frame",
		"stale_socket",
		"wrong_socket",
		"duplicate_input",
		"missing_input",
		"missing_visible_observation",
		"rendered_error_state",
		"rendered_unaccounted",
		"api_failure",
		"malformed_response",
		"render_mismatch",
		"terminal_disconnected":
		return true
	default:
		return false
	}
}

func (g *mediaGuard) ObserveVisibleText(text string) {
	if g == nil {
		return
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		g.ObserveVisibleLine(line)
	}
}

func (g *mediaGuard) ObserveVisibleLine(line string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.observeLineLocked(line)
	g.mu.Unlock()
}

func (g *mediaGuard) observeLineLocked(line string) {
	if g.disqualified {
		return
	}
	normalized := strings.TrimSpace(line)
	if normalized == "" {
		return
	}
	if strings.HasPrefix(normalized, "ck-train>") {
		remainder := strings.TrimSpace(strings.TrimPrefix(normalized, "ck-train>"))
		if remainder == "" {
			g.sawApprovedVisible = true
			g.appendTranscriptLocked("ck-train>")
			return
		}
		normalized = remainder
	}
	if _, trusted := g.trustedLines[normalized]; !trusted && isSensitiveVisibleText(normalized) {
		g.disqualifyLocked("sensitive_content")
		return
	}
	exactAllowed := g.exactAllowedLineLocked(normalized)
	if !exactAllowed && !g.allowedLineLocked(normalized) {
		g.disqualifyLocked("unknown_visible_text")
		return
	}
	g.sawApprovedVisible = true
	g.appendTranscriptLocked(normalized)
}

func (g *mediaGuard) exactAllowedLineLocked(line string) bool {
	if _, ok := g.allowedLines[line]; ok {
		return true
	}
	for _, pattern := range g.allowedPatterns {
		if pattern.MatchString(line) {
			return true
		}
	}
	return false
}

func (g *mediaGuard) allowedLineLocked(line string) bool {
	if g.allowedLineCandidateLocked(line) {
		return true
	}
	if strings.HasPrefix(line, "<") {
		candidate := strings.TrimSpace(strings.TrimPrefix(line, "<"))
		if candidate != "" && g.allowedLineCandidateLocked(candidate) {
			return true
		}
	}
	return false
}

func (g *mediaGuard) allowedLineCandidateLocked(line string) bool {
	if _, ok := g.allowedLines[line]; ok {
		return true
	}
	for allowed := range g.allowedLines {
		if allowed != "" && strings.Contains(allowed, line) {
			return true
		}
	}
	for _, pattern := range g.allowedPatterns {
		if pattern.MatchString(line) {
			return true
		}
	}
	return false
}

func (g *mediaGuard) appendTranscriptLocked(line string) {
	if len(g.transcript) >= 500 {
		return
	}
	g.transcript = append(g.transcript, sanitizeText(line, 300))
}

func isSensitiveVisibleText(line string) bool {
	lower := strings.ToLower(line)
	for _, marker := range []string{
		"sentinel",
		"secret",
		"token",
		"password",
		"kubeconfig",
		"authorization",
		"bearer ",
		"client-key",
		"private key",
		"begin certificate",
		"begin rsa",
		"begin openssh",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func (g *mediaGuard) ObservePTYBinary(data []byte) {
	if g == nil || len(data) == 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disqualified {
		return
	}
	g.ptyPending = append(g.ptyPending, data...)
	for len(g.ptyPending) > 0 {
		b := g.ptyPending[0]
		if b < 0x80 {
			g.ptyPending = g.ptyPending[1:]
			if !g.consumePTYByteLocked(rune(b)) {
				return
			}
			continue
		}
		if !utf8.FullRune(g.ptyPending) {
			return
		}
		r, size := utf8.DecodeRune(g.ptyPending)
		if r == utf8.RuneError && size == 1 {
			g.disqualifyLocked("invalid_pty_frame")
			return
		}
		g.ptyPending = g.ptyPending[size:]
		if !g.consumePTYByteLocked(r) {
			return
		}
	}
}

func (g *mediaGuard) consumePTYByteLocked(r rune) bool {
	switch g.ptyEscape {
	case ptyEscapeStart:
		switch r {
		case '[':
			g.ptyEscape = ptyEscapeCSI
		case ']':
			g.ptyEscape = ptyEscapeOSC
		default:
			g.ptyEscape = ptyEscapeNone
		}
		return true
	case ptyEscapeCSI:
		if r >= 0x40 && r <= 0x7e {
			g.ptyEscape = ptyEscapeNone
		}
		return true
	case ptyEscapeOSC:
		switch r {
		case 0x07:
			g.ptyEscape = ptyEscapeNone
		case 0x1b:
			g.ptyEscape = ptyEscapeOSCStart
		}
		return true
	case ptyEscapeOSCStart:
		if r == '\\' {
			g.ptyEscape = ptyEscapeNone
		} else if r != 0x1b {
			g.ptyEscape = ptyEscapeOSC
		}
		return true
	}
	switch r {
	case 0x1b:
		g.ptyEscape = ptyEscapeStart
		return true
	case '\n':
		g.finishPTYLineLocked()
		return !g.disqualified
	case '\r':
		g.checkPTYTransientContentLocked()
		if g.disqualified {
			return false
		}
		g.ptyCursor = 0
		return true
	case '\b':
		g.checkPTYTransientContentLocked()
		if g.disqualified {
			return false
		}
		if g.ptyCursor > 0 {
			g.ptyCursor--
		}
		return true
	case '\t':
		g.writePTYRuneLocked(r)
		return true
	}
	if r < 0x20 || r == 0x7f {
		return true
	}
	g.writePTYRuneLocked(r)
	return true
}

func (g *mediaGuard) checkPTYTransientContentLocked() {
	if len(g.ptyLine) == 0 {
		return
	}
	normalized := strings.TrimSpace(stripTerminalControl(string(g.ptyLine)))
	if normalized == "" {
		return
	}
	if strings.HasPrefix(normalized, "ck-train>") {
		normalized = strings.TrimSpace(strings.TrimPrefix(normalized, "ck-train>"))
	}
	if normalized == "" {
		return
	}
	if _, trusted := g.trustedLines[normalized]; trusted {
		return
	}
	if isSensitiveVisibleText(normalized) {
		g.disqualifyLocked("sensitive_content")
		return
	}
	if !g.allowedLineLocked(normalized) {
		g.disqualifyLocked("unknown_visible_text")
	}
}

func (g *mediaGuard) writePTYRuneLocked(r rune) {
	if g.ptyCursor < len(g.ptyLine) {
		g.ptyLine[g.ptyCursor] = r
	} else {
		for len(g.ptyLine) < g.ptyCursor {
			g.ptyLine = append(g.ptyLine, ' ')
		}
		g.ptyLine = append(g.ptyLine, r)
	}
	g.ptyCursor++
}

func (g *mediaGuard) finishPTYLineLocked() {
	if len(g.ptyLine) == 0 {
		g.ptyCursor = 0
		return
	}
	line := stripTerminalControl(string(g.ptyLine))
	g.ptyLine = nil
	g.ptyCursor = 0
	g.observeLineLocked(line)
}

func (g *mediaGuard) FinishPTY() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disqualified {
		return
	}
	if len(g.ptyPending) > 0 || g.ptyEscape != ptyEscapeNone {
		g.disqualifyLocked("incomplete_observation")
		return
	}
	if len(g.ptyLine) > 0 {
		line := stripTerminalControl(string(g.ptyLine))
		g.ptyLine = nil
		g.ptyCursor = 0
		g.observeLineLocked(line)
	}
}

func stripTerminalControl(line string) string {
	line = ansiOSCExpr.ReplaceAllString(line, "")
	line = ansiCSIExpr.ReplaceAllString(line, "")
	line = ansiSingleExpr.ReplaceAllString(line, "")
	var builder strings.Builder
	for _, r := range line {
		if r == '\t' || r >= 0x20 && r != 0x7f {
			builder.WriteRune(r)
		}
	}
	return strings.TrimSpace(builder.String())
}

func (g *mediaGuard) Eligible() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.approvedPage && g.navigationSeen && g.sawApprovedVisible && !g.disqualified
}

func (g *mediaGuard) PageApproved() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.approvedPage && g.navigationSeen
}

func (g *mediaGuard) Reason() string {
	if g == nil {
		return "unknown_observation"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disqualified {
		return g.reason
	}
	if !g.navigationSeen || !g.approvedPage {
		return "unexpected_navigation"
	}
	if !g.sawApprovedVisible {
		return "missing_visible_observation"
	}
	return ""
}

func (g *mediaGuard) TranscriptLines() []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.transcript...)
}

type captureFrame struct {
	Data      []byte
	Timestamp time.Time
	Ack       func()
}

type captureBackend interface {
	StartScreencast(ctx context.Context, limits CaptureLimits, onFrame func(captureFrame)) error
	StopScreencast(ctx context.Context) error
	CaptureScreenshot(ctx context.Context, selector string) ([]byte, string, error)
}

type captureSessionConfig struct {
	Options          CaptureOptions
	Backend          captureBackend
	Guard            *mediaGuard
	StagingParent    string
	ArtifactRoot     string
	ExampleKey       string
	Budget           *suiteMediaBudget
	Now              func() time.Time
	ProcessorGate    <-chan struct{}
	OperationTimeout time.Duration
	StopTimeout      time.Duration
	WriteFile        func(string, []byte, os.FileMode) error
}

type captureJobKind int

const (
	captureJobCheckpoint captureJobKind = iota
	captureJobFailureScreenshots
	captureJobVideoArchive
	captureJobVerification
	captureJobTranscript
)

type captureJob struct {
	kind         captureJobKind
	name         string
	artifactKind artifactKind
	mediaType    string
	data         []byte
}

const (
	defaultCaptureOperationTimeout = 5 * time.Second
	defaultCaptureStopTimeout      = 10 * time.Second
)

type captureSession struct {
	mu      sync.Mutex
	stageMu sync.Mutex
	options CaptureOptions
	limits  CaptureLimits
	backend captureBackend
	guard   *mediaGuard
	now     func() time.Time
	write   func(string, []byte, os.FileMode) error

	stagingDir  string
	artifactDir string
	budget      *suiteMediaBudget

	workCtx          context.Context
	cancelWork       context.CancelFunc
	operationTimeout time.Duration
	stopTimeout      time.Duration

	queue          chan captureFrame
	processorDone  chan struct{}
	processorGate  <-chan struct{}
	queueClosed    bool
	jobs           chan captureJob
	jobsClosed     bool
	workerDone     chan struct{}
	screencastDone chan struct{}
	started        bool
	stopped        bool
	aborted        bool
	startedAt      time.Time
	lastStored     time.Time
	received       int
	storedFrames   int
	droppedFrames  int
	bytesReserved  int64
	frameBytes     int64
	hadMedia       bool
	frames         [][]byte
	descriptors    []artifactDescriptor
	diagnostics    []artifactDescriptor
	captureErrors  []string
	published      bool
}

func newCaptureSession(cfg captureSessionConfig) (*captureSession, error) {
	if cfg.Backend == nil {
		return nil, newCaptureError("staging_failed", errors.New("capture backend is required"))
	}
	if cfg.Guard == nil {
		return nil, newCaptureError("staging_failed", errors.New("media guard is required"))
	}
	limits := normalizeCaptureLimits(cfg.Options.Limits)
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	parent := cfg.StagingParent
	if parent == "" {
		parent = os.TempDir()
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, newCaptureError("staging_failed", err)
	}
	stagingDir, err := os.MkdirTemp(parent, "ck-train-capture-*")
	if err != nil {
		return nil, newCaptureError("staging_failed", err)
	}
	if err := os.Chmod(stagingDir, 0o700); err != nil { //nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		_ = os.RemoveAll(stagingDir)
		return nil, newCaptureError("staging_failed", err)
	}
	artifactDir := ""
	if cfg.ArtifactRoot != "" {
		manager, err := newArtifactManager(cfg.ArtifactRoot, cfg.Budget)
		if err != nil {
			_ = os.RemoveAll(stagingDir)
			return nil, newCaptureError("staging_failed", err)
		}
		key := sanitizeArtifactSegment(cfg.ExampleKey)
		artifactDir, err = manager.newUploadDir(key)
		if err != nil {
			_ = os.RemoveAll(stagingDir)
			return nil, newCaptureError("staging_failed", err)
		}
	}
	operationTimeout := cfg.OperationTimeout
	if operationTimeout <= 0 {
		operationTimeout = defaultCaptureOperationTimeout
	}
	stopTimeout := cfg.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = defaultCaptureStopTimeout
	}
	workCtx, cancelWork := context.WithCancel(context.Background())
	writeFile := cfg.WriteFile
	if writeFile == nil {
		writeFile = os.WriteFile
	}
	return &captureSession{
		options:          cfg.Options,
		limits:           limits,
		backend:          cfg.Backend,
		guard:            cfg.Guard,
		now:              now,
		write:            writeFile,
		stagingDir:       stagingDir,
		artifactDir:      artifactDir,
		budget:           cfg.Budget,
		workCtx:          workCtx,
		cancelWork:       cancelWork,
		operationTimeout: operationTimeout,
		stopTimeout:      stopTimeout,
		queue:            make(chan captureFrame, limits.QueueDepth),
		processorDone:    make(chan struct{}),
		processorGate:    cfg.ProcessorGate,
		jobs:             make(chan captureJob, 16),
		workerDone:       make(chan struct{}),
	}, nil
}

func (s *captureSession) Discard() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.aborted = true
	s.stopped = true
	if s.started {
		if !s.jobsClosed {
			close(s.jobs)
			s.jobsClosed = true
		}
		if !s.queueClosed {
			close(s.queue)
			s.queueClosed = true
		}
	}
	s.releaseAllReservationsLocked()
	s.descriptors = nil
	s.diagnostics = nil
	s.published = true
	stagingDir := s.stagingDir
	artifactDir := s.artifactDir
	s.mu.Unlock()
	s.cancelWork()
	if stagingDir != "" {
		_ = os.RemoveAll(stagingDir)
	}
	if artifactDir != "" {
		_ = os.RemoveAll(artifactDir)
	}
}

func (s *captureSession) Start(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	if s.stopped {
		s.mu.Unlock()
		return newCaptureError("not_started", errors.New("capture session already stopped"))
	}
	s.started = true
	s.startedAt = s.now()
	videoEnabled := s.options.Video != captureOff
	s.mu.Unlock()

	go s.processFrames()
	go s.processCaptureJobs()
	if videoEnabled {
		done := make(chan struct{})
		s.mu.Lock()
		s.screencastDone = done
		s.mu.Unlock()
		go func() {
			defer close(done)
			startCtx, cancel := context.WithTimeout(s.workCtx, s.operationTimeout)
			defer cancel()
			if err := s.backend.StartScreencast(startCtx, s.limits, s.handleFrame); err != nil {
				s.recordCaptureError("backend_start_failed")
			}
		}()
	}
	return nil
}

func (s *captureSession) processCaptureJobs() {
	defer close(s.workerDone)
	for job := range s.jobs {
		s.mu.Lock()
		aborted := s.aborted
		s.mu.Unlock()
		if aborted {
			continue
		}
		s.processCaptureJob(job)
	}
}

func (s *captureSession) processCaptureJob(job captureJob) {
	switch job.kind {
	case captureJobVerification, captureJobTranscript:
		if err := s.stageBytes(job.artifactKind, job.name, job.mediaType, job.data, false); err != nil {
			s.recordJobError(err, false)
		}
	case captureJobVideoArchive:
		if err := s.buildVideoArchive(); err != nil {
			s.recordJobError(err, false)
		}
	default:
		opCtx, cancel := context.WithTimeout(s.workCtx, s.operationTimeout)
		err := s.captureScreenshots(opCtx, job.name)
		timedOut := errors.Is(opCtx.Err(), context.DeadlineExceeded) || errors.Is(opCtx.Err(), context.Canceled)
		cancel()
		if err == nil {
			return
		}
		if job.kind == captureJobFailureScreenshots {
			if captureErrorIssue(err) == "capture_media_ineligible" {
				s.recordCaptureError("media_ineligible")
			} else {
				s.recordCaptureError("screenshot_failed")
			}
			return
		}
		if timedOut {
			s.recordCaptureError("checkpoint_timeout")
			return
		}
		s.recordJobError(err, true)
	}
}

func (s *captureSession) recordJobError(err error, fallbackCheckpoint bool) {
	issue := captureErrorIssue(err)
	if issue != "" && issue != "capture_error" {
		s.recordCaptureError(strings.TrimPrefix(issue, "capture_"))
		return
	}
	if fallbackCheckpoint {
		s.recordCaptureError("checkpoint_failed")
	}
}

func (s *captureSession) handleFrame(frame captureFrame) {
	if frame.Ack != nil {
		frame.Ack()
	}
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.stopped || s.queueClosed || s.aborted {
		return
	}
	s.received++
	timestamp := frame.Timestamp
	if timestamp.IsZero() {
		timestamp = s.now()
	}
	select {
	case s.queue <- captureFrame{Data: append([]byte(nil), frame.Data...), Timestamp: timestamp}:
	default:
		s.droppedFrames++
	}
}

func (s *captureSession) processFrames() {
	defer close(s.processorDone)
	for {
		if s.processorGate != nil {
			<-s.processorGate
		}
		frame, ok := <-s.queue
		if !ok {
			return
		}
		s.processFrame(frame)
	}
}

func (s *captureSession) processFrame(frame captureFrame) {
	if len(frame.Data) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aborted {
		s.droppedFrames++
		return
	}
	if !s.startedAt.IsZero() && frame.Timestamp.Sub(s.startedAt) > s.limits.MaxDuration {
		s.droppedFrames++
		return
	}
	interval := time.Second / time.Duration(s.limits.MaxFPS)
	if !s.lastStored.IsZero() && frame.Timestamp.Sub(s.lastStored) < interval {
		s.droppedFrames++
		return
	}
	size := int64(len(frame.Data))
	if s.storedFrames >= s.limits.MaxFrames || s.bytesReserved+size > s.limits.MaxBytes {
		s.droppedFrames++
		return
	}
	if !s.budget.reserve(size) {
		s.droppedFrames++
		s.recordCaptureErrorLocked("budget_exceeded")
		return
	}
	s.frames = append(s.frames, append([]byte(nil), frame.Data...))
	s.storedFrames++
	s.bytesReserved += size
	s.frameBytes += size
	s.hadMedia = true
	s.lastStored = frame.Timestamp
}

func (s *captureSession) enqueueJob(job captureJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.jobsClosed || s.aborted {
		return false
	}
	select {
	case s.jobs <- job:
		return true
	default:
		s.recordCaptureErrorLocked("checkpoint_dropped")
		return false
	}
}

func (s *captureSession) Checkpoint(ctx context.Context, name string) error {
	if s == nil {
		return nil
	}
	_ = ctx
	s.mu.Lock()
	mode := s.options.Screenshots
	started := s.started
	stopped := s.stopped
	jobsClosed := s.jobsClosed
	aborted := s.aborted
	s.mu.Unlock()
	if mode != captureAlways {
		return nil
	}
	if !started || stopped || jobsClosed || aborted {
		return newCaptureError("not_started", errors.New("capture session is not active"))
	}
	s.enqueueJob(captureJob{kind: captureJobCheckpoint, name: name})
	return nil
}

func (s *captureSession) captureScreenshots(ctx context.Context, prefix string) error {
	if !s.guard.Eligible() {
		return newCaptureError("media_ineligible", nil)
	}
	prefix = sanitizeArtifactSegment(prefix)
	selectors := []struct {
		name     string
		selector string
	}{
		{name: "terminal", selector: "#terminal"},
		{name: "status", selector: "#status-box"},
		{name: "results", selector: "#results-list"},
	}
	anyCaptured := false
	anyFailed := false
	for _, target := range selectors {
		data, mediaType, err := s.backend.CaptureScreenshot(ctx, target.selector)
		if err != nil || len(data) == 0 {
			anyFailed = true
			continue
		}
		if err := s.stageScreenshot(prefix+"-"+target.name, data, mediaType); err != nil {
			anyFailed = true
			continue
		}
		anyCaptured = true
	}
	if anyFailed {
		data, mediaType, err := s.backend.CaptureScreenshot(ctx, "")
		if err == nil && len(data) > 0 {
			if err := s.stageScreenshot(prefix+"-viewport", data, mediaType); err == nil {
				anyCaptured = true
			} else {
				return err
			}
		}
	}
	if !s.guard.Eligible() {
		return newCaptureError("media_ineligible", nil)
	}
	if !anyCaptured {
		return newCaptureError("screenshot_failed", nil)
	}
	return nil
}

func (s *captureSession) stageScreenshot(prefix string, data []byte, mediaType string) error {
	extension := ""
	switch strings.ToLower(mediaType) {
	case "image/png":
		extension = ".png"
	case "image/jpeg", "image/jpg":
		extension = ".jpg"
	default:
		return newCaptureError("unsupported_media", nil)
	}
	name := sanitizeArtifactSegment(prefix) + extension
	if _, ok := allowedArtifactMediaType(name, artifactScreenshot); !ok {
		return newCaptureError("unsupported_media", nil)
	}
	return s.stageBytes(artifactScreenshot, name, mediaType, data, true)
}

func (s *captureSession) stageBytes(kind artifactKind, name, mediaType string, data []byte, media bool) error {
	if !generatedArtifactNameAllowed(name, kind) {
		return newCaptureError("unsupported_media", nil)
	}
	if _, ok := allowedArtifactMediaType(name, kind); !ok {
		return newCaptureError("unsupported_media", nil)
	}
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		return newCaptureError("checkpoint_dropped", nil)
	}
	size := int64(len(data))
	if media {
		if s.bytesReserved+size > s.limits.MaxBytes {
			s.recordCaptureErrorLocked("limit_exceeded")
			s.mu.Unlock()
			return newCaptureError("limit_exceeded", nil)
		}
		if !s.budget.reserve(size) {
			s.recordCaptureErrorLocked("budget_exceeded")
			s.mu.Unlock()
			return newCaptureError("budget_exceeded", nil)
		}
		s.bytesReserved += size
	}
	path := filepath.Join(s.stagingDir, name)
	s.mu.Unlock()

	writeErr := s.write(path, data, 0o600)
	s.mu.Lock()
	defer s.mu.Unlock()
	releaseReserved := func() {
		if !media {
			return
		}
		if s.budget != nil {
			s.budget.release(size)
		}
		s.bytesReserved -= size
		if s.bytesReserved < 0 {
			s.bytesReserved = 0
		}
	}
	if writeErr != nil {
		releaseReserved()
		s.recordCaptureErrorLocked("staging_failed")
		return newCaptureError("staging_failed", writeErr)
	}
	if s.aborted {
		releaseReserved()
		_ = os.Remove(path)
		return newCaptureError("checkpoint_dropped", nil)
	}
	reserved := int64(0)
	if media {
		reserved = size
	}
	descriptor := artifactDescriptor{
		Kind:      kind,
		Name:      name,
		MediaType: mediaType,
		Path:      path,
		Size:      size,
		Media:     media,
		Reserved:  reserved,
	}
	if media {
		s.hadMedia = true
		s.descriptors = replaceArtifactDescriptor(s.descriptors, descriptor, &s.bytesReserved, s.budget)
	} else {
		s.diagnostics = replaceArtifactDescriptor(s.diagnostics, descriptor, &s.bytesReserved, s.budget)
	}
	return nil
}

func replaceArtifactDescriptor(list []artifactDescriptor, descriptor artifactDescriptor, bytesReserved *int64, budget *suiteMediaBudget) []artifactDescriptor {
	for index, existing := range list {
		if existing.Name != descriptor.Name || existing.Kind != descriptor.Kind {
			continue
		}
		if existing.Media && existing.Reserved > 0 {
			budget.release(existing.Reserved)
			*bytesReserved -= existing.Reserved
			if *bytesReserved < 0 {
				*bytesReserved = 0
			}
		}
		list[index] = descriptor
		return list
	}
	return append(list, descriptor)
}

func (s *captureSession) enqueueDiagnosticJob(kind artifactKind, name, mediaType string, data []byte) error {
	jobKind := captureJobVerification
	if kind == artifactTranscript {
		jobKind = captureJobTranscript
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.jobsClosed || s.aborted {
		return nil
	}
	select {
	case s.jobs <- captureJob{
		kind:         jobKind,
		name:         name,
		artifactKind: kind,
		mediaType:    mediaType,
		data:         append([]byte(nil), data...),
	}:
	default:
		s.recordCaptureErrorLocked("diagnostics_failed")
	}
	return nil
}

func (s *captureSession) StageTranscript(lines []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	mode := s.options.Screenshots != captureOff || s.options.Video != captureOff
	s.mu.Unlock()
	if !mode {
		return nil
	}
	var builder strings.Builder
	for _, line := range lines {
		clean := sanitizeText(line, 300)
		if clean == "" || isSensitiveVisibleText(clean) {
			continue
		}
		builder.WriteString(clean)
		builder.WriteByte('\n')
	}
	if builder.Len() == 0 {
		return nil
	}
	return s.enqueueDiagnosticJob(artifactTranscript, "transcript.txt", "text/plain; charset=utf-8", []byte(builder.String()))
}

type sanitizedVerificationResult struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

func sanitizeRequestID(value string) string {
	if value == "" || len(value) > 80 {
		return ""
	}
	for _, r := range value {
		if (r >= '0' && r <= '9') || r == '.' {
			continue
		}
		return ""
	}
	return value
}

func (s *captureSession) StageVerificationResults(expected []challenges.Check, results []verifyResult, requestIDs ...string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	mode := s.options.Screenshots != captureOff || s.options.Video != captureOff
	s.mu.Unlock()
	if !mode {
		return nil
	}
	expectedByID := make(map[string]challenges.Check, len(expected))
	for _, check := range expected {
		expectedByID[check.ID] = check
	}
	sanitized := make([]sanitizedVerificationResult, 0, len(results))
	for _, result := range results {
		check, ok := expectedByID[result.ID]
		if !ok {
			continue
		}
		entry := sanitizedVerificationResult{
			ID:     sanitizeCheckIdentifier(check.ID),
			Type:   sanitizeCheckType(check.Type),
			Passed: result.Passed,
		}
		if !result.Passed && check.Type == "deployment_available" {
			if match := deploymentAvailableDetailExpr.FindStringSubmatch(result.Detail); len(match) == 3 {
				if threshold, err := parseBoundedInt(match[2], 0, 1000000, "threshold"); err == nil && int64(check.MinAvailable) == int64(threshold) {
					entry.Detail = fmt.Sprintf("available=%s expected=%s", match[1], match[2])
				}
			} else if result.Detail == fmt.Sprintf("Deployment/%s fehlt", check.Resource.Name) {
				entry.Detail = "missing_resource"
			}
		}
		sanitized = append(sanitized, entry)
	}
	payloadMap := map[string]any{"results": sanitized}
	sanitizedRequests := make([]string, 0, len(requestIDs))
	for _, requestID := range requestIDs {
		if clean := sanitizeRequestID(requestID); clean != "" {
			sanitizedRequests = append(sanitizedRequests, clean)
		}
	}
	if len(sanitizedRequests) > 0 {
		payloadMap["requestIds"] = sanitizedRequests
	}
	payload, err := json.MarshalIndent(payloadMap, "", "  ")
	if err != nil {
		s.recordCaptureError("diagnostics_failed")
		return newCaptureError("diagnostics_failed", err)
	}
	return s.enqueueDiagnosticJob(artifactVerification, "verification.json", "application/json", payload)
}

func waitChannelTimeout(channel <-chan struct{}, timeout time.Duration) bool {
	if timeout <= 0 {
		select {
		case <-channel:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-channel:
		return true
	case <-timer.C:
		return false
	}
}

func (s *captureSession) abortWork() {
	s.mu.Lock()
	s.aborted = true
	s.releaseFrameReservationsLocked()
	s.mu.Unlock()
	s.cancelWork()
}

func (s *captureSession) Stop(ctx context.Context, outcome captureOutcome) error {
	if s == nil {
		return nil
	}
	_ = ctx
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	started := s.started
	videoMode := s.options.Video
	screenshotsMode := s.options.Screenshots
	s.stopped = true
	screencastDone := s.screencastDone
	s.mu.Unlock()
	if !started {
		s.cancelWork()
		return nil
	}
	var errs []error
	if videoMode != captureOff {
		if screencastDone != nil && !waitChannelTimeout(screencastDone, s.operationTimeout) {
			s.abortWork()
			s.recordCaptureError("stop_timeout")
			errs = append(errs, newCaptureError("stop_timeout", nil))
		} else {
			stopCtx, cancel := context.WithTimeout(s.workCtx, s.operationTimeout)
			err := s.backend.StopScreencast(stopCtx)
			cancel()
			if err != nil {
				s.recordCaptureError("backend_stop_failed")
				errs = append(errs, newCaptureError("backend_stop_failed", err))
			}
		}
	}
	s.mu.Lock()
	if !s.queueClosed {
		close(s.queue)
		s.queueClosed = true
	}
	s.mu.Unlock()
	if !waitChannelTimeout(s.processorDone, s.stopTimeout) {
		s.abortWork()
		s.recordCaptureError("stop_timeout")
		errs = append(errs, newCaptureError("stop_timeout", nil))
	}

	s.mu.Lock()
	aborted := s.aborted
	s.mu.Unlock()
	if !aborted && !outcome.Passed && screenshotsMode != captureOff {
		_ = s.enqueueJob(captureJob{kind: captureJobFailureScreenshots, name: "failure"})
	}
	if !aborted && videoMode != captureOff {
		_ = s.enqueueJob(captureJob{kind: captureJobVideoArchive})
	}
	if !aborted {
		if err := s.StageTranscript(s.guard.TranscriptLines()); err != nil {
			errs = append(errs, err)
		}
	}
	s.mu.Lock()
	if !s.jobsClosed {
		close(s.jobs)
		s.jobsClosed = true
	}
	s.mu.Unlock()
	if !waitChannelTimeout(s.workerDone, s.stopTimeout) {
		s.abortWork()
		s.recordCaptureError("stop_timeout")
		errs = append(errs, newCaptureError("stop_timeout", nil))
	}
	s.guard.FinishPTY()
	s.mu.Lock()
	s.releaseFrameReservationsLocked()
	s.mu.Unlock()
	s.cancelWork()
	return errors.Join(errs...)
}

func (s *captureSession) releaseFrameReservationsLocked() {
	if s.frameBytes > 0 {
		if s.budget != nil {
			s.budget.release(s.frameBytes)
		}
		s.bytesReserved -= s.frameBytes
		if s.bytesReserved < 0 {
			s.bytesReserved = 0
		}
		s.frameBytes = 0
	}
	s.frames = nil
}

func (s *captureSession) releaseFrameReservations() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseFrameReservationsLocked()
}

func (s *captureSession) releaseAllReservationsLocked() {
	if s.bytesReserved > 0 {
		if s.budget != nil {
			s.budget.release(s.bytesReserved)
		}
		s.bytesReserved = 0
	}
	s.frameBytes = 0
	s.frames = nil
}

func (s *captureSession) buildVideoArchive() error {
	s.mu.Lock()
	frames := make([][]byte, len(s.frames))
	for index := range s.frames {
		frames[index] = append([]byte(nil), s.frames[index]...)
	}
	eligible := s.guard.Eligible()
	s.mu.Unlock()
	if len(frames) == 0 {
		s.releaseFrameReservations()
		return nil
	}
	if !eligible {
		s.releaseStoredMedia()
		return nil
	}
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	for index, frame := range frames {
		header := &zip.FileHeader{Name: fmt.Sprintf("frame-%06d.jpg", index+1), Method: zip.Store}
		writer, err := archive.CreateHeader(header)
		if err != nil {
			_ = archive.Close()
			s.releaseFrameReservations()
			s.recordCaptureError("frame_archive_failed")
			return newCaptureError("frame_archive_failed", err)
		}
		if _, err := writer.Write(frame); err != nil {
			_ = archive.Close()
			s.releaseFrameReservations()
			s.recordCaptureError("frame_archive_failed")
			return newCaptureError("frame_archive_failed", err)
		}
	}
	manifest, _ := json.Marshal(map[string]any{
		"frames":    len(frames),
		"maxWidth":  s.limits.MaxWidth,
		"maxHeight": s.limits.MaxHeight,
		"maxFPS":    s.limits.MaxFPS,
	})
	writer, err := archive.Create("manifest.json")
	if err != nil {
		_ = archive.Close()
		s.releaseFrameReservations()
		s.recordCaptureError("frame_archive_failed")
		return newCaptureError("frame_archive_failed", err)
	}
	_, _ = writer.Write(manifest)
	if err := archive.Close(); err != nil {
		s.releaseFrameReservations()
		s.recordCaptureError("frame_archive_failed")
		return newCaptureError("frame_archive_failed", err)
	}
	if int64(buffer.Len()) > s.limits.MaxBytes {
		s.recordCaptureError("limit_exceeded")
		s.releaseStoredMedia()
		return newCaptureError("limit_exceeded", nil)
	}
	s.releaseFrameReservations()
	return s.stageBytes(artifactVideoArchive, "video-frames.zip", "application/zip", buffer.Bytes(), true)
}

func (s *captureSession) releaseStoredMedia() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseAllReservationsLocked()
	// Drop staged media descriptors; keep diagnostics.
	kept := s.descriptors[:0]
	for _, descriptor := range s.descriptors {
		if !descriptor.Media {
			kept = append(kept, descriptor)
		}
	}
	s.descriptors = kept
}

func (s *captureSession) releaseReservation(reserved int64) {
	if reserved <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.budget != nil {
		s.budget.release(reserved)
	}
	s.bytesReserved -= reserved
	if s.bytesReserved < 0 {
		s.bytesReserved = 0
	}
}

func (s *captureSession) releaseDescriptors(list []artifactDescriptor) {
	for _, descriptor := range list {
		s.releaseReservation(descriptor.Reserved)
	}
}

func (s *captureSession) Publish(outcome captureOutcome) capturePublishResult {
	result := capturePublishResult{}
	if s == nil {
		return result
	}
	s.guard.FinishPTY()
	s.mu.Lock()
	if !s.stopped {
		s.recordCaptureErrorLocked("not_stopped")
		s.mu.Unlock()
		result.Errors = append(result.Errors, "capture_not_stopped")
		return result
	}
	if s.published {
		s.mu.Unlock()
		return result
	}
	s.published = true
	s.releaseFrameReservationsLocked()
	screenshotsMode := s.options.Screenshots
	videoMode := s.options.Video
	stagingDir := s.stagingDir
	artifactDir := s.artifactDir
	descriptors := append([]artifactDescriptor(nil), s.descriptors...)
	diagnostics := append([]artifactDescriptor(nil), s.diagnostics...)
	hadMedia := s.hadMedia
	mediaEligible := s.guard.Eligible()
	s.mu.Unlock()

	for _, descriptor := range descriptors {
		result.AllowedNames = append(result.AllowedNames, descriptor.Name)
	}
	for _, descriptor := range diagnostics {
		result.AllowedNames = append(result.AllowedNames, descriptor.Name)
	}

	if screenshotsMode == captureOff && videoMode == captureOff {
		s.releaseAll()
		_ = os.RemoveAll(stagingDir)
		return result
	}
	retainScreenshots := screenshotsMode == captureAlways || (screenshotsMode == captureOnFailure && !outcome.Passed)
	retainVideo := videoMode == captureAlways || (videoMode == captureOnFailure && !outcome.Passed)
	retainDiagnostics := retainScreenshots || retainVideo
	if !mediaEligible {
		s.releaseDescriptors(descriptors)
		if len(descriptors) > 0 || hadMedia {
			s.recordCaptureError("media_ineligible")
			result.Errors = append(result.Errors, "capture_media_ineligible")
		}
		descriptors = nil
	} else {
		kept := make([]artifactDescriptor, 0, len(descriptors))
		for _, descriptor := range descriptors {
			retain := false
			switch descriptor.Kind {
			case artifactScreenshot:
				retain = retainScreenshots
			case artifactVideoArchive:
				retain = retainVideo
			default:
				retain = retainScreenshots || retainVideo
			}
			if retain {
				kept = append(kept, descriptor)
			} else {
				s.releaseReservation(descriptor.Reserved)
			}
		}
		descriptors = kept
	}
	if !retainDiagnostics {
		diagnostics = nil
	}
	publishList := make([]artifactDescriptor, 0, len(descriptors)+len(diagnostics))
	publishList = append(publishList, descriptors...)
	publishList = append(publishList, diagnostics...)
	if len(publishList) == 0 {
		_ = os.RemoveAll(stagingDir)
		return result
	}
	if artifactDir == "" {
		s.recordCaptureError("publish_failed")
		result.Errors = append(result.Errors, "capture_publish_failed")
		s.releaseDescriptors(publishList)
		_ = os.RemoveAll(stagingDir)
		return result
	}
	if info, err := os.Lstat(artifactDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		s.recordCaptureError("publish_failed")
		result.Errors = append(result.Errors, "capture_publish_failed")
		s.releaseDescriptors(publishList)
		_ = os.RemoveAll(stagingDir)
		return result
	}
	for _, descriptor := range publishList {
		fail := func() {
			s.recordCaptureError("publish_failed")
			result.Errors = append(result.Errors, "capture_publish_failed")
			s.releaseReservation(descriptor.Reserved)
		}
		if !generatedArtifactNameAllowed(descriptor.Name, descriptor.Kind) {
			fail()
			continue
		}
		mediaType, ok := allowedArtifactMediaType(descriptor.Name, descriptor.Kind)
		if !ok || mediaType != descriptor.MediaType {
			fail()
			continue
		}
		info, err := os.Lstat(descriptor.Path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() != descriptor.Size {
			fail()
			continue
		}
		content, err := os.ReadFile(descriptor.Path)
		if err != nil {
			fail()
			continue
		}
		target, err := publishFileExclusive(artifactDir, descriptor.Name, content)
		if err != nil {
			fail()
			continue
		}
		result.Artifacts = append(result.Artifacts, target)
	}
	s.mu.Lock()
	if len(result.Errors) > 0 {
		s.captureErrors = append(s.captureErrors, result.Errors...)
	}
	s.mu.Unlock()
	_ = os.RemoveAll(stagingDir)
	return result
}

func (s *captureSession) releaseAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseAllReservationsLocked()
	s.descriptors = nil
	s.diagnostics = nil
}

func (s *captureSession) recordCaptureError(code string) {
	s.mu.Lock()
	s.recordCaptureErrorLocked(code)
	s.mu.Unlock()
}

func (s *captureSession) recordCaptureErrorLocked(code string) {
	if !safeCaptureCode(code) || len(s.captureErrors) >= 8 {
		return
	}
	issue := "capture_" + code
	for _, existing := range s.captureErrors {
		if existing == issue {
			return
		}
	}
	s.captureErrors = append(s.captureErrors, issue)
}

func (s *captureSession) CaptureErrors() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.captureErrors...)
}

type captureStats struct {
	Received      int
	StoredFrames  int
	DroppedFrames int
	ReservedBytes int64
	StagingDir    string
}

func (s *captureSession) Stats() captureStats {
	if s == nil {
		return captureStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return captureStats{
		Received:      s.received,
		StoredFrames:  s.storedFrames,
		DroppedFrames: s.droppedFrames,
		ReservedBytes: s.bytesReserved,
		StagingDir:    s.stagingDir,
	}
}

func (s *captureSession) StagingDir() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stagingDir
}
