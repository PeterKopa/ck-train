package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func verifyTestChecks() []challenges.Check {
	return []challenges.Check{
		{ID: "namespace-exists", Type: "resource_exists", Message: "Namespace existiert."},
		{ID: "deployment-exists", Type: "resource_exists", Message: "Deployment existiert."},
		{ID: "deployment-available", Type: "deployment_available", Message: "Deployment verfuegbar.", MinAvailable: 3},
	}
}

func wireResult(id, checkType, message string, passed bool, detail string) map[string]any {
	result := map[string]any{
		"id":      id,
		"type":    checkType,
		"message": message,
		"passed":  passed,
	}
	if detail != "" {
		result["detail"] = detail
	}
	return result
}

func validUnsolvedWireResults() []map[string]any {
	return []map[string]any{
		wireResult("namespace-exists", "resource_exists", "Namespace existiert.", true, ""),
		wireResult("deployment-exists", "resource_exists", "Deployment existiert.", false, "Deployment/demo fehlt"),
		wireResult("deployment-available", "deployment_available", "Deployment verfuegbar.", false, "verfuegbare Replikate: 2, erwartet mindestens 3"),
	}
}

func validSolvedWireResults() []map[string]any {
	results := validUnsolvedWireResults()
	results[1]["passed"] = true
	delete(results[1], "detail")
	results[2]["passed"] = true
	delete(results[2], "detail")
	return results
}

