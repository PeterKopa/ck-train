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
			if err := validateJSONPatch(patch, testCommandNamespace, "deployment"); err == nil {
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
			if err := validateJSONPatch(patch, testCommandNamespace, "deployment"); err != nil {
				t.Fatalf("patch rejected: %v", err)
			}
		})
	}
}

func TestValidateCommandTableAcceptsGetDeploymentImageInspection(t *testing.T) {
	const output = "custom-columns=IMAGE:.spec.template.spec.containers[0].image"
	valid := []string{
		"kubectl get deployment web -n {{namespace}} --output='" + output + "'",
		"kubectl get deployment web --namespace={{namespace}} --output='" + output + "'",
		"kubectl get deployment web --namespace {{namespace}} --output '" + output + "'",
		"kubectl --namespace {{namespace}} get deployment web --output='" + output + "'",
	}
	for _, raw := range valid {
		t.Run(raw, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(commands) != 1 {
				t.Fatalf("commands=%d", len(commands))
			}
			if !strings.Contains(commands[0].ExpandedText, testCommandNamespace) || strings.Contains(commands[0].ExpandedText, namespacePlaceholder) {
				t.Fatalf("unexpected command text: %q", commands[0].ExpandedText)
			}
			for _, arg := range commands[0].Argv {
				if strings.Contains(arg, namespacePlaceholder) {
					t.Fatalf("argv retained placeholder: %#v", commands[0].Argv)
				}
			}
		})
	}
}

