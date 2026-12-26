package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type verifyResult struct {
	ID      string
	Type    string
	Message string
	Passed  bool
	Detail  string
}

type verifyResponse struct {
	OK      bool
	Solved  bool
	Results []verifyResult
}

func decodeChannelVerifyResponse(response channelVerifyResponse, expected []challenges.Check) (verifyResponse, error) {
	if response.StatusCode != http.StatusOK {
		return verifyResponse{}, fmt.Errorf("verify response returned HTTP status %d", response.StatusCode)
	}
	return decodeVerifyResponse(response.Body, expected)
}

func decodeVerifyResponse(body []byte, expected []challenges.Check) (verifyResponse, error) {
	if len(expected) == 0 {
		return verifyResponse{}, errors.New("expected challenge checks are empty")
	}
	expectedByID := make(map[string]challenges.Check, len(expected))
	for _, check := range expected {
		if check.ID == "" || check.Type == "" {
			return verifyResponse{}, errors.New("expected challenge check is incomplete")
		}
		if _, duplicate := expectedByID[check.ID]; duplicate {
			return verifyResponse{}, fmt.Errorf("expected challenge check %q is duplicated", check.ID)
		}
		expectedByID[check.ID] = check
	}

	topFields, err := decodeStrictJSONObject(body, map[string]struct{}{
		"ok": {}, "solved": {}, "results": {},
	})
	if err != nil {
		return verifyResponse{}, errors.New("verify response is not valid JSON")
	}
	okValue, err := decodeRequiredBool(topFields["ok"], "ok")
	if err != nil {
		return verifyResponse{}, err
	}
	if !okValue {
		return verifyResponse{}, errors.New("verify response ok is false")
	}
	solved, err := decodeRequiredBool(topFields["solved"], "solved")
	if err != nil {
		return verifyResponse{}, err
	}
	resultsRaw := topFields["results"]
	if len(resultsRaw) == 0 || isJSONNull(resultsRaw) {
		return verifyResponse{}, errors.New("verify response results is missing")
	}
	var rawResults []json.RawMessage
	if err := json.Unmarshal(resultsRaw, &rawResults); err != nil {
		return verifyResponse{}, errors.New("verify response results must be an array")
	}

	results := make([]verifyResult, 0, len(rawResults))
	seen := make(map[string]struct{}, len(rawResults))
	allPassed := len(rawResults) > 0
	for index, raw := range rawResults {
		fields, err := decodeStrictJSONObject(raw, map[string]struct{}{
			"id": {}, "type": {}, "message": {}, "passed": {}, "detail": {},
		})
		if err != nil {
			return verifyResponse{}, fmt.Errorf("verify response result %d is invalid", index)
		}
		id, err := decodeRequiredNonEmptyString(fields["id"], fmt.Sprintf("results[%d].id", index))
		if err != nil {
			return verifyResponse{}, err
		}
		checkType, err := decodeRequiredNonEmptyString(fields["type"], fmt.Sprintf("results[%d].type", index))
		if err != nil {
			return verifyResponse{}, err
		}
		message, err := decodeRequiredNonEmptyString(fields["message"], fmt.Sprintf("results[%d].message", index))
		if err != nil {
			return verifyResponse{}, err
		}
		passed, err := decodeRequiredBool(fields["passed"], fmt.Sprintf("results[%d].passed", index))
		if err != nil {
			return verifyResponse{}, err
		}
		detail := ""
		if rawDetail, ok := fields["detail"]; ok {
			detail, err = decodeOptionalString(rawDetail, fmt.Sprintf("results[%d].detail", index))
			if err != nil {
				return verifyResponse{}, err
			}
		}
		if _, duplicate := seen[id]; duplicate {
			return verifyResponse{}, fmt.Errorf("verify response has duplicate check id %q", id)
		}
		seen[id] = struct{}{}
		expectedCheck, known := expectedByID[id]
		if !known {
			return verifyResponse{}, fmt.Errorf("verify response has unexpected check id %q", id)
		}
		if expectedCheck.Type != checkType {
			return verifyResponse{}, fmt.Errorf("verify response check %q has type %q, expected %q", id, checkType, expectedCheck.Type)
		}
		if !passed {
			allPassed = false
		}
		results = append(results, verifyResult{
			ID:      id,
			Type:    checkType,
			Message: message,
			Passed:  passed,
			Detail:  detail,
		})
	}
	if len(seen) != len(expectedByID) {
		for id := range expectedByID {
			if _, ok := seen[id]; !ok {
				return verifyResponse{}, fmt.Errorf("verify response is missing check id %q", id)
			}
		}
		return verifyResponse{}, errors.New("verify response check count mismatch")
	}
	if solved != allPassed {
		return verifyResponse{}, errors.New("verify response solved state disagrees with check pass states")
	}
	return verifyResponse{OK: okValue, Solved: solved, Results: results}, nil
}