func marshalVerifyResponse(value map[string]any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func TestDecodeVerifyResponseValid(t *testing.T) {
	expected := verifyTestChecks()
	body := marshalVerifyResponse(map[string]any{
		"ok":      true,
		"solved":  false,
		"results": validUnsolvedWireResults(),
	})
	decoded, err := decodeVerifyResponse(body, expected)
	if err != nil {
		t.Fatalf("decode unsolved: %v", err)
	}
	if decoded.Solved || len(decoded.Results) != 3 {
		t.Fatalf("decoded=%+v", decoded)
	}
	body = marshalVerifyResponse(map[string]any{
		"ok":      true,
		"solved":  true,
		"results": validSolvedWireResults(),
	})
	decoded, err = decodeVerifyResponse(body, expected)
	if err != nil {
		t.Fatalf("decode solved: %v", err)
	}
	if !decoded.Solved || !decoded.Results[1].Passed {
		t.Fatalf("decoded=%+v", decoded)
	}
}

func TestDecodeVerifyResponseRejectsUnsupportedShapes(t *testing.T) {
	expected := verifyTestChecks()
	mutateResponse := func(mutate func(map[string]any)) []byte {
		response := map[string]any{
			"ok":      true,
			"solved":  false,
			"results": validUnsolvedWireResults(),
		}
		mutate(response)
		return marshalVerifyResponse(response)
	}
	mutateResult := func(index int, mutate func(map[string]any)) []byte {
		return mutateResponse(func(response map[string]any) {
			results := response["results"].([]map[string]any)
			mutate(results[index])
		})
	}
	cases := []struct {
		name string
		body []byte
	}{
		{name: "invalid json", body: []byte(`{"ok":`)},
		{name: "null body", body: []byte(`null`)},
		{name: "array body", body: []byte(`[]`)},
		{name: "missing ok", body: mutateResponse(func(r map[string]any) { delete(r, "ok") })},
		{name: "missing solved", body: mutateResponse(func(r map[string]any) { delete(r, "solved") })},
		{name: "missing results", body: mutateResponse(func(r map[string]any) { delete(r, "results") })},
		{name: "unknown top level", body: mutateResponse(func(r map[string]any) { r["extra"] = true })},
		{name: "ok false", body: mutateResponse(func(r map[string]any) { r["ok"] = false })},
		{name: "ok wrong type", body: mutateResponse(func(r map[string]any) { r["ok"] = "true" })},
		{name: "solved null", body: mutateResponse(func(r map[string]any) { r["solved"] = nil })},
		{name: "solved wrong type", body: mutateResponse(func(r map[string]any) { r["solved"] = "false" })},
		{name: "results null", body: mutateResponse(func(r map[string]any) { r["results"] = nil })},
		{name: "results object", body: mutateResponse(func(r map[string]any) { r["results"] = map[string]any{} })},
		{name: "results empty", body: mutateResponse(func(r map[string]any) { r["results"] = []map[string]any{} })},
		{name: "missing id", body: mutateResult(0, func(r map[string]any) { delete(r, "id") })},
		{name: "empty id", body: mutateResult(0, func(r map[string]any) { r["id"] = "" })},
		{name: "missing type", body: mutateResult(0, func(r map[string]any) { delete(r, "type") })},
		{name: "missing message", body: mutateResult(0, func(r map[string]any) { delete(r, "message") })},
		{name: "empty message", body: mutateResult(0, func(r map[string]any) { r["message"] = " " })},
		{name: "missing passed", body: mutateResult(0, func(r map[string]any) { delete(r, "passed") })},
		{name: "passed wrong type", body: mutateResult(0, func(r map[string]any) { r["passed"] = "true" })},
		{name: "detail null", body: mutateResult(0, func(r map[string]any) { r["detail"] = nil })},
		{name: "detail wrong type", body: mutateResult(0, func(r map[string]any) { r["detail"] = 3 })},
		{name: "unknown result field", body: mutateResult(0, func(r map[string]any) { r["extra"] = true })},
		{name: "duplicate id", body: mutateResponse(func(r map[string]any) {
			results := r["results"].([]map[string]any)
			results[1] = wireResult("namespace-exists", "resource_exists", "dup", true, "")
		})},
		{name: "unexpected id", body: mutateResult(0, func(r map[string]any) { r["id"] = "something-else" })},
		{name: "missing expected id", body: mutateResponse(func(r map[string]any) {
			r["results"] = []map[string]any{
				wireResult("namespace-exists", "resource_exists", "Namespace existiert.", true, ""),
				wireResult("deployment-exists", "resource_exists", "Deployment existiert.", false, "fehlt"),
			}
		})},
		{name: "type mismatch", body: mutateResult(0, func(r map[string]any) { r["type"] = "service_port" })},
		{name: "solved true with failure", body: mutateResponse(func(r map[string]any) { r["solved"] = true })},
		{name: "solved false with all pass", body: mutateResponse(func(r map[string]any) {
			r["results"] = validSolvedWireResults()
			r["solved"] = false
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeVerifyResponse(tc.body, expected); err == nil {
				t.Fatalf("expected rejection for %s", tc.name)
			}
		})
	}
}

func TestValidateBaselineExactOutcome(t *testing.T) {
	expected := verifyTestChecks()
	body := marshalVerifyResponse(map[string]any{
		"ok":      true,
		"solved":  false,
		"results": validUnsolvedWireResults(),
	})
	decoded, err := decodeVerifyResponse(body, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBaseline(decoded, nil, false); err != nil {
		t.Fatalf("optional table: %v", err)
	}
	if err := validateBaseline(decoded, []string{"namespace-exists"}, true); err != nil {
		t.Fatalf("exact table: %v", err)
	}
	if err := validateBaseline(decoded, []string{"namespace-exists", "deployment-exists"}, true); err == nil {
		t.Fatal("expected listed failing check to fail")
	}
	if err := validateBaseline(decoded, []string{}, true); err == nil {
		t.Fatal("expected unexpected pass to fail")
	}
	if err := validateBaseline(decoded, []string{"unknown"}, true); err == nil {
		t.Fatal("expected unknown id error")
	}
	if err := validateBaseline(decoded, []string{"namespace-exists", "namespace-exists"}, true); err == nil {
		t.Fatal("expected duplicate id error")
	}
	solvedBody := marshalVerifyResponse(map[string]any{
		"ok":      true,
		"solved":  true,
		"results": validSolvedWireResults(),
	})
	solved, err := decodeVerifyResponse(solvedBody, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateBaseline(solved, nil, false); err == nil {
		t.Fatal("expected solved baseline rejection")
	}
}

func TestProductionPendingPredicatesAreExplicit(t *testing.T) {
	predicates := productionPendingPredicates()
	if len(predicates) != 1 {
		t.Fatalf("production predicates=%d want 1", len(predicates))
	}
	if _, ok := predicates["deployment_available"]; !ok {
		t.Fatal("deployment_available predicate missing")
	}
	if _, ok := predicates["synthetic_pending"]; ok {
		t.Fatal("production map must not include test-only synthetic predicate")
	}
	check := challenges.Check{ID: "deployment-available", Type: "deployment_available", MinAvailable: 3}
	failing := verifyResult{ID: check.ID, Type: check.Type, Passed: false}
	cases := []struct {
		name   string
		detail string
		want   bool
	}{
		{name: "insufficient replicas", detail: "verfuegbare Replikate: 2, erwartet mindestens 3", want: true},
		{name: "absent available replicas observation", detail: "verfuegbare Replikate: 0, erwartet mindestens 3", want: true},
		{name: "threshold reached", detail: "verfuegbare Replikate: 3, erwartet mindestens 3", want: false},
		{name: "different configured threshold", detail: "verfuegbare Replikate: 2, erwartet mindestens 2", want: false},
		{name: "missing deployment hard failure", detail: "Deployment/demo fehlt", want: false},
		{name: "trailing detail", detail: "verfuegbare Replikate: 2, erwartet mindestens 3 extra", want: false},
		{name: "empty detail", detail: "", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := failing
			result.Detail = tc.detail
			if got := deploymentAvailablePending(check, result); got != tc.want {
				t.Fatalf("pending=%v want %v detail=%q", got, tc.want, tc.detail)
			}
		})
	}
	if deploymentAvailablePending(challenges.Check{ID: "x", Type: "deployment_available", MinAvailable: 0}, failing) {
		t.Fatal("zero threshold must not be pending")
	}
	passed := failing
	passed.Passed = true
	passed.Detail = "verfuegbare Replikate: 2, erwartet mindestens 3"
	if deploymentAvailablePending(check, passed) {
		t.Fatal("passed result must not be pending")
	}
}

type fakeVerificationClock struct {
	mu      sync.Mutex
	now     time.Time
	sleeps  []time.Duration
	onSleep func(ctx context.Context, duration time.Duration) error
}

func newFakeVerificationClock() *fakeVerificationClock {
	return &fakeVerificationClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeVerificationClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeVerificationClock) Sleep(ctx context.Context, duration time.Duration) error {
	c.mu.Lock()
	c.sleeps = append(c.sleeps, duration)
	hook := c.onSleep
	c.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if hook != nil {
		if err := hook(ctx, duration); err != nil {
			return err
		}
	}
	c.mu.Lock()
	c.now = c.now.Add(duration)
	c.mu.Unlock()
	return nil
}

func (c *fakeVerificationClock) Sleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

func expectedVerifyChecksForPolicy() []challenges.Check {
	return []challenges.Check{
		{ID: "namespace-exists", Type: "resource_exists", Message: "Namespace existiert."},
		{ID: "deployment-available", Type: "deployment_available", Message: "Deployment verfuegbar.", MinAvailable: 3},
	}
}

func responseFor(checks []challenges.Check, solved bool, passed map[string]bool, details map[string]string) channelVerifyResponse {
	results := make([]map[string]any, 0, len(checks))
	for _, check := range checks {
		ok := passed[check.ID]
		detail := details[check.ID]
		results = append(results, wireResult(check.ID, check.Type, check.Message, ok, detail))
	}
	body := marshalVerifyResponse(map[string]any{"ok": true, "solved": solved, "results": results})
	return channelVerifyResponse{StatusCode: 200, Body: body}
}

func TestVerifyEventuallyRetriesPendingUntilSolved(t *testing.T) {
	checks := expectedVerifyChecksForPolicy()
	clock := newFakeVerificationClock()
	responses := []channelVerifyResponse{
		responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{"deployment-available": "verfuegbare Replikate: 0, erwartet mindestens 3"}),
		responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{"deployment-available": "verfuegbare Replikate: 2, erwartet mindestens 3"}),
		responseFor(checks, true, map[string]bool{"namespace-exists": true, "deployment-available": true}, nil),
	}
	index := 0
	diagnosticsCalled := 0
	result, err := verifyEventually(context.Background(), verificationPolicy{
		Expected:   checks,
		Predicates: productionPendingPredicates(),
		Interval:   2 * time.Second,
		Timeout:    2 * time.Minute,
		Clock:      clock,
		Verify: func(context.Context) (channelVerifyResponse, error) {
			response := responses[index]
			index++
			return response, nil
		},
		Diagnostics: func(context.Context) []workloadDiagnostic {
			diagnosticsCalled++
			return nil
		},
	})
	if err != nil {
		t.Fatalf("verifyEventually: %v", err)
	}
	if !result.Solved || index != 3 {
		t.Fatalf("result=%+v calls=%d", result, index)
	}
	if !reflect.DeepEqual(clock.Sleeps(), []time.Duration{2 * time.Second, 2 * time.Second}) {
		t.Fatalf("sleeps=%v", clock.Sleeps())
	}
	if diagnosticsCalled != 0 {
		t.Fatalf("diagnostics called on success: %d", diagnosticsCalled)
	}
}

func TestVerifyEventuallyTimeoutEmitsSanitizedDiagnostics(t *testing.T) {
	checks := expectedVerifyChecksForPolicy()
	clock := newFakeVerificationClock()
	diagnosticsCalled := 0
	_, err := verifyEventually(context.Background(), verificationPolicy{
		Expected:   checks,
		Predicates: productionPendingPredicates(),
		Interval:   2 * time.Second,
		Timeout:    6 * time.Second,
		Clock:      clock,
		Verify: func(context.Context) (channelVerifyResponse, error) {
			return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
				"deployment-available": "verfuegbare Replikate: 1, erwartet mindestens 3",
			}), nil
		},
		Diagnostics: func(context.Context) []workloadDiagnostic {
			diagnosticsCalled++
			replicas := int64(3)
			available := int64(1)
			return []workloadDiagnostic{{
				APIVersion:        "apps/v1",
				Kind:              "Deployment",
				Name:              "demo",
				Namespace:         "ck-train-e2e-test",
				Exists:            true,
				Replicas:          &replicas,
				AvailableReplicas: &available,
				Problem:           "SENTINEL_SHOULD_NOT_APPEAR",
			}}
		},
	})
	if err == nil {
		t.Fatal("expected timeout")
	}
	var timeoutErr *verificationTimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("expected verificationTimeoutError, got %T: %v", err, err)
	}
	if timeoutErr.Attempts != 3 || timeoutErr.Timeout != 6*time.Second {
		t.Fatalf("timeoutErr=%+v", timeoutErr)
	}
	if diagnosticsCalled != 1 {
		t.Fatalf("diagnostics called=%d", diagnosticsCalled)
	}
	// Problem strings are bounded constants in production; the error only shows
	// the sanitized bounded value, and no raw object content is included.
	message := err.Error()
	if !strings.Contains(message, "verification timed out") || !strings.Contains(message, "workload diagnostics") {
		t.Fatalf("timeout message=%q", message)
	}
	if !strings.Contains(message, "Deployment/demo namespace=ck-train-e2e-test exists=true") {
		t.Fatalf("structured diagnostic missing: %q", message)
	}
	if !strings.Contains(message, "available=1") {
		t.Fatalf("diagnostic values missing: %q", message)
	}
	if strings.Contains(message, "SENTINEL") {
		t.Fatalf("unsanitized diagnostic value leaked: %q", message)
	}
	if len(message) > 2048 {
		t.Fatalf("timeout message is not bounded: %d", len(message))
	}
}