func TestValidateCommandTableRejectsInvalidGetDeploymentCommands(t *testing.T) {
	const output = "custom-columns=IMAGE:.spec.template.spec.containers[0].image"
	commands := []string{
		"kubectl get deployment web -n {{namespace}}",
		"kubectl get deployment -n {{namespace}} --output='" + output + "'",
		"kubectl get deployment web extra -n {{namespace}} --output='" + output + "'",
		"kubectl get deployment web -n {{namespace}} --output=wrong",
		"kubectl get deployment web -n {{namespace}} --output='" + output + "' --dry-run=client",
		"kubectl get deployment web -n other --output='" + output + "'",
		"kubectl get deployment web --output='" + output + "'",
		"kubectl get deployment web -n {{namespace}} --output='" + output + "' -o yaml",
		"kubectl get deployment web -n {{namespace}} --output='" + output + "' --output='" + output + "'",
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableAcceptsRBACRecipes(t *testing.T) {
	rows := []string{
		"command",
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
	}
	commands, err := validateCommandTable(rows, testCommandNamespace)
	if err != nil {
		t.Fatalf("validateCommandTable: %v", err)
	}
	if len(commands) != 2 {
		t.Fatalf("commands=%d", len(commands))
	}
	wantText := []string{
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n " + testCommandNamespace,
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=" + testCommandNamespace + ":ci-runner -n " + testCommandNamespace,
	}
	wantArgv := [][]string{
		{"create", "role", "deployment-reader", "--verb=get,list,watch", "--resource=deployments.apps", "-n", testCommandNamespace},
		{"create", "rolebinding", "deployment-reader-binding", "--role=deployment-reader", "--serviceaccount=" + testCommandNamespace + ":ci-runner", "-n", testCommandNamespace},
	}
	for index := range commands {
		if commands[index].ExpandedText != wantText[index] {
			t.Fatalf("command %d text=%q want=%q", index, commands[index].ExpandedText, wantText[index])
		}
		if !reflect.DeepEqual(commands[index].Argv, wantArgv[index]) {
			t.Fatalf("command %d argv=%#v want=%#v", index, commands[index].Argv, wantArgv[index])
		}
	}
}

func TestValidateCommandTableAcceptsRBACNamespaceForms(t *testing.T) {
	valid := []string{
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps --namespace={{namespace}}",
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner --namespace={{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods --namespace={{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods,services --namespace={{namespace}}",
	}
	for _, raw := range valid {
		t.Run(raw, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(commands) != 1 {
				t.Fatalf("commands=%d", len(commands))
			}
			if !strings.Contains(commands[0].ExpandedText, testCommandNamespace) || strings.Contains(commands[0].ExpandedText, namespacePlaceholder) {
				t.Fatalf("unexpected command text: %q", commands[0].ExpandedText)
			}
			for _, arg := range commands[0].Argv {
				if strings.Contains(arg, namespacePlaceholder) {
					t.Fatalf("argv retained placeholder: %#v", commands[0].Argv)
				}
			}
		})
	}
}

func TestValidateCommandTableRejectsInvalidCreateRoleCommands(t *testing.T) {
	commands := []string{
		"kubectl create role deployment-reader --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --verb=list --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=deployments.apps --resource=pods -n {{namespace}}",
		"kubectl create role deployment-reader --verb=* --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb= --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=read --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get,,list --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get, --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get,get --resource=deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=deployments -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods/status -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=* -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource= -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods,,services -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods,pods -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods --resource-name=demo -n {{namespace}}",
		"kubectl create role deployment-reader extra --verb=get --resource=pods -n {{namespace}}",
		"kubectl create role --verb=get --resource=pods -n {{namespace}}",
		"kubectl create role Deployment-Reader --verb=get --resource=pods -n {{namespace}}",
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableRejectsInvalidCreateRoleBindingCommands(t *testing.T) {
	commands := []string{
		"kubectl create rolebinding deployment-reader-binding --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --role=other --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner --serviceaccount={{namespace}}:other -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=exam-rbac:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}: -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --clusterrole=view --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --user=alice --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --group=devs --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding extra --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding Deployment-Reader-Binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=Deployment-Reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:CI-Runner -n {{namespace}}",
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableRejectsRBACPlaceholderViolations(t *testing.T) {
	commands := []string{
		"kubectl create deployment demo --image=busybox:1.36 --serviceaccount={{namespace}}:x -n {{namespace}}",
		"kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods --namespace={{namespace}} --namespace {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods -n {{namespace}} {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=pods --serviceaccount={{namespace}}:x -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role={{namespace}} --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding {{namespace}} --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:{{namespace}} -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=exam-rbac:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n exam-rbac",
		"kubectl expose deployment demo --name={{namespace}} --port=8080 -n {{namespace}}",
		`kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/replicas","value":3}]' --role={{namespace}}`,
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableRejectsEmbeddedNamespacePlaceholders(t *testing.T) {
	commands := []string{
		"kubectl create role deployment-reader{{namespace}} --verb=get --resource=pods -n {{namespace}}",
		"kubectl create role deployment-reader --verb={{namespace}} --resource=pods -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource={{namespace}}.apps -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding{{namespace}} --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=x{{namespace}} --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci{{namespace}} -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner --namespace='{{namespace}}'",
		"kubectl create deployment demo{{namespace}} --image=busybox:1.36 -n {{namespace}}",
		"kubectl expose deployment demo --name=x{{namespace}} --port=8080 -n {{namespace}}",
		`kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"replace","path":"/metadata/labels/app","value":"{{namespace}}"}]'`,
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableAcceptsRBACNamespaceEqualsForms(t *testing.T) {
	valid := []struct {
		raw      string
		wantText string
		wantArgv []string
	}{
		{
			raw:      "kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n={{namespace}}",
			wantText: "kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=" + testCommandNamespace + ":ci-runner -n=" + testCommandNamespace,
			wantArgv: []string{"create", "rolebinding", "deployment-reader-binding", "--role=deployment-reader", "--serviceaccount=" + testCommandNamespace + ":ci-runner", "-n=" + testCommandNamespace},
		},
		{
			raw:      "kubectl -n={{namespace}} create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner",
			wantText: "kubectl -n=" + testCommandNamespace + " create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=" + testCommandNamespace + ":ci-runner",
			wantArgv: []string{"-n=" + testCommandNamespace, "create", "rolebinding", "deployment-reader-binding", "--role=deployment-reader", "--serviceaccount=" + testCommandNamespace + ":ci-runner"},
		},
		{
			raw:      "kubectl create role deployment-reader --verb=get --resource=pods,services -n={{namespace}}",
			wantText: "kubectl create role deployment-reader --verb=get --resource=pods,services -n=" + testCommandNamespace,
			wantArgv: []string{"create", "role", "deployment-reader", "--verb=get", "--resource=pods,services", "-n=" + testCommandNamespace},
		},
	}
	for _, tc := range valid {
		t.Run(tc.raw, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", tc.raw}, testCommandNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(commands) != 1 {
				t.Fatalf("commands=%d", len(commands))
			}
			if commands[0].ExpandedText != tc.wantText {
				t.Fatalf("text=%q want=%q", commands[0].ExpandedText, tc.wantText)
			}
			if !reflect.DeepEqual(commands[0].Argv, tc.wantArgv) {
				t.Fatalf("argv=%#v want=%#v", commands[0].Argv, tc.wantArgv)
			}
			if strings.Contains(commands[0].ExpandedText, namespacePlaceholder) {
				t.Fatalf("expanded text retained placeholder: %q", commands[0].ExpandedText)
			}
		})
	}
}

func TestValidateCommandTableAcceptsCreateRoleCoreResourcesAndStandardVerbs(t *testing.T) {
	valid := []string{
		"kubectl create role deployment-reader --verb=get,list,watch --resource=pods,services -n {{namespace}}",
		"kubectl create role cluster-reader --verb=get,list --resource=namespaces,nodes -n {{namespace}}",
		// Syntax-only case: kubectl restricts use, bind, escalate, and impersonate
		// to specific resources at runtime, so this row is not an executable recipe.
		"kubectl create role all-verbs --verb=get,delete,list,create,update,patch,watch,proxy,deletecollection,use,bind,escalate,impersonate --resource=deployments.apps -n {{namespace}}",
	}
	for _, raw := range valid {
		t.Run(raw, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(commands) != 1 {
				t.Fatalf("commands=%d", len(commands))
			}
			if !strings.Contains(commands[0].ExpandedText, testCommandNamespace) || strings.Contains(commands[0].ExpandedText, namespacePlaceholder) {
				t.Fatalf("unexpected command text: %q", commands[0].ExpandedText)
			}
			for _, arg := range commands[0].Argv {
				if strings.Contains(arg, namespacePlaceholder) {
					t.Fatalf("argv retained placeholder: %#v", commands[0].Argv)
				}
			}
		})
	}
}

func TestValidateCommandTableRejectsInvalidPolicyRuleResourceSyntax(t *testing.T) {
	commands := []string{
		"kubectl create role deployment-reader --verb=get --resource=deployments.apps/v1 -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=Deployments.apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=deployments..apps -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=deployments.apps, -n {{namespace}}",
		"kubectl create role deployment-reader --verb=get --resource=deployments.apps. -n {{namespace}}",
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTablePreservesExistingFamilyValidation(t *testing.T) {
	commands := []string{
		"kubectl patch deployment demo -n {{namespace}} --type=json -p='[{\"op\":\"replace\",\"path\":\"spec/replicas\",\"value\":3}]'",
		"kubectl patch deployment demo -n {{namespace}} --type=json -p='[{\"op\":\"replace\",\"path\":\"/spec/unknown\",\"value\":3}]'",
		"kubectl patch deployment demo --verb=get -n {{namespace}} --type=json -p='[{\"op\":\"replace\",\"path\":\"/spec/replicas\",\"value\":3}]'",
		"kubectl expose deployment demo --verb=get --port=8080 -n {{namespace}}",
	}
	for index, raw := range commands {
		t.Run(raw, func(t *testing.T) {
			if _, err := validateCommandTable([]string{"command", raw}, testCommandNamespace); err == nil {
				t.Fatalf("command %d unexpectedly accepted: %q", index, raw)
			}
		})
	}
}

func TestValidateCommandTableAcceptsMixedBasicWorkloadAndRBACRows(t *testing.T) {
	rows := append(syntheticCommandRows(),
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
	)
	commands, err := validateCommandTable(rows, testCommandNamespace)
	if err != nil {
		t.Fatalf("validateCommandTable: %v", err)
	}
	if len(commands) != 5 {
		t.Fatalf("commands=%d", len(commands))
	}
	wantArgv := [][]string{
		{"create", "deployment", "demo", "--image=busybox:1.36", "--replicas=2", "--port=8080", "-n", testCommandNamespace},
		{"patch", "deployment", "demo", "-n", testCommandNamespace, "--type=json", `-p=[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]`},
		{"expose", "deployment", "demo", "--name=demo", "--port=8080", "--target-port=8080", "-n", testCommandNamespace},
		{"create", "role", "deployment-reader", "--verb=get,list,watch", "--resource=deployments.apps", "-n", testCommandNamespace},
		{"create", "rolebinding", "deployment-reader-binding", "--role=deployment-reader", "--serviceaccount=" + testCommandNamespace + ":ci-runner", "-n", testCommandNamespace},
	}
	for index := range commands {
		if !reflect.DeepEqual(commands[index].Argv, wantArgv[index]) {
			t.Fatalf("command %d argv=%#v want=%#v", index, commands[index].Argv, wantArgv[index])
		}
		if strings.Contains(commands[index].ExpandedText, namespacePlaceholder) {
			t.Fatalf("command %d text retained placeholder: %q", index, commands[index].ExpandedText)
		}
	}
}

func TestValidateCommandTableAcceptsPatchService(t *testing.T) {
	const recipe = `kubectl patch service web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`
	cases := []struct {
		name     string
		raw      string
		wantText string
		wantArgv []string
	}{
		{
			name:     "exact recipe",
			raw:      recipe,
			wantText: "kubectl patch service web -n " + testCommandNamespace + ` --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantArgv: []string{"patch", "service", "web", "-n", testCommandNamespace, "--type=json", `-p=[{"op":"replace","path":"/spec/selector/app","value":"web"}]`},
		},
		{
			name:     "long patch flag",
			raw:      `kubectl patch service web -n {{namespace}} --type=json --patch='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantText: "kubectl patch service web -n " + testCommandNamespace + ` --type=json --patch='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantArgv: []string{"patch", "service", "web", "-n", testCommandNamespace, "--type=json", `--patch=[{"op":"replace","path":"/spec/selector/app","value":"web"}]`},
		},
		{
			name:     "separate patch value and equals namespace flag",
			raw:      `kubectl patch service web -n={{namespace}} --type json --patch '[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantText: `kubectl patch service web -n=` + testCommandNamespace + ` --type json --patch '[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantArgv: []string{"patch", "service", "web", "-n=" + testCommandNamespace, "--type", "json", "--patch", `[{"op":"replace","path":"/spec/selector/app","value":"web"}]`},
		},
		{
			name:     "qualified selector key with escaped slash",
			raw:      `kubectl patch service web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app.kubernetes.io~1name","value":"web"}]'`,
			wantText: "kubectl patch service web -n " + testCommandNamespace + ` --type=json -p='[{"op":"replace","path":"/spec/selector/app.kubernetes.io~1name","value":"web"}]'`,
			wantArgv: []string{"patch", "service", "web", "-n", testCommandNamespace, "--type=json", `-p=[{"op":"replace","path":"/spec/selector/app.kubernetes.io~1name","value":"web"}]`},
		},
		{
			name:     "service name at DNS1035 length limit",
			raw:      `kubectl patch service ` + strings.Repeat("a", 63) + ` -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantText: `kubectl patch service ` + strings.Repeat("a", 63) + ` -n ` + testCommandNamespace + ` --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
			wantArgv: []string{"patch", "service", strings.Repeat("a", 63), "-n", testCommandNamespace, "--type=json", `-p=[{"op":"replace","path":"/spec/selector/app","value":"web"}]`},
		},
		{
			name:     "multiple replace operations",
			raw:      `kubectl patch service web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"},{"op":"replace","path":"/spec/selector/app.kubernetes.io~1name","value":"web"}]'`,
			wantText: "kubectl patch service web -n " + testCommandNamespace + ` --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"},{"op":"replace","path":"/spec/selector/app.kubernetes.io~1name","value":"web"}]'`,
			wantArgv: []string{"patch", "service", "web", "-n", testCommandNamespace, "--type=json", `-p=[{"op":"replace","path":"/spec/selector/app","value":"web"},{"op":"replace","path":"/spec/selector/app.kubernetes.io~1name","value":"web"}]`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", tc.raw}, testCommandNamespace)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(commands) != 1 {
				t.Fatalf("commands=%d", len(commands))
			}
			if commands[0].ExpandedText != tc.wantText {
				t.Fatalf("text=%q want=%q", commands[0].ExpandedText, tc.wantText)
			}
			if !reflect.DeepEqual(commands[0].Argv, tc.wantArgv) {
				t.Fatalf("argv=%#v want=%#v", commands[0].Argv, tc.wantArgv)
			}
			if strings.Contains(commands[0].ExpandedText, namespacePlaceholder) {
				t.Fatalf("expanded text retained placeholder: %q", commands[0].ExpandedText)
			}
			for _, arg := range commands[0].Argv {
				if strings.Contains(arg, "'") {
					t.Fatalf("argv retained shell quote: %q", arg)
				}
				if strings.Contains(arg, namespacePlaceholder) {
					t.Fatalf("argv retained placeholder: %#v", commands[0].Argv)
				}
			}
		})
	}
}

func TestValidateCommandTableRejectsInvalidPatchService(t *testing.T) {
	quotedPatch := func(ops string) string {
		return `-p='` + ops + `'`
	}
	const validOps = `[{"op":"replace","path":"/spec/selector/app","value":"web"}]`
	commandFor := func(service, flags string) string {
		return "kubectl patch service " + service + " -n {{namespace}} --type=json " + flags
	}

	cases := map[string]string{
		// DNS-1035 Service name boundaries.
		"dotted service name":          commandFor("web.api", quotedPatch(validOps)),
		"digit-leading service name":   commandFor("1web", quotedPatch(validOps)),
		"uppercase service name":       commandFor("Web", quotedPatch(validOps)),
		"underscore service name":      commandFor("web_app", quotedPatch(validOps)),
		"trailing hyphen service name": commandFor("web-", quotedPatch(validOps)),
		"overlength service name":      commandFor(strings.Repeat("a", 64), quotedPatch(validOps)),
		"missing service name":         "kubectl patch service -n {{namespace}} --type=json " + quotedPatch(validOps),
		"empty quoted service name":    commandFor("''", quotedPatch(validOps)),

		// Namespace, patch flags, and file inputs.
		"missing namespace":     `kubectl patch service web --type=json ` + quotedPatch(validOps),
		"duplicate namespace":   `kubectl patch service web -n {{namespace}} --namespace {{namespace}} --type=json ` + quotedPatch(validOps),
		"literal namespace":     `kubectl patch service web -n other --type=json ` + quotedPatch(validOps),
		"missing patch flag":    "kubectl patch service web -n {{namespace}} --type=json",
		"duplicate patch flag":  commandFor("web", quotedPatch(validOps)+" --patch='"+validOps+"'"),
		"missing type flag":     "kubectl patch service web -n {{namespace}} " + quotedPatch(validOps),
		"duplicate type flag":   "kubectl patch service web -n {{namespace}} --type=json --type=json " + quotedPatch(validOps),
		"wrong type merge":      `kubectl patch service web -n {{namespace}} --type=merge ` + quotedPatch(validOps),
		"wrong type strategic":  `kubectl patch service web -n {{namespace}} --type=strategic ` + quotedPatch(validOps),
		"extra flag":            commandFor("web", "--dry-run=client "+quotedPatch(validOps)),
		"file input short flag": "kubectl patch service web -n {{namespace}} --type=json -f patch.json",
		"file input long flag":  "kubectl patch service web -n {{namespace}} --type=json --filename=patch.json",
		"extra positional":      commandFor("web extra", quotedPatch(validOps)),

		// Malformed JSON payloads.
		"not json":            commandFor("web", quotedPatch("not json")),
		"object payload":      commandFor("web", quotedPatch(`{}`)),
		"empty array payload": commandFor("web", quotedPatch(`[]`)),
		"trailing payload":    commandFor("web", quotedPatch(validOps+" trailing")),
		"duplicate op member": commandFor("web", quotedPatch(`[{"op":"replace","op":"replace","path":"/spec/selector/app","value":"web"}]`)),
		"unsupported member":  commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":"web","extra":1}]`)),

		// Label key and JSON pointer validation.
		"invalid qualified key prefix":      commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/bad_prefix~1app","value":"web"}]`)),
		"invalid leading hyphen key prefix": commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/-bad.example.com~1app","value":"web"}]`)),
		"missing label name after slash":    commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app.kubernetes.io~1","value":"web"}]`)),
		"overlength label name component":   commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app.kubernetes.io~1`+strings.Repeat("a", 64)+`","value":"web"}]`)),
		"invalid pointer escape":            commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app.kubernetes.io~2name","value":"web"}]`)),
		"dangling pointer escape":           commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app.kubernetes.io~","value":"web"}]`)),

		// Non-string and invalid label values.
		"numeric value":              commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":3}]`)),
		"boolean value":              commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":true}]`)),
		"null value":                 commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":null}]`)),
		"object value":               commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":{"app":"web"}}]`)),
		"array value":                commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":["web"]}]`)),
		"empty label value":          commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":""}]`)),
		"invalid label value":        commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":"BAD VALUE"}]`)),
		"fixture namespace in value": commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":"`+testCommandNamespace+`"}]`)),

		// Forbidden paths for Services.
		"whole selector map":        commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector","value":{"app":"web"}}]`)),
		"port write":                commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/ports/0/port","value":80}]`)),
		"metadata labels write":     commandFor("web", quotedPatch(`[{"op":"replace","path":"/metadata/labels/app","value":"web"}]`)),
		"metadata name write":       commandFor("web", quotedPatch(`[{"op":"replace","path":"/metadata/name","value":"web"}]`)),
		"non pointer selector path": commandFor("web", quotedPatch(`[{"op":"replace","path":"spec/selector/app","value":"web"}]`)),
		"unknown service path":      commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/unknown","value":"web"}]`)),

		// Non-replace operations.
		"add operation":    commandFor("web", quotedPatch(`[{"op":"add","path":"/spec/selector/app","value":"web"}]`)),
		"remove operation": commandFor("web", quotedPatch(`[{"op":"remove","path":"/spec/selector/app"}]`)),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err == nil || commands != nil {
				t.Fatalf("command unexpectedly accepted: commands=%#v err=%v", commands, err)
			}
		})
	}

	t.Run("valid first operation with forbidden later operation returns no command", func(t *testing.T) {
		raw := commandFor("web", quotedPatch(`[{"op":"replace","path":"/spec/selector/app","value":"web"},{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"web"}]`))
		commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
		if err == nil || commands != nil {
			t.Fatalf("command with forbidden later operation accepted: commands=%#v err=%v", commands, err)
		}
	})

	t.Run("path isolation in both directions", func(t *testing.T) {
		for _, raw := range []string{
			`kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/replicas","value":3}]'`,
			`kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]'`,
			`kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"add","path":"/metadata/labels/app","value":"web"}]'`,
		} {
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err != nil || len(commands) != 1 {
				t.Fatalf("deployment command rejected: commands=%#v err=%v", commands, err)
			}
		}
		for _, path := range []string{
			"/spec/selector/app",
			"/spec/selector/app.kubernetes.io~1name",
		} {
			raw := `kubectl patch deployment demo -n {{namespace}} --type=json -p='[{"op":"replace","path":"` + path + `","value":"web"}]'`
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err == nil || commands != nil {
				t.Fatalf("deployment accepted Service path %q: commands=%#v err=%v", path, commands, err)
			}
		}
		for _, path := range []string{
			"/spec/template/spec/containers/0/name",
			"/spec/template/metadata/labels/app",
			"/spec/replicas",
			"/spec/selector/matchLabels/app",
		} {
			raw := commandFor("web", quotedPatch(`[{"op":"replace","path":"`+path+`","value":"web"}]`))
			commands, err := validateCommandTable([]string{"command", raw}, testCommandNamespace)
			if err == nil || commands != nil {
				t.Fatalf("service accepted Deployment path %q: commands=%#v err=%v", path, commands, err)
			}
		}
	})
}
