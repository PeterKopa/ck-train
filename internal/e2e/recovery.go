package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

type RecoveryReport struct {
	Cluster        ClusterReport     `json:"cluster"`
	Examples       []RecoveryExample `json:"examples,omitempty"`
	KubeconfigNote string            `json:"kubeconfigNote"`
	InspectNote    string            `json:"inspectNote"`
}

type RecoveryExample struct {
	FeatureURI       string   `json:"featureUri"`
	FeatureName      string   `json:"featureName"`
	Channel          string   `json:"channel"`
	ChallengeID      string   `json:"challengeId"`
	Namespace        string   `json:"namespace"`
	NamespaceUID     string   `json:"namespaceUid,omitempty"`
	DeletionState    string   `json:"deletionState"`
	Reproduce        string   `json:"reproduce"`
	InspectCommands  []string `json:"inspectCommands,omitempty"`
	UidCheckCommand  string   `json:"uidCheckCommand,omitempty"`
	CleanupHelper    string   `json:"cleanupHelper,omitempty"`
	Retained         bool     `json:"retained"`
	CleanupCondition string   `json:"cleanupCondition,omitempty"`
}

// CleanupRecoveryNamespace removes a retained namespace only when the server
// still reports the recorded UID. Deletion carries a UID precondition, NotFound
// is treated as an already-absent barrier, and a replacement UID is rejected as
// a conflict.
func CleanupRecoveryNamespace(ctx context.Context, client dynamic.Interface, namespace, uid string, timeout time.Duration) namespaceDeletion {
	result := namespaceDeletion{Attempted: true, State: namespaceDeletionRetained}
	if client == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(uid) == "" {
		result.Err = newNamespaceLifecycleError("incomplete", "namespace recovery ownership is incomplete", nil)
		return result
	}
	if err := validateFixtureNamespace(namespace); err != nil {
		result.Err = newNamespaceLifecycleError("incomplete", "namespace recovery name is invalid", nil)
		return result
	}
	return deleteOwnedNamespaceContext(ctx, newDynamicNamespaceClient(client), namespaceOwner{
		Name: namespace,
		UID:  types.UID(uid),
	}, namespaceCleanupOptions{
		Timeout:      timeout,
		PollInterval: 200 * time.Millisecond,
	})
}

const recoveryKubeconfigPlaceholder = `<private-kubeconfig>`

func safeRecoveryIdentifier(value string) string {
	sanitized := safeIdentifier(value)
	if sanitized == "redacted" && value != "" {
		return "redacted"
	}
	return sanitized
}

