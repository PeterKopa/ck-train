package main

import (
	"reflect"
	"strings"
	"testing"
)

const testCommandNamespace = "ck-train-e2e-run1-basic"

func syntheticCommandRows() []string {
	return []string{
		"command",
		"kubectl create deployment demo --image=busybox:1.36 --replicas=2 --port=8080 -n {{namespace}}",
		`kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]'`,
		"kubectl expose deployment demo --name=demo --port=8080 --target-port=8080 -n {{namespace}}",
	}
}

func TestValidateCommandTableSyntheticRecipeParity(t *testing.T) {
	commands, err := validateCommandTable(syntheticCommandRows(), testCommandNamespace)
	if err != nil {
		t.Fatalf("validateCommandTable: %v", err)
	}
	if len(commands) != 3 {
		t.Fatalf("commands=%d", len(commands))
	}
	patchJSON := `[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]`
	wantText := []string{
		"kubectl create deployment demo --image=busybox:1.36 --replicas=2 --port=8080 -n " + testCommandNamespace,
		"kubectl patch deployment demo -n " + testCommandNamespace + ` --type=json -p='` + patchJSON + `'`,
		"kubectl expose deployment demo --name=demo --port=8080 --target-port=8080 -n " + testCommandNamespace,
	}
	wantArgv := [][]string{
		{"create", "deployment", "demo", "--image=busybox:1.36", "--replicas=2", "--port=8080", "-n", testCommandNamespace},
		{"patch", "deployment", "demo", "-n", testCommandNamespace, "--type=json", "-p=" + patchJSON},
		{"expose", "deployment", "demo", "--name=demo", "--port=8080", "--target-port=8080", "-n", testCommandNamespace},
	}
	for index := range commands {
		if commands[index].ExpandedText != wantText[index] {
			t.Fatalf("command %d text=%q want=%q", index, commands[index].ExpandedText, wantText[index])
		}
		if !reflect.DeepEqual(commands[index].Argv, wantArgv[index]) {
			t.Fatalf("command %d argv=%#v want=%#v", index, commands[index].Argv, wantArgv[index])
		}
		for _, arg := range commands[index].Argv {
			if strings.Contains(arg, "'") {
				t.Fatalf("argv retained shell quote: %q", arg)
			}
		}
	}
	patchArg := commands[1].Argv[len(commands[1].Argv)-1]
	if strings.Count(patchArg, `{"op"`) != 1 || !strings.Contains(patchArg, `"path":"/spec/template/spec/containers/0/name"`) {
		t.Fatalf("patch argument boundary unexpected: %q", patchArg)
	}
}

func TestValidateCommandTableHeaderAndShape(t *testing.T) {
	cases := []struct {
		name string
		rows []string
	}{
		{name: "nil", rows: nil},
		{name: "empty", rows: []string{}},
		{name: "wrong header", rows: []string{"Command", "kubectl create deployment demo --image=busybox:1.36 -n {{namespace}}"}},
		{name: "header only", rows: []string{"command"}},
		{name: "empty row", rows: []string{"command", "kubectl create deployment demo --image=busybox:1.36 -n {{namespace}}", "   "}},
		{name: "header empty row", rows: []string{"command", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := validateCommandTable(tc.rows, testCommandNamespace); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestValidateCommandTableRejectsNamespaceViolations(t *testing.T) {
	base := func(command string) []string {
		return []string{"command", command}
	}
	cases := map[string]string{
		"missing namespace":       "kubectl create deployment demo --image=busybox:1.36",
		"duplicate namespace":     "kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} --namespace {{namespace}}",
		"foreign namespace":       "kubectl create deployment demo --image=busybox:1.36 -n other",
		"missing namespace value": "kubectl create deployment demo --image=busybox:1.36 -n",
		"two placeholders":        "kubectl create deployment demo --image={{namespace}} -n {{namespace}}",
		"no placeholder":          "kubectl create deployment demo --image=busybox:1.36 -n " + testCommandNamespace,
		"placeholder in image":    "kubectl create deployment demo --image=busybox:{{namespace}} -n {{namespace}}",
	}
	for name, command := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := validateCommandTable(base(command), testCommandNamespace); err == nil {
				t.Fatalf("expected rejection for %q", command)
			}
		})
	}
}

func TestValidateCommandTableAcceptsNamespaceFormsAndFlagPositions(t *testing.T) {
	valid := []string{
		"kubectl -n {{namespace}} create deployment demo --image=busybox:1.36",
		"kubectl create deployment demo --image busybox:1.36 --namespace {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --namespace={{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -n={{namespace}}",
		`kubectl patch deployment demo --namespace {{namespace}} --type json --patch '[{"op":"replace","path":"/spec/replicas","value":3}]'`,
		"kubectl expose deployment demo -n {{namespace}} --port 8080 --target-port http --name demo",
	}
	for _, raw := range valid {
		t.Run(raw, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(commands) != 1 || !strings.Contains(commands[0].ExpandedText, testCommandNamespace) || strings.Contains(commands[0].ExpandedText, namespacePlaceholder) {
				t.Fatalf("unexpected command: %+v", commands)
			}
			for _, arg := range commands[0].Argv {
				if strings.Contains(arg, namespacePlaceholder) {
					t.Fatalf("argv retained placeholder: %#v", commands[0].Argv)
				}
			}
		})
	}
}