func decodeStrictJSONObject(data []byte, allowed map[string]struct{}) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for decoder.More() {
		keyStart := decoder.InputOffset()
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		keyEnd := decoder.InputOffset()
		key, ok := keyToken.(string)
		if !ok {
			return nil, errors.New("JSON object key must be a string")
		}
		canonicalKey, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		rawKey := bytes.TrimLeft(data[keyStart:keyEnd], " \t\r\n,:")
		if !bytes.Equal(rawKey, canonicalKey) {
			return nil, errors.New("noncanonical JSON member representation")
		}
		if _, ok := allowed[key]; !ok {
			return nil, errors.New("unsupported JSON member")
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, errors.New("duplicate JSON member")
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, err
		}
		fields[key] = raw
	}
	token, err = decoder.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := token.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("expected JSON object end")
	}
	if err := ensureDecoderEOF(decoder); err != nil {
		return nil, err
	}
	return fields, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

func decodeRequiredBool(raw json.RawMessage, field string) (bool, error) {
	if len(raw) == 0 {
		return false, fmt.Errorf("verify response field %s is missing", field)
	}
	trimmed := string(bytes.TrimSpace(raw))
	if trimmed != "true" && trimmed != "false" {
		return false, fmt.Errorf("verify response field %s has the wrong type", field)
	}
	return trimmed == "true", nil
}

func decodeRequiredNonEmptyString(raw json.RawMessage, field string) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("verify response field %s is missing", field)
	}
	value, err := decodeOptionalString(raw, field)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("verify response field %s is empty", field)
	}
	return value, nil
}

func decodeOptionalString(raw json.RawMessage, field string) (string, error) {
	if isJSONNull(raw) {
		return "", fmt.Errorf("verify response field %s has the wrong type", field)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("verify response field %s has the wrong type", field)
	}
	return value, nil
}

func validateBaseline(resp verifyResponse, baselineIDs []string, hasTable bool) error {
	if resp.Solved {
		return errors.New("baseline expected an unsolved challenge")
	}
	byID := make(map[string]verifyResult, len(resp.Results))
	for _, result := range resp.Results {
		byID[result.ID] = result
	}
	if !hasTable {
		return nil
	}
	listed := make(map[string]struct{}, len(baselineIDs))
	for _, id := range baselineIDs {
		if id == "" {
			return errors.New("baseline table contains an empty check id")
		}
		if _, duplicate := listed[id]; duplicate {
			return fmt.Errorf("baseline table lists check id %q more than once", id)
		}
		if _, ok := byID[id]; !ok {
			return fmt.Errorf("baseline table references unknown check id %q", id)
		}
		listed[id] = struct{}{}
		if !byID[id].Passed {
			return fmt.Errorf("baseline check %q did not pass", id)
		}
	}
	for _, result := range resp.Results {
		if _, ok := listed[result.ID]; ok {
			continue
		}
		if result.Passed {
			return fmt.Errorf("baseline check %q unexpectedly passed", result.ID)
		}
	}
	return nil
}

type pendingPredicate func(check challenges.Check, result verifyResult) bool

type pendingPredicates map[string]pendingPredicate

var deploymentAvailableDetailExpr = regexp.MustCompile(`^verfuegbare Replikate: ([0-9]+), erwartet mindestens ([0-9]+)$`)

func productionPendingPredicates() pendingPredicates {
	return pendingPredicates{
		"deployment_available": deploymentAvailablePending,
	}
}

func deploymentAvailablePending(check challenges.Check, result verifyResult) bool {
	if check.Type != "deployment_available" || result.Type != "deployment_available" || result.Passed {
		return false
	}
	if check.MinAvailable <= 0 {
		return false
	}
	match := deploymentAvailableDetailExpr.FindStringSubmatch(result.Detail)
	if len(match) != 3 {
		return false
	}
	available, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return false
	}
	threshold, err := strconv.ParseInt(match[2], 10, 64)
	if err != nil {
		return false
	}
	if threshold != int64(check.MinAvailable) {
		return false
	}
	return available < threshold
}

type verificationClock interface {
	Now() time.Time
	Sleep(ctx context.Context, duration time.Duration) error
}