func BuildRecoveryReport(report Report) RecoveryReport {
	cluster := report.Cluster
	if cluster.Name == "" {
		cluster.Name = report.ClusterName
	}
	if cluster.Context == "" {
		cluster.Context = report.Context
	}
	if cluster.Ownership == "" {
		cluster.Ownership = report.Ownership
	}
	if cluster.ManualDeleteHint == "" {
		cluster.ManualDeleteHint = report.ManualDeleteHint
	}
	recovery := RecoveryReport{
		Cluster:        cluster,
		KubeconfigNote: "Create a fresh private kubeconfig (umask 077, mktemp directory, kind get kubeconfig --name " + safeRecoveryIdentifier(cluster.Name) + ", chmod 600) and pass --kubeconfig " + recoveryKubeconfigPlaceholder + " explicitly to every kubectl command.",
		InspectNote:    "Inspect the retained namespace before deleting anything; verify the namespace UID matches before issuing cleanup and use the UID precondition for automated deletion.",
	}
	for _, example := range report.Examples {
		if example.Passed && !example.DeletionAccepted && example.DeletionState == "" {
			continue
		}
		if example.Passed && example.DeletionState == namespaceDeletionConfirmed && example.DeletionAccepted {
			continue
		}
		if example.Passed && example.DeletionState == namespaceDeletionAlreadyAbsent {
			continue
		}
		namespace := safeRecoveryIdentifier(example.Namespace)
		uid := safeRecoveryIdentifier(example.NamespaceUID)
		entry := RecoveryExample{
			FeatureURI:    example.FeatureURI,
			FeatureName:   sanitizeText(example.FeatureName, 128),
			Channel:       sanitizeText(example.Channel, 32),
			ChallengeID:   safeRecoveryIdentifier(example.ChallengeID),
			Namespace:     namespace,
			NamespaceUID:  uid,
			DeletionState: sanitizeText(example.DeletionState, 64),
		}
		entry.Reproduce = fmt.Sprintf("Re-run the e2e suite for feature %s, channel %s, challenge %s; keep the namespace and inspect before cleanup.", sanitizeText(example.FeatureURI, 160), entry.Channel, entry.ChallengeID)
		if namespace != "redacted" && namespace != "" {
			entry.InspectCommands = []string{
				fmt.Sprintf("kubectl --kubeconfig %s -n %s get deployments,services,pods -o wide", recoveryKubeconfigPlaceholder, namespace),
				fmt.Sprintf("kubectl --kubeconfig %s -n %s get namespaces %s -o jsonpath='{.metadata.uid}'", recoveryKubeconfigPlaceholder, namespace, namespace),
			}
			if uid != "redacted" && uid != "" {
				entry.UidCheckCommand = fmt.Sprintf("kubectl --kubeconfig %s get namespace %s -o jsonpath='{.metadata.uid}' # must equal %s", recoveryKubeconfigPlaceholder, namespace, uid)
				entry.CleanupHelper = fmt.Sprintf("CleanupRecoveryNamespace(ctx, dynamicClient, %q, %q, timeout)", namespace, uid)
				entry.Retained = true
				entry.CleanupCondition = "Executable cleanup uses dynamic client Delete with metav1.Preconditions{UID: " + uid + "}, treats NotFound as already absent, rejects replacement UID conflicts, and polls with a bounded context."
			}
		}
		recovery.Examples = append(recovery.Examples, entry)
	}
	return recovery
}

func RenderRecoveryReport(report Report) string {
	recovery := BuildRecoveryReport(report)
	var builder strings.Builder
	builder.WriteString("Recovery guidance\n")
	builder.WriteString("cluster: " + safeRecoveryIdentifier(recovery.Cluster.Name) + "\n")
	builder.WriteString("context: " + safeRecoveryIdentifier(recovery.Cluster.Context) + "\n")
	builder.WriteString("ownership: " + sanitizeText(recovery.Cluster.Ownership, 64) + "\n")
	if recovery.Cluster.ManualDeleteHint != "" {
		builder.WriteString("manualKindDelete: " + sanitizeText(recovery.Cluster.ManualDeleteHint, 256) + "\n")
	}
	builder.WriteString("freshKubeconfig: " + recovery.KubeconfigNote + "\n")
	builder.WriteString("inspect: " + recovery.InspectNote + "\n")
	for _, example := range recovery.Examples {
		fmt.Fprintf(&builder, "example: channel=%s challenge=%s namespace=%s uid=%s deletionState=%s\n",
			example.Channel, example.ChallengeID, example.Namespace, example.NamespaceUID, example.DeletionState)
		builder.WriteString("  reproduce: " + example.Reproduce + "\n")
		for _, command := range example.InspectCommands {
			builder.WriteString("  inspect: " + command + "\n")
		}
		if example.UidCheckCommand != "" {
			builder.WriteString("  verifyUid: " + example.UidCheckCommand + "\n")
		}
		if example.CleanupHelper != "" {
			builder.WriteString("  cleanupHelper: " + example.CleanupHelper + "\n")
			builder.WriteString("  cleanupCondition: " + example.CleanupCondition + "\n")
		}
	}
	return strings.TrimRight(builder.String(), "\n")
}