func TestValidateCommandTableRejectsUnsupportedCommandsAndFlags(t *testing.T) {
	commands := []string{
		"kubectl delete deployment demo -n {{namespace}}",
		"kubectl apply -f solution.yaml -n {{namespace}}",
		"kubectl create service clusterip demo --tcp=80:80 -n {{namespace}}",
		"kubectl create deployment -n {{namespace}} --image=busybox:1.36",
		"kubectl create deployment demo extra --image=busybox:1.36 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} --dry-run=client",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} -o yaml",
		"kubectl create deployment demo --image=busybox:1.36 --replicas=2 --replicas=3 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --image=busybox:1.28 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --kubeconfig=/tmp/x -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --context=other -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --cluster=other -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --server=https://x -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --user=other -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --token=secret -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --certificate-authority=/tmp/ca -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --insecure-skip-tls-verify -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --as=other -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --as-group=other -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --proxy-url=http://x -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -f manifest.yaml -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --filename=manifest.yaml -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -k dir -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --kustomize=dir -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} -",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}}; rm -rf /",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} && id",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} | cat",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} > /tmp/out",
		"kubectl create deployment demo --image=$(id) -n {{namespace}}",
		"kubectl create deployment demo --image=`id` -n {{namespace}}",
		"kubectl create deployment demo --image=* -n {{namespace}}",
		"kubectl create deployment demo --image=? -n {{namespace}}",
		"kubectl create deployment demo --image=~ -n {{namespace}}",
		"kubectl create deployment demo --image=! -n {{namespace}}",
		"kubectl create deployment 'demo -n {{namespace}}",
		"kubectl create deployment demo --image=\"busybox:1.36\" -n {{namespace}}",
		"kubectl create deployment demo --image=busybox\\:1.27 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}}\n",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} {{namespace}}",
		"kubectl create deployment Web --image=busybox:1.36 -n {{namespace}}",
		"kubectl create deployment demo --image= -n {{namespace}}",
		"kubectl create deployment demo --image='' -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --replicas=-1 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --replicas=1.5 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --port=0 -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 --port=70000 -n {{namespace}}",
		"kubectl patch deployment demo -n {{namespace}} --type=merge -p='{}'",
		"kubectl patch deployment demo -n {{namespace}} -p='[{\"op\":\"replace\",\"path\":\"/spec/replicas\",\"value\":3}]'",
		"kubectl patch deployment demo -n {{namespace}} --type=json",
		"kubectl expose deployment demo -n {{namespace}} --port=8080 --port=8081",
		"kubectl expose deployment demo -n {{namespace}} --target-port=8080",
		"kubectl expose deployment demo -n {{namespace}} --port=8080 --unknown=1",
		"/usr/bin/kubectl create deployment demo --image=busybox:1.36 -n {{namespace}}",
		"sudo kubectl create deployment demo --image=busybox:1.36 -n {{namespace}}",
		"kubectl -- create deployment demo --image=busybox:1.36 -n {{namespace}}",
		"kubectl create deployment demo '--image'=busybox:1.36 -n {{namespace}}",
		"kubectl create deployment demo --image='busybox:1.36'extra -n {{namespace}}",
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableRejectsLastRowWithoutPartialResult(t *testing.T) {
	rows := append(syntheticCommandRows(), "kubectl delete deployment demo -n {{namespace}}")
	commands, err := validateCommandTable(rows, testCommandNamespace)
	if err == nil || commands != nil {
		t.Fatalf("expected error and no commands, got len=%d err=%v", len(commands), err)
	}
}