type realVerificationClock struct{}

func (realVerificationClock) Now() time.Time {
	return time.Now()
}

func (realVerificationClock) Sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type workloadDiagnostic struct {
	APIVersion         string `json:"apiVersion"`
	Kind               string `json:"kind"`
	Name               string `json:"name"`
	Namespace          string `json:"namespace"`
	Exists             bool   `json:"exists"`
	Replicas           *int64 `json:"replicas,omitempty"`
	ReadyReplicas      *int64 `json:"readyReplicas,omitempty"`
	AvailableReplicas  *int64 `json:"availableReplicas,omitempty"`
	UpdatedReplicas    *int64 `json:"updatedReplicas,omitempty"`
	ObservedGeneration *int64 `json:"observedGeneration,omitempty"`
	Problem            string `json:"problem,omitempty"`
}

type verificationPolicy struct {
	Expected    []challenges.Check
	Predicates  pendingPredicates
	Interval    time.Duration
	Timeout     time.Duration
	Clock       verificationClock
	Verify      func(context.Context) (channelVerifyResponse, error)
	Diagnostics func(context.Context) []workloadDiagnostic
}

type verificationFailureError struct {
	Check  challenges.Check
	Result verifyResult
}

func verificationFailureReason(check challenges.Check, result verifyResult) string {
	if check.Type == "deployment_available" {
		if result.Detail == fmt.Sprintf("Deployment/%s fehlt", check.Resource.Name) {
			return "reason=missing_resource"
		}
		if match := deploymentAvailableDetailExpr.FindStringSubmatch(result.Detail); len(match) == 3 {
			if threshold, err := strconv.ParseInt(match[2], 10, 64); err == nil && threshold == int64(check.MinAvailable) {
				return fmt.Sprintf("reason=insufficient_replicas available=%s expected=%s", match[1], match[2])
			}
		}
	}
	return "reason=check_failed"
}

func (e *verificationFailureError) Error() string {
	if e == nil {
		return "verification failed"
	}
	checkID := sanitizeCheckIdentifier(e.Check.ID)
	return fmt.Sprintf("verification check %q failed (%s)", checkID, verificationFailureReason(e.Check, e.Result))
}

type verificationTimeoutError struct {
	Attempts    int
	Timeout     time.Duration
	Pending     []verifyResult
	Expected    []challenges.Check
	Diagnostics []workloadDiagnostic
}

func (e *verificationTimeoutError) Error() string {
	if e == nil {
		return "verification timed out"
	}
	expectedByID := make(map[string]challenges.Check, len(e.Expected))
	for _, check := range e.Expected {
		expectedByID[check.ID] = check
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "verification timed out after %s (%d attempts)", e.Timeout, e.Attempts)
	if len(e.Pending) > 0 {
		builder.WriteString("; pending checks:")
		for index, result := range e.Pending {
			if index >= 8 {
				break
			}
			builder.WriteString(" ")
			builder.WriteString(safePendingSummary(result, expectedByID))
		}
	}
	if len(e.Diagnostics) > 0 {
		builder.WriteString("; workload diagnostics:")
		for index, diagnostic := range e.Diagnostics {
			if index >= 10 {
				break
			}
			builder.WriteString(" ")
			builder.WriteString(formatWorkloadDiagnostic(diagnostic))
		}
	}
	return sanitizeText(builder.String(), 2048)
}

func sanitizeCheckIdentifier(value string) string {
	if value == "" || len(value) > 80 {
		return "check"
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return "check"
	}
	return value
}

func sanitizeCheckType(value string) string {
	if value == "" || len(value) > 80 {
		return "check"
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return "check"
	}
	return value
}

func safePendingSummary(result verifyResult, expected map[string]challenges.Check) string {
	check, ok := expected[result.ID]
	if !ok {
		return "check=redacted reason=unknown_check"
	}
	label := fmt.Sprintf("%s(%s)", sanitizeCheckIdentifier(check.ID), sanitizeCheckType(check.Type))
	if check.Type == "deployment_available" {
		if result.Detail == fmt.Sprintf("Deployment/%s fehlt", check.Resource.Name) {
			return label + " reason=missing_resource"
		}
		if match := deploymentAvailableDetailExpr.FindStringSubmatch(result.Detail); len(match) == 3 {
			if threshold, err := strconv.ParseInt(match[2], 10, 64); err == nil && threshold == int64(check.MinAvailable) {
				return fmt.Sprintf("%s available=%s expected=%s", label, match[1], match[2])
			}
		}
		return label + " reason=unavailable_detail_omitted"
	}
	return label + " reason=pending"
}