func TestVerifyEventuallyFailsImmediatelyOnHardFailures(t *testing.T) {
	t.Run("mixed pending and hard failure", func(t *testing.T) {
		checks := []challenges.Check{
			{ID: "namespace-exists", Type: "resource_exists", Message: "Namespace existiert."},
			{ID: "deployment-available", Type: "deployment_available", Message: "Deployment verfuegbar.", MinAvailable: 3},
			{ID: "service-exists", Type: "resource_exists", Message: "Service existiert."},
		}
		clock := newFakeVerificationClock()
		calls := 0
		_, err := verifyEventually(context.Background(), verificationPolicy{
			Expected:   checks,
			Predicates: productionPendingPredicates(),
			Interval:   2 * time.Second,
			Timeout:    2 * time.Minute,
			Clock:      clock,
			Verify: func(context.Context) (channelVerifyResponse, error) {
				calls++
				return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
					"deployment-available": "verfuegbare Replikate: 1, erwartet mindestens 3",
					"service-exists":       "Service/web fehlt",
				}), nil
			},
		})
		if err == nil || calls != 1 || len(clock.Sleeps()) != 0 {
			t.Fatalf("err=%v calls=%d sleeps=%v", err, calls, clock.Sleeps())
		}
	})
	t.Run("missing deployment is hard failure", func(t *testing.T) {
		checks := expectedVerifyChecksForPolicy()
		clock := newFakeVerificationClock()
		calls := 0
		_, err := verifyEventually(context.Background(), verificationPolicy{
			Expected:   checks,
			Predicates: productionPendingPredicates(),
			Interval:   2 * time.Second,
			Timeout:    2 * time.Minute,
			Clock:      clock,
			Verify: func(context.Context) (channelVerifyResponse, error) {
				calls++
				return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
					"deployment-available": "Deployment/demo fehlt",
				}), nil
			},
		})
		if err == nil || calls != 1 || len(clock.Sleeps()) != 0 {
			t.Fatalf("err=%v calls=%d sleeps=%v", err, calls, clock.Sleeps())
		}
	})
	t.Run("production map does not retry unknown synthetic type", func(t *testing.T) {
		checks := []challenges.Check{
			{ID: "namespace-exists", Type: "resource_exists", Message: "Namespace existiert."},
			{ID: "synthetic-probe", Type: "synthetic_pending", Message: "Synthetic probe."},
		}
		clock := newFakeVerificationClock()
		calls := 0
		_, err := verifyEventually(context.Background(), verificationPolicy{
			Expected:   checks,
			Predicates: productionPendingPredicates(),
			Interval:   2 * time.Second,
			Timeout:    2 * time.Minute,
			Clock:      clock,
			Verify: func(context.Context) (channelVerifyResponse, error) {
				calls++
				return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
					"synthetic-probe": "still converging",
				}), nil
			},
		})
		if err == nil || calls != 1 || len(clock.Sleeps()) != 0 {
			t.Fatalf("unknown type retried: err=%v calls=%d sleeps=%v", err, calls, clock.Sleeps())
		}
	})
	t.Run("injected second predicate retries then passes", func(t *testing.T) {
		checks := []challenges.Check{
			{ID: "namespace-exists", Type: "resource_exists", Message: "Namespace existiert."},
			{ID: "synthetic-probe", Type: "synthetic_pending", Message: "Synthetic probe."},
		}
		clock := newFakeVerificationClock()
		calls := 0
		predicates := productionPendingPredicates()
		predicates["synthetic_pending"] = func(check challenges.Check, result verifyResult) bool {
			return check.Type == "synthetic_pending" && result.Detail == "still converging"
		}
		result, err := verifyEventually(context.Background(), verificationPolicy{
			Expected:   checks,
			Predicates: predicates,
			Interval:   2 * time.Second,
			Timeout:    2 * time.Minute,
			Clock:      clock,
			Verify: func(context.Context) (channelVerifyResponse, error) {
				calls++
				if calls == 1 {
					return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
						"synthetic-probe": "still converging",
					}), nil
				}
				return responseFor(checks, true, map[string]bool{"namespace-exists": true, "synthetic-probe": true}, nil), nil
			},
		})
		if err != nil || !result.Solved || calls != 2 || len(clock.Sleeps()) != 1 {
			t.Fatalf("err=%v result=%+v calls=%d sleeps=%v", err, result, calls, clock.Sleeps())
		}
	})
	t.Run("malformed response and transport errors are immediate", func(t *testing.T) {
		checks := expectedVerifyChecksForPolicy()
		clock := newFakeVerificationClock()
		calls := 0
		_, err := verifyEventually(context.Background(), verificationPolicy{
			Expected: checks, Predicates: productionPendingPredicates(), Clock: clock,
			Verify: func(context.Context) (channelVerifyResponse, error) {
				calls++
				return channelVerifyResponse{StatusCode: 200, Body: []byte(`{"ok":`)}, nil
			},
		})
		if err == nil || calls != 1 || len(clock.Sleeps()) != 0 {
			t.Fatalf("malformed response err=%v calls=%d", err, calls)
		}
		calls = 0
		_, err = verifyEventually(context.Background(), verificationPolicy{
			Expected: checks, Predicates: productionPendingPredicates(), Clock: clock,
			Verify: func(context.Context) (channelVerifyResponse, error) {
				calls++
				return channelVerifyResponse{}, errors.New("transport failure")
			},
		})
		if err == nil || calls != 1 || len(clock.Sleeps()) != 0 {
			t.Fatalf("transport error err=%v calls=%d", err, calls)
		}
	})
}