func TestValidateJSONPatchRejectsUnsupportedShapes(t *testing.T) {
	patches := []string{
		"",
		"not json",
		`{}`,
		`[]`,
		`["op"]`,
		`[null]`,
		`[{"op":"move","path":"/spec/replicas","value":3}]`,
		`[{"op":"copy","from":"/spec/replicas","path":"/spec/replicas"}]`,
		`[{"op":"test","path":"/spec/replicas","value":3}]`,
		`[{"op":"replace","path":"/spec/replicas"}]`,
		`[{"op":"add","path":"/spec/replicas"}]`,
		`[{"op":"remove","path":"/spec/replicas","value":3}]`,
		`[{"path":"/spec/replicas","value":3}]`,
		`[{"op":"replace","value":3}]`,
		`[{"op":"replace","path":"spec/replicas","value":3}]`,
		`[{"op":"replace","path":"/spec/unknown","value":3}]`,
		`[{"op":"replace","path":"/metadata/namespace","value":"other"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/command","value":"sh"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/-/name","value":"demo"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":5}]`,
		`[{"op":"replace","path":"/spec/replicas","value":"3"}]`,
		`[{"op":"replace","path":"/spec/replicas","value":3.0}]`,
		`[{"op":"replace","path":"/spec/replicas","value":true}]`,
		`[{"op":"replace","path":"/spec/replicas","value":null}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":""}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"Sometimes"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/containerPort","value":0}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/containerPort","value":70000}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/protocol","value":"ICMP"}]`,
		`[{"op":"replace","path":"/metadata/labels/app","value":""}]`,
		`[{"op":"replace","path":"/metadata/labels/app","value":"` + testCommandNamespace + `"}]`,
		`[{"op":"replace","path":"/spec/template/metadata/labels/app","value":"` + testCommandNamespace + `"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"` + testCommandNamespace + `"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"BAD_NAME"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo","extra":1}]`,
		`[{"op":"replace","path":"/spec/replicas","value":3,"op":"add"}]`,
		`[{"op":"replace","path":"/spec/replicas","value":3} trailing]`,
	}
	for _, patch := range patches {
		t.Run(patch, func(t *testing.T) {
			if err := validateJSONPatch(patch, testCommandNamespace); err == nil {
				t.Fatalf("patch unexpectedly accepted: %s", patch)
			}
		})
	}
}

func TestValidateJSONPatchAcceptsSupportedShapes(t *testing.T) {
	patches := []string{
		`[{"op":"replace","path":"/spec/replicas","value":3}]`,
		`[{"op":"add","path":"/metadata/labels/app","value":"demo"}]`,
		`[{"op":"remove","path":"/metadata/labels/app"}]`,
		`[{"op":"replace","path":"/spec/selector/matchLabels/app","value":"demo"}]`,
		`[{"op":"add","path":"/spec/template/metadata/labels/tier","value":"frontend"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":"busybox:1.36"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/containerPort","value":80}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/name","value":"http"}]`,
		`[{"op":"replace","path":"/spec/template/spec/containers/0/ports/0/protocol","value":"TCP"}]`,
		`[{"op":"replace","path":"/metadata/labels/app.kubernetes.io~1name","value":"demo"}]`,
		`[{"op":"replace","path":"/spec/replicas","value":3},{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]`,
	}
	for _, patch := range patches {
		t.Run(patch, func(t *testing.T) {
			if err := validateJSONPatch(patch, testCommandNamespace); err != nil {
				t.Fatalf("patch rejected: %v", err)
			}
		})
	}
}
