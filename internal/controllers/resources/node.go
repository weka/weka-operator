package resources

import (
	"slices"
	"strings"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"

	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/kubernetes"
	"github.com/weka/weka-operator/pkg/util"
)

// NodeIsReady reports whether node carries a NodeReady=True condition. A node that has not reported a
// NodeReady condition at all (nil node, or the condition simply absent) reads as NOT ready — it has not
// yet told us it can run pods, so it is not a safe placement target.
func NodeIsReady(node *v1.Node) bool {
	if node == nil {
		return false
	}
	isNodeReady := false
	for _, condition := range node.Status.Conditions {
		if condition.Type == v1.NodeReady && condition.Status == v1.ConditionTrue {
			isNodeReady = true
			break
		}
	}
	return isNodeReady
}

// NodeIneligibleReason reports why a node cannot host a new weka pod right now — cordoned, not ready, or
// carrying a taint outside tolerations — or "" when the node is a valid placement candidate. This is the
// single predicate for "can this node receive a new pod": every caller across the operator and CLI that
// needs this check goes through it, so the classifications can never quietly diverge between call sites.
//
// A cordon is answered only by a toleration naming the cordon key (see tolerationsCoverCordon), which is
// what the opt-in in cordonTolerantModes grants; a keyless catch-all cannot clear it. It is checked ahead
// of the node's other taints, and against nodeIsCordoned rather than the taint list, so that neither the
// NoSchedule expansion some modes carry nor a cordon set by the flag alone lets it pass unnoticed. It
// keeps a reason of its own because "untolerated taint" would send a reader hunting for a custom taint
// that isn't there.
func NodeIneligibleReason(node *v1.Node, tolerations []v1.Toleration) string {
	if node == nil {
		return "not ready"
	}
	if !NodeIsReady(node) {
		return "not ready"
	}
	if nodeIsCordoned(node) && !tolerationsCoverCordon(tolerations) {
		return "cordoned"
	}
	if !util.CheckTolerations(node.Spec.Taints, tolerations, nil) {
		return "untolerated taint"
	}
	return ""
}

// NodeDrainsBackends reports whether node's drain annotation asks for backends to leave it.
func NodeDrainsBackends(node *v1.Node, scheduling services.SchedulingSettings) bool {
	if node == nil || scheduling.BackendsDrainAnnotation == "" {
		return false
	}
	drain, _ := ParseDrainAnnotation(node.Annotations[scheduling.BackendsDrainAnnotation])
	return drain
}

// ParseDrainAnnotation reads the value of a node's drain annotation, in any letter case.
func ParseDrainAnnotation(value string) (drain, valid bool) {
	switch strings.ToLower(value) {
	case "true", "1", "yes":
		return true, true
	case "false", "0", "no":
		return false, true
	}
	return false, false
}

// BackendIneligibleReason is NodeIneligibleReason for a new backend, which also stays off a node that drains them.
func BackendIneligibleReason(node *v1.Node, tolerations []v1.Toleration, scheduling services.SchedulingSettings) string {
	if reason := NodeIneligibleReason(node, tolerations); reason != "" {
		return reason
	}
	if NodeDrainsBackends(node, scheduling) {
		return "draining backends"
	}
	return ""
}

// nodeIsCordoned reads Unschedulable as well as the taint: kubectl sets both, but a node carrying only
// the flag must not read as a valid placement target.
func nodeIsCordoned(node *v1.Node) bool {
	return node.Spec.Unschedulable ||
		slices.ContainsFunc(node.Spec.Taints, func(t v1.Taint) bool { return t.Key == CordonTaintKey })
}

// SplitMatchingNodes keeps the nodes (already listed by the container's nodeSelector) that satisfy its
// Spec.Affinity and splits them by NodeIneligibleReason under its pod tolerations. A backend container
// also treats a node that drains backends as ineligible.
func SplitMatchingNodes(nodes []v1.Node, container *weka.WekaContainer, scheduling services.SchedulingSettings) (eligible []v1.Node, ineligible []string) {
	tolerations := GetWekaPodTolerations(container, scheduling)
	ineligibleReason := func(node *v1.Node) string {
		if IsClusterBackend(container) {
			return BackendIneligibleReason(node, tolerations, scheduling)
		}
		return NodeIneligibleReason(node, tolerations)
	}
	for i := range nodes {
		switch {
		case container.Spec.Affinity != nil && !kubernetes.NodeSatisfiesAffinity(&nodes[i], container.Spec.Affinity):
		case ineligibleReason(&nodes[i]) == "":
			eligible = append(eligible, nodes[i])
		default:
			ineligible = append(ineligible, nodes[i].Name)
		}
	}
	return eligible, ineligible
}