func TestDecodeVerifyResponseRejectsDuplicateAndCaseVariantMembers(t *testing.T) {
	expected := verifyTestChecks()
	resultsJSON, err := json.Marshal(validUnsolvedWireResults())
	if err != nil {
		t.Fatal(err)
	}
	firstResultJSON, err := json.Marshal(validUnsolvedWireResults()[0])
	if err != nil {
		t.Fatal(err)
	}
	duplicateResultJSON := strings.Replace(string(resultsJSON), string(firstResultJSON), strings.Replace(string(firstResultJSON), `{"id":`, `{"id":"namespace-exists","id":`, 1), 1)
	caseVariantResultJSON := strings.Replace(string(resultsJSON), string(firstResultJSON), strings.Replace(string(firstResultJSON), `"id":`, `"ID":`, 1), 1)
	cases := []struct {
		name string
		body string
	}{
		{
			name: "duplicate top-level member",
			body: `{"ok":true,"ok":true,"solved":false,"results":` + string(resultsJSON) + `}`,
		},
		{
			name: "case-variant top-level member",
			body: `{"OK":true,"solved":false,"results":` + string(resultsJSON) + `}`,
		},
		{
			name: "duplicate result member",
			body: `{"ok":true,"solved":false,"results":` + duplicateResultJSON + `}`,
		},
		{
			name: "case-variant result member",
			body: `{"ok":true,"solved":false,"results":` + caseVariantResultJSON + `}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decodeVerifyResponse([]byte(tc.body), expected); err == nil {
				t.Fatalf("expected rejection for %s", tc.name)
			}
		})
	}
}

func TestVerifyEventuallyEnforcesHTTPStatusCentrally(t *testing.T) {
	checks := expectedVerifyChecksForPolicy()
	validSolved := responseFor(checks, true, map[string]bool{"namespace-exists": true, "deployment-available": true}, nil)
	for _, status := range []int{0, 204, 302, 500} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			clock := newFakeVerificationClock()
			calls := 0
			response := validSolved
			response.StatusCode = status
			_, err := verifyEventually(context.Background(), verificationPolicy{
				Expected:   checks,
				Predicates: productionPendingPredicates(),
				Clock:      clock,
				Verify: func(context.Context) (channelVerifyResponse, error) {
					calls++
					return response, nil
				},
			})
			if err == nil || calls != 1 || len(clock.Sleeps()) != 0 {
				t.Fatalf("status %d accepted or retried: err=%v calls=%d sleeps=%v", status, err, calls, clock.Sleeps())
			}
		})
	}
}

func TestVerifyEventuallyBoundsInFlightRequestsAndRejectsLateSuccess(t *testing.T) {
	checks := expectedVerifyChecksForPolicy()
	validSolved := responseFor(checks, true, map[string]bool{"namespace-exists": true, "deployment-available": true}, nil)
	t.Run("blocked request is canceled at deadline", func(t *testing.T) {
		diagnosticsCalled := 0
		start := time.Now()
		deadlineSeen := false
		_, err := verifyEventually(context.Background(), verificationPolicy{
			Expected:   checks,
			Predicates: productionPendingPredicates(),
			Interval:   10 * time.Millisecond,
			Timeout:    80 * time.Millisecond,
			Verify: func(ctx context.Context) (channelVerifyResponse, error) {
				if _, ok := ctx.Deadline(); ok {
					deadlineSeen = true
				}
				<-ctx.Done()
				return channelVerifyResponse{}, ctx.Err()
			},
			Diagnostics: func(context.Context) []workloadDiagnostic {
				diagnosticsCalled++
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected timeout error")
		}
		var timeout *verificationTimeoutError
		if !errors.As(err, &timeout) {
			t.Fatalf("expected verificationTimeoutError, got %T: %v", err, err)
		}
		if !deadlineSeen {
			t.Fatal("in-flight request did not receive a bounded context")
		}
		if diagnosticsCalled != 1 {
			t.Fatalf("diagnostics called=%d", diagnosticsCalled)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("timeout was not bounded: %s", elapsed)
		}
	})
	t.Run("late solved response after deadline is rejected", func(t *testing.T) {
		diagnosticsCalled := 0
		start := time.Now()
		_, err := verifyEventually(context.Background(), verificationPolicy{
			Expected:   checks,
			Predicates: productionPendingPredicates(),
			Interval:   10 * time.Millisecond,
			Timeout:    50 * time.Millisecond,
			Verify: func(ctx context.Context) (channelVerifyResponse, error) {
				time.Sleep(120 * time.Millisecond)
				return validSolved, nil
			},
			Diagnostics: func(context.Context) []workloadDiagnostic {
				diagnosticsCalled++
				return nil
			},
		})
		if err == nil {
			t.Fatal("late success was accepted")
		}
		var timeout *verificationTimeoutError
		if !errors.As(err, &timeout) {
			t.Fatalf("expected timeout rejection, got %T: %v", err, err)
		}
		if diagnosticsCalled != 1 {
			t.Fatalf("diagnostics called=%d", diagnosticsCalled)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("late success rejection was not bounded: %s", elapsed)
		}
	})
}

func TestVerifyEventuallyCancellation(t *testing.T) {
	checks := expectedVerifyChecksForPolicy()
	ctx, cancel := context.WithCancel(context.Background())
	clock := newFakeVerificationClock()
	clock.onSleep = func(context.Context, time.Duration) error {
		cancel()
		return ctx.Err()
	}
	calls := 0
	_, err := verifyEventually(ctx, verificationPolicy{
		Expected:   checks,
		Predicates: productionPendingPredicates(),
		Interval:   2 * time.Second,
		Timeout:    2 * time.Minute,
		Clock:      clock,
		Verify: func(context.Context) (channelVerifyResponse, error) {
			calls++
			return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
				"deployment-available": "verfuegbare Replikate: 1, erwartet mindestens 3",
			}), nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got %v", err)
	}
	if calls != 1 || len(clock.Sleeps()) != 1 {
		t.Fatalf("calls=%d sleeps=%v", calls, clock.Sleeps())
	}
}

func TestCollectWorkloadDiagnosticsIsBoundedAndSanitized(t *testing.T) {
	scheme := runtime.NewScheme()
	deploymentGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	serviceGVR := schema.GroupVersionResource{Version: "v1", Resource: "services"}
	objects := []runtime.Object{
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":        "demo",
				"namespace":   "ck-train-e2e-test",
				"annotations": map[string]any{"secret": "SENTINEL_SECRET_VALUE"},
				"labels":      map[string]any{"token": "SENTINEL_LABEL_VALUE"},
			},
			"spec": map[string]any{"replicas": int64(3)},
			"status": map[string]any{
				"replicas":          int64(3),
				"availableReplicas": int64(1),
				"readyReplicas":     int64(1),
			},
		}},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]any{"name": "demo", "namespace": "ck-train-e2e-test"},
			"spec":       map[string]any{"ports": []any{map[string]any{"port": int64(80)}}},
		}},
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		deploymentGVR: "DeploymentList",
		serviceGVR:    "ServiceList",
	}, objects...)
	checks := []challenges.Check{
		{ID: "a", Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "ck-train-e2e-test", Name: "demo"}},
		{ID: "b", Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "ck-train-e2e-test", Name: "demo"}},
		{ID: "c", Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: "ck-train-e2e-test", Name: "demo"}},
		{ID: "d", Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "ck-train-e2e-test", Name: "missing"}},
		{ID: "e", Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "ck-train-e2e-test"}},
	}
	diagnostics := collectWorkloadDiagnostics(context.Background(), client, "ck-train-e2e-test", checks)
	if len(diagnostics) != 3 {
		t.Fatalf("diagnostics=%d want 3: %+v", len(diagnostics), diagnostics)
	}
	first := diagnostics[0]
	if first.Kind != "Deployment" || first.Name != "demo" || !first.Exists || first.AvailableReplicas == nil || *first.AvailableReplicas != 1 {
		t.Fatalf("first=%+v", first)
	}
	if first.Replicas == nil || *first.Replicas != 3 {
		t.Fatalf("replicas=%v", first.Replicas)
	}
	second := diagnostics[1]
	if second.Kind != "Service" || !second.Exists {
		t.Fatalf("second=%+v", second)
	}
	third := diagnostics[2]
	if third.Exists || third.Problem != "not-found" {
		t.Fatalf("third=%+v", third)
	}
	formatted := formatWorkloadDiagnostic(first)
	for index, diagnostic := range diagnostics {
		formatted += formatWorkloadDiagnostic(diagnostic)
		_ = index
	}
	if strings.Contains(formatted, "SENTINEL") {
		t.Fatalf("sensitive object content leaked: %q", formatted)
	}
	if !strings.Contains(formatted, "available=1") || !strings.Contains(formatted, "problem=not-found") {
		t.Fatalf("diagnostics missing structured fields: %q", formatted)
	}
	if len(diagnostics) > 20 {
		t.Fatalf("diagnostics not bounded: %d", len(diagnostics))
	}
}

func TestCollectWorkloadDiagnosticsHandlesMissingAvailableReplicas(t *testing.T) {
	scheme := runtime.NewScheme()
	deploymentGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		deploymentGVR: "DeploymentList",
	}, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "demo", "namespace": "ns"},
		"spec":       map[string]any{"replicas": int64(3)},
		"status":     map[string]any{"replicas": int64(3)},
	}})
	checks := []challenges.Check{{
		ID: "deployment-available", Type: "deployment_available", MinAvailable: 3,
		Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "ns", Name: "demo"},
	}}
	diagnostics := collectWorkloadDiagnostics(context.Background(), client, "ns", checks)
	if len(diagnostics) != 1 || !diagnostics[0].Exists || diagnostics[0].AvailableReplicas != nil {
		t.Fatalf("diagnostics=%+v", diagnostics)
	}
	check := checks[0]
	result := verifyResult{ID: check.ID, Type: check.Type, Passed: false, Detail: "verfuegbare Replikate: 0, erwartet mindestens 3"}
	if !productionPendingPredicates()["deployment_available"](check, result) {
		t.Fatal("absent availableReplicas observation should be pending")
	}
}

func TestNestedIntegerAndNotFoundHelpers(t *testing.T) {
	object := map[string]any{"status": map[string]any{"availableReplicas": float64(2)}}
	if value, ok := nestedInteger(object, "status", "availableReplicas"); !ok || value != 2 {
		t.Fatalf("value=%d ok=%v", value, ok)
	}
	if _, ok := nestedInteger(object, "status", "missing"); ok {
		t.Fatal("unexpected nested integer")
	}
	if apiErrorCategory(errors.New("not found")) != "api_error" {
		t.Fatalf("non-API error category mismatch")
	}
}