func safeVerificationFailureIssue(err error) string {
	var failure *verificationFailureError
	if errors.As(err, &failure) {
		return "verification_failed check=" + sanitizeCheckIdentifier(failure.Check.ID) + " " + verificationFailureReason(failure.Check, failure.Result)
	}
	return "verification_failed"
}

func safeVerificationTimeoutIssue(timeout *verificationTimeoutError) string {
	if timeout == nil {
		return "verification_timeout"
	}
	expectedByID := make(map[string]challenges.Check, len(timeout.Expected))
	for _, check := range timeout.Expected {
		expectedByID[check.ID] = check
	}
	parts := []string{fmt.Sprintf("verification_timeout attempts=%d", timeout.Attempts)}
	for index, result := range timeout.Pending {
		if index >= 4 {
			break
		}
		parts = append(parts, safePendingSummary(result, expectedByID))
	}
	return sanitizeText(strings.Join(parts, " "), 512)
}

func safeIdentifier(value string) string {
	if value == "" || len(value) > 80 {
		return "redacted"
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '/' {
			continue
		}
		return "redacted"
	}
	return value
}

func formatWorkloadDiagnostic(diagnostic workloadDiagnostic) string {
	kind := "resource"
	switch diagnostic.Kind {
	case "Deployment", "Service":
		kind = diagnostic.Kind
	}
	var parts []string
	parts = append(parts, kind+"/"+safeIdentifier(diagnostic.Name))
	parts = append(parts, "namespace="+safeIdentifier(diagnostic.Namespace))
	parts = append(parts, fmt.Sprintf("exists=%t", diagnostic.Exists))
	if diagnostic.Replicas != nil {
		parts = append(parts, "replicas="+strconv.FormatInt(*diagnostic.Replicas, 10))
	}
	if diagnostic.ReadyReplicas != nil {
		parts = append(parts, "ready="+strconv.FormatInt(*diagnostic.ReadyReplicas, 10))
	}
	if diagnostic.AvailableReplicas != nil {
		parts = append(parts, "available="+strconv.FormatInt(*diagnostic.AvailableReplicas, 10))
	}
	if diagnostic.ObservedGeneration != nil {
		parts = append(parts, "observedGeneration="+strconv.FormatInt(*diagnostic.ObservedGeneration, 10))
	}
	if diagnostic.Problem != "" {
		parts = append(parts, "problem="+sanitizeProblemText(diagnostic.Problem))
	}
	return strings.Join(parts, " ")
}

func sanitizeProblemText(value string) string {
	switch value {
	case "not-found", "lookup-failed":
		return value
	default:
		return "error"
	}
}

func sanitizeWorkloadDiagnostics(diagnostics []workloadDiagnostic) []workloadDiagnostic {
	sanitized := make([]workloadDiagnostic, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		if len(sanitized) >= 10 {
			break
		}
		entry := workloadDiagnostic{
			Kind:      diagnostic.Kind,
			Name:      safeIdentifier(diagnostic.Name),
			Namespace: safeIdentifier(diagnostic.Namespace),
			Exists:    diagnostic.Exists,
		}
		switch diagnostic.Kind {
		case "Deployment":
			if diagnostic.APIVersion != "apps/v1" {
				continue
			}
			entry.APIVersion = "apps/v1"
		case "Service":
			if diagnostic.APIVersion != "v1" {
				continue
			}
			entry.APIVersion = "v1"
		default:
			continue
		}
		entry.Replicas = boundedDiagnosticInt(diagnostic.Replicas)
		entry.ReadyReplicas = boundedDiagnosticInt(diagnostic.ReadyReplicas)
		entry.AvailableReplicas = boundedDiagnosticInt(diagnostic.AvailableReplicas)
		entry.UpdatedReplicas = boundedDiagnosticInt(diagnostic.UpdatedReplicas)
		entry.ObservedGeneration = boundedDiagnosticInt(diagnostic.ObservedGeneration)
		if diagnostic.Problem != "" {
			entry.Problem = sanitizeProblemText(diagnostic.Problem)
		}
		sanitized = append(sanitized, entry)
	}
	return sanitized
}

func boundedDiagnosticInt(value *int64) *int64 {
	if value == nil {
		return nil
	}
	bounded := *value
	if bounded < 0 {
		bounded = 0
	}
	if bounded > 1000000 {
		bounded = 1000000
	}
	return &bounded
}

