package operations

import (
	"context"
	"fmt"
	"strings"
	"time"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/pkg/util"
)

const (
	// Window in which a failed child sign operation stays inspectable before it is deleted and retried.
	childSignRetryBackoff = time.Minute
	// Kubernetes object names are capped at 63 characters; a hash replaces the tail of a longer one.
	maxChildOpNameLength = 63
)

// ChildSignState is the persisted progress of the child shared sign-drives operation, embedded in
// the per-item state of every operation that re-signs drives.
type ChildSignState struct {
	SignOp       string `json:"signOp,omitempty"`
	SignAttempts int    `json:"signAttempts,omitempty"`
	// SignDone latches once the child sign-drives operation reported Done while serials were still
	// missing from the shared-drives annotation; it blocks any recreate of that child.
	SignDone bool `json:"signDone,omitempty"`
	// SignFailedAt gives the failed child sign operation a window in which it stays inspectable
	// before it is deleted and retried.
	SignFailedAt *metav1.Time `json:"signFailedAt,omitempty"`
}

// childSignRequest names the drives to re-sign. The child operation is named after Owner and Key,
// so one owner can run one child per key (e.g. per drive container).
type childSignRequest struct {
	Client             client.Client
	Owner              client.Object
	Key                string
	Node               weka.NodeName
	Serials            []string
	SignOptions        *weka.SignOptions
	DriveTypeOverrides *weka.DriveTypeOverrides
}

// childSignResult is the outcome of one advanceChildSignOp cycle. Done means every serial is
// listed as shared. Otherwise Err (labelled by FailedAction, for parkItemOnErr) or Reason (for
// the park) explains the wait.
type childSignResult struct {
	Done         bool
	Reason       string
	FailedAction string
	Err          error
}

// advanceChildSignOp drives one cycle of re-signing req.Serials in shared mode through a child
// sign-drives operation: create it, wait on it, latch its Done and retry it after a failure. The
// serials must already be dropped from the node's exclusive bookkeeping, or the sign would skip
// them as already signed.
func advanceChildSignOp(ctx context.Context, req *childSignRequest, state *ChildSignState) childSignResult {
	// The node annotation, not the child operation, decides whether the re-sign already happened: a
	// completed child self-deletes after its deletionDelay, and reading its absence as "never
	// signed" would run another erasing sign over drives the replacement is already carving.
	missing, err := serialsMissingFromSharedDrives(ctx, req.Client, req.Node, req.Serials)
	if err != nil {
		return childSignResult{FailedAction: "verify the shared-drives annotation", Err: err}
	}
	if len(missing) == 0 {
		return childSignResult{Done: true}
	}

	namespace, err := util.GetPodNamespace()
	if err != nil {
		return childSignResult{FailedAction: "get operator namespace", Err: err}
	}
	name := childSignOpName(req.Owner.GetName(), req.Key)

	// Latched: a child that reported Done while these serials were still missing must never be
	// recreated, since the self-delete that follows Done would otherwise let the next cycle read its
	// absence as "never signed" and run another erasing sign over drives a later sign may already
	// have handed to somebody.
	if state.SignDone {
		return childSignResult{Reason: signDoneWithSerialsMissingReason(namespace, name, missing, req.Node)}
	}
	state.SignOp = name

	child := &weka.WekaManualOperation{}
	err = req.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, child)
	if apierrors.IsNotFound(err) {
		node := &corev1.Node{}
		if getErr := req.Client.Get(ctx, client.ObjectKey{Name: string(req.Node)}, node); getErr != nil {
			return childSignResult{FailedAction: "get the node", Err: getErr}
		}
		if createErr := req.Client.Create(ctx, buildChildSignOp(req, nodeHostname(node), namespace, name)); createErr != nil {
			return childSignResult{FailedAction: "create the shared sign-drives operation", Err: createErr}
		}
		state.SignAttempts++
		state.SignFailedAt = nil
		return childSignResult{Reason: fmt.Sprintf("created sign-drives operation %s/%s (attempt %d)", namespace, name, state.SignAttempts)}
	}
	if err != nil {
		return childSignResult{FailedAction: "get the shared sign-drives operation", Err: err}
	}

	switch child.Status.Status {
	case "Done":
		state.SignDone = true
		return childSignResult{Reason: signDoneWithSerialsMissingReason(namespace, name, missing, req.Node)}
	case "Failed":
		return retryFailedSignOp(ctx, req.Client, state, child)
	default:
		return childSignResult{Reason: fmt.Sprintf("waiting for sign-drives operation %s/%s (status %q)", namespace, name, child.Status.Status)}
	}
}

