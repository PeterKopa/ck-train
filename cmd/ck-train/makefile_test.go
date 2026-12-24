package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMakefileValidatesKindClusterNamesBeforeInvokingKindOrTilt(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skipf("skipping Makefile test because make is not installed: %v", err)
	}

	absMakefile := mustAbs(t, filepath.Join("..", "..", "Makefile"))
	binDir := t.TempDir()
	kindRecord := filepath.Join(binDir, "kind-calls")
	tiltRecord := filepath.Join(binDir, "tilt-calls")
	kindStub := "#!/bin/bash\nprintf '%s\\n' \"$@\" >> \"$KIND_STUB_RECORD\"\n"
	tiltStub := "#!/bin/bash\nprintf '%s\\n' \"$@\" >> \"$TILT_STUB_RECORD\"\nprintf 'CKTRAIN_KIND_CLUSTER=%s\\n' \"${CKTRAIN_KIND_CLUSTER-UNSET}\" >> \"$TILT_STUB_RECORD\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "kind"), []byte(kindStub), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write kind stub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "tilt"), []byte(tiltStub), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write tilt stub: %v", err)
	}
	baseEnv := append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"KIND_STUB_RECORD="+kindRecord,
		"TILT_STUB_RECORD="+tiltRecord,
	)

	runMake := func(cwd string, envExtra []string, args ...string) (string, error) {
		cmd := exec.Command("make", append([]string{"-f", absMakefile}, args...)...) //nolint:gosec // make is resolved from PATH; Makefile path and args are controlled by the test.
		cmd.Dir = cwd
		cmd.Env = append(append([]string(nil), baseEnv...), envExtra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	clearRecords := func() {
		for _, path := range []string{kindRecord, tiltRecord} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				t.Fatalf("clear stub record %s: %v", path, err)
			}
		}
	}
	readRecord := func(path string) string {
		content, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temp stub record.
		if err != nil {
			return ""
		}
		return string(content)
	}

	validDir := filepath.Join(t.TempDir(), "trainer-lab")
	if err := os.MkdirAll(validDir, 0o750); err != nil {
		t.Fatalf("mkdir valid fixture dir: %v", err)
	}
	invalidDir := filepath.Join(t.TempDir(), "bad dir;touch x")
	if err := os.MkdirAll(invalidDir, 0o750); err != nil {
		t.Fatalf("mkdir invalid fixture dir: %v", err)
	}

	for _, tc := range []struct {
		name     string
		cwd      string
		env      []string
		args     []string
		wantName string
		wantTilt bool
	}{
		{"direct override", validDir, nil, []string{"kind-create", "KIND_CLUSTER_NAME=my.cluster_1-ok"}, "my.cluster_1-ok", false},
		{"env override", validDir, []string{"CKTRAIN_KIND_CLUSTER=env-cluster"}, []string{"kind-delete"}, "env-cluster", false},
		{"direct takes precedence over env", validDir, []string{"CKTRAIN_KIND_CLUSTER=env-cluster"}, []string{"kind-delete", "KIND_CLUSTER_NAME=direct-cluster"}, "direct-cluster", false},
		{"derived valid directory", validDir, nil, []string{"kind-delete"}, "trainer-lab-kind", false},
		{"derived invalid directory falls back", invalidDir, nil, []string{"kind-delete"}, "ck-train-kind", false},
		{"tilt-up direct override", validDir, nil, []string{"tilt-up", "KIND_CLUSTER_NAME=tilt-direct"}, "tilt-direct", true},
		{"tilt-up env override", validDir, []string{"CKTRAIN_KIND_CLUSTER=tilt-env"}, []string{"tilt-up"}, "tilt-env", true},
		{"tilt-up direct precedence", validDir, []string{"CKTRAIN_KIND_CLUSTER=tilt-env"}, []string{"tilt-up", "KIND_CLUSTER_NAME=tilt-direct"}, "tilt-direct", true},
		{"tilt-up derived valid directory", validDir, nil, []string{"tilt-up"}, "trainer-lab-kind", true},
		{"tilt-up derived invalid directory falls back", invalidDir, nil, []string{"tilt-up"}, "ck-train-kind", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearRecords()
			env := append([]string{"KIND_CLUSTER_NAME=", "CKTRAIN_KIND_CLUSTER="}, tc.env...)
			out, err := runMake(tc.cwd, env, tc.args...)
			if err != nil {
				t.Fatalf("make %v failed: %v, output:\n%s", tc.args, err, out)
			}
			if tc.wantTilt {
				got := readRecord(tiltRecord)
				if !strings.Contains(got, "up\n") || !strings.Contains(got, "CKTRAIN_KIND_CLUSTER="+tc.wantName) {
					t.Fatalf("expected tilt up with CKTRAIN_KIND_CLUSTER=%q, got %q", tc.wantName, got)
				}
				if got := readRecord(kindRecord); got != "" {
					t.Fatalf("kind stub unexpectedly invoked: %q", got)
				}
				return
			}
			if got := readRecord(kindRecord); !strings.Contains(got, "--name="+tc.wantName) {
				t.Fatalf("expected kind stub to receive --name=%q, got %q", tc.wantName, got)
			}
		})
	}

	invalidNames := []string{
		"bad;touch /tmp/ck-train-kind-pwn",
		"bad$(touch /tmp/ck-train-kind-pwn)",
		"bad name",
		"bad\nname",
		"bad|cat",
	}
	for _, name := range invalidNames {
		for _, recipe := range []string{"help", "kind-create", "kind-delete", "tilt-up"} {
			clearRecords()
			out, err := runMake(validDir, []string{"KIND_CLUSTER_NAME=", "CKTRAIN_KIND_CLUSTER="}, recipe, "KIND_CLUSTER_NAME="+name)
			if err == nil {
				t.Fatalf("expected make %s to reject invalid direct override %q, output:\n%s", recipe, name, out)
			}
			if !strings.Contains(out, "invalid kind cluster name") {
				t.Fatalf("expected validation error for %q, got:\n%s", name, out)
			}
			if got := readRecord(kindRecord) + readRecord(tiltRecord); got != "" {
				t.Fatalf("stub invoked despite invalid direct override %q: %q", name, got)
			}

			clearRecords()
			out, err = runMake(validDir, []string{"KIND_CLUSTER_NAME=", "CKTRAIN_KIND_CLUSTER=" + name}, recipe)
			if err == nil {
				t.Fatalf("expected make %s to reject invalid env override %q, output:\n%s", recipe, name, out)
			}
			if !strings.Contains(out, "invalid kind cluster name") {
				t.Fatalf("expected validation error for env %q, got:\n%s", name, out)
			}
			if got := readRecord(kindRecord) + readRecord(tiltRecord); got != "" {
				t.Fatalf("stub invoked despite invalid env override %q: %q", name, got)
			}
		}
	}
}

func mustAbs(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("abs %s: %v", path, err)
	}
	return abs
}