func sanitizeText(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	var builder strings.Builder
	for _, r := range value {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			builder.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			builder.WriteByte(' ')
		default:
			builder.WriteRune(r)
		}
		if builder.Len() >= limit {
			break
		}
	}
	result := strings.TrimSpace(builder.String())
	if len(result) > limit {
		result = result[:limit]
	}
	return result
}

func verifyEventually(ctx context.Context, policy verificationPolicy) (verifyResponse, error) {
	if len(policy.Expected) == 0 {
		return verifyResponse{}, errors.New("verification expects challenge checks")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if policy.Verify == nil {
		return verifyResponse{}, errors.New("verification transport is required")
	}
	if policy.Interval <= 0 {
		policy.Interval = 2 * time.Second
	}
	if policy.Timeout <= 0 {
		policy.Timeout = 2 * time.Minute
	}
	if policy.Clock == nil {
		policy.Clock = realVerificationClock{}
	}
	if policy.Predicates == nil {
		policy.Predicates = productionPendingPredicates()
	}
	expectedByID := make(map[string]challenges.Check, len(policy.Expected))
	for _, check := range policy.Expected {
		expectedByID[check.ID] = check
	}
	virtualDeadline := policy.Clock.Now().Add(policy.Timeout)
	wallDeadline := time.Now().Add(policy.Timeout)
	verifyCtx, cancelVerify := context.WithDeadline(ctx, wallDeadline)
	defer cancelVerify()

	attempts := 0
	var lastPending []verifyResult
	timedOut := func() bool {
		if ctx.Err() != nil {
			return false
		}
		if verifyCtx.Err() == context.DeadlineExceeded || !time.Now().Before(wallDeadline) {
			return true
		}
		return !policy.Clock.Now().Before(virtualDeadline)
	}

	for {
		if ctx.Err() != nil {
			return verifyResponse{}, fmt.Errorf("verification canceled: %w", ctx.Err())
		}
		if timedOut() {
			return verifyResponse{}, timeoutError(policy, attempts, lastPending)
		}
		attempts++
		attemptCtx, cancelAttempt := context.WithCancel(verifyCtx)
		response, err := policy.Verify(attemptCtx)
		cancelAttempt()
		if ctx.Err() != nil {
			return verifyResponse{}, fmt.Errorf("verification canceled: %w", ctx.Err())
		}
		if timedOut() {
			return verifyResponse{}, timeoutError(policy, attempts, lastPending)
		}
		if err != nil {
			return verifyResponse{}, errors.New("verification request failed")
		}
		decoded, err := decodeChannelVerifyResponse(response, policy.Expected)
		if err != nil {
			return verifyResponse{}, fmt.Errorf("invalid verification response: %w", err)
		}
		if decoded.Solved {
			return decoded, nil
		}

		lastPending = lastPending[:0]
		allPending := true
		for _, result := range decoded.Results {
			if result.Passed {
				continue
			}
			lastPending = append(lastPending, result)
			check, ok := expectedByID[result.ID]
			if !ok {
				allPending = false
				break
			}
			predicate := policy.Predicates[check.Type]
			if predicate == nil || !predicate(check, result) {
				allPending = false
				break
			}
		}
		if !allPending {
			var failingCheck challenges.Check
			var failing verifyResult
			for _, result := range decoded.Results {
				if result.Passed {
					continue
				}
				check := expectedByID[result.ID]
				predicate := policy.Predicates[check.Type]
				if predicate == nil || !predicate(check, result) {
					failingCheck = check
					failing = result
					break
				}
			}
			if failing.ID == "" && len(lastPending) > 0 {
				failing = lastPending[0]
				failingCheck = expectedByID[failing.ID]
			}
			return decoded, &verificationFailureError{Check: failingCheck, Result: failing}
		}

		if timedOut() {
			return decoded, timeoutError(policy, attempts, lastPending)
		}
		now := policy.Clock.Now()
		wait := policy.Interval
		if remaining := virtualDeadline.Sub(now); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			return decoded, timeoutError(policy, attempts, lastPending)
		}
		if err := policy.Clock.Sleep(verifyCtx, wait); err != nil {
			if ctx.Err() != nil {
				return decoded, fmt.Errorf("verification canceled: %w", ctx.Err())
			}
			if verifyCtx.Err() == context.DeadlineExceeded || !time.Now().Before(wallDeadline) {
				return decoded, timeoutError(policy, attempts, lastPending)
			}
			return decoded, errors.New("verification wait failed")
		}
		if timedOut() {
			return decoded, timeoutError(policy, attempts, lastPending)
		}
	}
}