// signDoneWithSerialsMissingReason is the park reason when a child sign-drives operation reported
// Done but some of its serials never showed up as shared.
func signDoneWithSerialsMissingReason(namespace, name string, missing []string, node weka.NodeName) string {
	return fmt.Sprintf(
		"sign-drives %s/%s reported Done but serials %s are still absent from %s on node %s",
		namespace, name, strings.Join(missing, ", "), consts.AnnotationSharedDrives, node)
}

// retryFailedSignOp parks on the failure first, leaving the child inspectable, and only deletes it
// once the backoff has elapsed so the next cycle recreates it.
func retryFailedSignOp(ctx context.Context, c client.Client, state *ChildSignState, child *weka.WekaManualOperation) childSignResult {
	reason := fmt.Sprintf("sign-drives operation %s/%s failed: %s", child.Namespace, child.Name, child.Status.Result)
	if state.SignFailedAt == nil {
		now := metav1.Now()
		state.SignFailedAt = &now
		return childSignResult{Reason: reason}
	}
	if time.Since(state.SignFailedAt.Time) < childSignRetryBackoff {
		return childSignResult{Reason: reason}
	}
	if err := c.Delete(ctx, child); err != nil && !apierrors.IsNotFound(err) {
		return childSignResult{FailedAction: "delete the failed sign-drives operation", Err: err}
	}
	state.SignFailedAt = nil
	return childSignResult{Reason: reason}
}

// nodeHostname is the node's kubernetes.io/hostname label, which can differ from its name.
func nodeHostname(node *corev1.Node) string {
	if hostname := node.Labels[corev1.LabelHostname]; hostname != "" {
		return hostname
	}
	return node.Name
}

// buildChildSignOp targets exactly the serials in req, on exactly its node. allowEraseWekaPartitions
// is forced on: the drives still carry the old weka signature, which the proxy sign must overwrite.
func buildChildSignOp(req *childSignRequest, hostname, namespace, name string) *weka.WekaManualOperation {
	options := weka.SignOptions{}
	if req.SignOptions != nil {
		options = *req.SignOptions
	}
	options.AllowEraseWekaPartitions = true

	child := &weka.WekaManualOperation{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: weka.WekaManualOperationSpec{
			Action: weka.WekaManualOperationActionSignDrives,
			Payload: weka.ManualOperatorPayload{
				SignDrives: &weka.SignDrivesPayload{
					Type:               weka.SignDrivesTypeDeviceSerials,
					DeviceSerials:      append([]string(nil), req.Serials...),
					Shared:             true,
					NodeSelector:       map[string]string{corev1.LabelHostname: hostname},
					SignOptions:        &options,
					DriveTypeOverrides: req.DriveTypeOverrides,
				},
			},
		},
	}
	// The sign pod must schedule and pull wherever the parent's pods do.
	if parent, ok := req.Owner.(*weka.WekaManualOperation); ok {
		child.Spec.Tolerations = parent.Spec.Tolerations
		child.Spec.ImagePullSecret = parent.Spec.ImagePullSecret
		child.Spec.ServiceAccountName = parent.Spec.ServiceAccountName
	}
	// An owner reference is only valid within one namespace; when the campaign lives elsewhere the
	// child is tracked through ChildSignState.SignOp instead.
	if req.Owner.GetNamespace() == namespace {
		child.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(req.Owner, weka.GroupVersion.WithKind("WekaManualOperation"))}
	}
	return child
}

// childSignOpName is deterministic so a restarted operator finds the child it already created,
// hashing the tail when the composed name would exceed the object-name limit. The caller picks key so
// that no two items of one campaign share a child.
func childSignOpName(opName, key string) string {
	name := fmt.Sprintf("%s-sign-%s", opName, key)
	if len(name) <= maxChildOpNameLength {
		return name
	}
	suffix := "-" + util.GetHash(name, 8)
	cut := name[:maxChildOpNameLength-len(suffix)]
	// A node-name key is often an FQDN: a cut ending in "." or ".-" would leave an invalid DNS label.
	// Any other cut is kept as is, so names of children created by earlier versions stay the same.
	if strings.HasSuffix(strings.TrimRight(cut, "-"), ".") {
		cut = strings.TrimRight(cut, ".-")
	}
	return cut + suffix
}