func timeoutError(policy verificationPolicy, attempts int, pending []verifyResult) error {
	timeoutErr := &verificationTimeoutError{
		Attempts: attempts,
		Timeout:  policy.Timeout,
		Pending:  append([]verifyResult(nil), pending...),
		Expected: append([]challenges.Check(nil), policy.Expected...),
	}
	if policy.Diagnostics != nil {
		diagnostics := policy.Diagnostics(context.Background())
		if len(diagnostics) > 20 {
			diagnostics = diagnostics[:20]
		}
		timeoutErr.Diagnostics = append([]workloadDiagnostic(nil), diagnostics...)
	}
	return timeoutErr
}

func collectWorkloadDiagnostics(ctx context.Context, client dynamic.Interface, namespace string, checks []challenges.Check) []workloadDiagnostic {
	if client == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type resourceKey struct {
		gvr        schema.GroupVersionResource
		ns         string
		name       string
		kind       string
		apiVersion string
	}
	seen := make(map[string]struct{})
	resources := make([]resourceKey, 0, 4)
	for _, check := range checks {
		ref := check.Resource
		if ref.Name == "" || ref.Namespace == "" {
			continue
		}
		var gvr schema.GroupVersionResource
		switch {
		case ref.APIVersion == "apps/v1" && ref.Kind == "Deployment":
			gvr = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
		case ref.APIVersion == "v1" && ref.Kind == "Service":
			gvr = schema.GroupVersionResource{Version: "v1", Resource: "services"}
		default:
			continue
		}
		key := ref.APIVersion + "|" + ref.Kind + "|" + ref.Namespace + "|" + ref.Name
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		resources = append(resources, resourceKey{
			gvr: gvr, ns: ref.Namespace, name: ref.Name, kind: ref.Kind, apiVersion: ref.APIVersion,
		})
		if len(resources) >= 20 {
			break
		}
	}
	diagnostics := make([]workloadDiagnostic, 0, len(resources))
	for _, resource := range resources {
		diagnostic := workloadDiagnostic{
			APIVersion: resource.apiVersion,
			Kind:       resource.kind,
			Name:       sanitizeText(resource.name, 128),
			Namespace:  sanitizeText(resource.ns, 128),
		}
		object, err := client.Resource(resource.gvr).Namespace(resource.ns).Get(ctx, resource.name, metav1.GetOptions{})
		if err != nil {
			if isNotFoundAPIError(err) {
				diagnostic.Problem = "not-found"
			} else {
				diagnostic.Problem = "lookup-failed"
			}
			diagnostics = append(diagnostics, diagnostic)
			continue
		}
		if object == nil {
			diagnostic.Problem = "lookup-failed"
			diagnostics = append(diagnostics, diagnostic)
			continue
		}
		diagnostic.Exists = true
		if value, ok := nestedInteger(object.Object, "spec", "replicas"); ok {
			diagnostic.Replicas = &value
		}
		if value, ok := nestedInteger(object.Object, "status", "replicas"); ok {
			if diagnostic.Replicas == nil {
				diagnostic.Replicas = &value
			}
		}
		if value, ok := nestedInteger(object.Object, "status", "readyReplicas"); ok {
			diagnostic.ReadyReplicas = &value
		}
		if value, ok := nestedInteger(object.Object, "status", "availableReplicas"); ok {
			diagnostic.AvailableReplicas = &value
		}
		if value, ok := nestedInteger(object.Object, "status", "updatedReplicas"); ok {
			diagnostic.UpdatedReplicas = &value
		}
		if value, ok := nestedInteger(object.Object, "status", "observedGeneration"); ok {
			diagnostic.ObservedGeneration = &value
		}
		diagnostics = append(diagnostics, diagnostic)
	}
	return diagnostics
}

func nestedInteger(object map[string]any, path ...string) (int64, bool) {
	var current any = object
	for _, part := range path {
		mapping, ok := current.(map[string]any)
		if !ok {
			return 0, false
		}
		current, ok = mapping[part]
		if !ok {
			return 0, false
		}
	}
	switch value := current.(type) {
	case int:
		return int64(value), true
	case int32:
		return int64(value), true
	case int64:
		return value, true
	case float64:
		return int64(value), true
	default:
		return 0, false
	}
}

func isNotFoundAPIError(err error) bool {
	if err == nil {
		return false
	}
	return apiErrorCategory(err) == "not_found"
}
