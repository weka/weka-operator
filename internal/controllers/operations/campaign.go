package operations

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/pkg/errors"
	"github.com/weka/go-steps-engine/lifecycle"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/weka/weka-operator/pkg/util"
)

// Shared core of the node-by-node manual operations (rotate-ssdproxy, migrate-to-drive-sharing):
// the persisted campaign state shapes, parking/warning, terminal failure and cross-campaign
// exclusion. What differs per operation (Plan, the per-item phase machine, gates, event reasons)
// stays in the operation. The state types are JSON-marshaled into status.result; embedded structs
// flatten, so their keys are the same as if the fields were declared inline.

// Item phases for CampaignItem.Phase. There is deliberately no Failed phase: an item that cannot
// complete parks indefinitely rather than failing the campaign.
const (
	CampaignPhasePending  = "Pending"
	CampaignPhaseInFlight = "InFlight"
	CampaignPhaseDone     = "Done"
	CampaignPhaseSkipped  = "Skipped"
)

const (
	campaignWaitDuration = 15 * time.Second

	// Two independent warning signals: "blocked" (Pending, gate refused — zero tenant impact) warns
	// later and repeats less often than "stuck" (InFlight, already disrupted).
	campaignBlockedWarnThreshold = 15 * time.Minute
	campaignBlockedWarnRepeat    = 30 * time.Minute
	campaignStuckWarnThreshold   = 5 * time.Minute
	campaignStuckWarnRepeat      = 10 * time.Minute
	// Must stay wider than campaignWaitDuration or a reconcile tick can step over the boundary.
	campaignParkedWarnWindow = 30 * time.Second
)

// CampaignStatus is the campaign-scope part of a result: the last transient error and when the
// campaign first parked.
type CampaignStatus struct {
	Err string `json:"err,omitempty"`
	// BlockedSince is when Plan first parked at campaign scope; stamped once, cleared on next success.
	BlockedSince *metav1.Time `json:"blockedSince,omitempty"`
}

// CampaignItem is the progress every per-node or per-container state shares.
type CampaignItem struct {
	Phase     string       `json:"phase"` // Pending | InFlight | Done | Skipped
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// BlockedSince is when the gate first refused this item while it was still Pending.
	BlockedSince *metav1.Time `json:"blockedSince,omitempty"`
	// Reason is refreshed every cycle so a stale reason never masks a changed situation.
	Reason string `json:"reason,omitempty"`
}

// campaignItem lets the generic helpers below reach the embedded CampaignItem of any state type.
func (i *CampaignItem) campaignItem() *CampaignItem { return i }

type campaignItemPtr[T any] interface {
	*T
	campaignItem() *CampaignItem
}

func indexOfPhase[T any, P campaignItemPtr[T]](items []T, phase string) int {
	for i := range items {
		if P(&items[i]).campaignItem().Phase == phase {
			return i
		}
	}
	return -1
}

func countDoneOrSkipped[T any, P campaignItemPtr[T]](items []T) int {
	n := 0
	for i := range items {
		phase := P(&items[i]).campaignItem().Phase
		if phase == CampaignPhaseDone || phase == CampaignPhaseSkipped {
			n++
		}
	}
	return n
}

// Campaign is embedded by each campaign operation and carries what they share: the owner, the
// recorder and the status callbacks.
type Campaign struct {
	mgr      ctrl.Manager
	ownerRef client.Object
	recorder events.EventRecorder

	// progressCallback persists the current result without completing; required since a campaign
	// parks rather than finishing on every non-terminal step.
	progressCallback lifecycle.StepFunc
	// successCallback writes the final result and marks the owner Done.
	successCallback lifecycle.StepFunc
	// failureCallback writes the current result and marks the owner Failed, for terminal errors.
	failureCallback lifecycle.StepFunc
}

// campaignSpec is what an operation tells the shared parking and warning code about itself.
type campaignSpec struct {
	// action is the event action recorded on every event.
	action string
	// progressName completes "failed to persist <progressName> progress".
	progressName string
	// blocked and stalled are the item warnings: parked while Pending, parked while InFlight.
	blocked, stalled parkedWarnSignal
	// campaignWarning picks the signal and message for a campaign-scope park, which has no item to
	// attach to but may find one already InFlight.
	campaignWarning func(elapsed time.Duration, reason string) (signal parkedWarnSignal, message string)
}

// parkedWarnSignal describes one throttled parked-state warning. Signals differ only in which
// timestamp they measure from, how urgent they are, and what they say — so they are a table, not
// separate code paths.
type parkedWarnSignal struct {
	eventReason string
	// description completes "Node X has been <description> for 5m: <reason>".
	description string
	threshold   time.Duration
	repeat      time.Duration
}

// shouldWarn reports whether the Warning event should fire this cycle, purely from elapsed time
// (no persisted "last warned at"): fires once elapsed crosses threshold, then every repeat after.
func (s parkedWarnSignal) shouldWarn(elapsed time.Duration) bool {
	if elapsed < s.threshold {
		return false
	}
	return (elapsed-s.threshold)%s.repeat < campaignParkedWarnWindow
}

// Steps is the step list every campaign runs: skip once the owner is terminal, plan, advance one
// item, finalize.
func (c *Campaign) Steps(plan, advance, finalize lifecycle.StepFunc) []lifecycle.Step {
	return []lifecycle.Step{
		// Skip re-entering the state machine once the owner is terminal. Without this a Failed
		// campaign would re-enter Plan -> failTerminally every ~15s forever.
		&lifecycle.SimpleStep{
			Name:            "SkipIfTerminal",
			Run:             func(context.Context) error { return nil },
			Predicates:      lifecycle.Predicates{func() bool { return ownerDone(c.ownerRef) || ownerFailed(c.ownerRef) }},
			FinishOnSuccess: true,
		},
		&lifecycle.SimpleStep{Name: "Plan", Run: plan},
		&lifecycle.SimpleStep{Name: "AdvanceOne", Run: advance},
		&lifecycle.SimpleStep{
			Name:       "Finalize",
			Run:        finalize,
			Predicates: lifecycle.Predicates{func() bool { return c.successCallback != nil }},
		},
	}
}

// persistProgress writes the current result to the owner status via progressCallback.
func (c *Campaign) persistProgress(ctx context.Context, progressName string) error {
	if c.progressCallback == nil {
		return nil
	}
	if err := c.progressCallback(ctx); err != nil {
		return errors.Wrapf(err, "failed to persist %s progress", progressName)
	}
	return nil
}

// parkItem persists the current result and requeues via WaitErrorWithDuration, never marking
// anything Failed. Stamps BlockedSince the first time a still-Pending item parks (never refreshed,
// so elapsed keeps one stable origin) and emits a throttled Warning event. subject names the item
// in that event. Observability only.
func (c *Campaign) parkItem(ctx context.Context, spec *campaignSpec, item *CampaignItem, subject string) error {
	if item.Phase == CampaignPhasePending {
		if item.BlockedSince == nil {
			now := metav1.Now()
			item.BlockedSince = &now
		}
		c.maybeWarnParked(spec, subject, item.BlockedSince, spec.blocked, item.Reason)
	} else {
		c.maybeWarnParked(spec, subject, item.StartedAt, spec.stalled, item.Reason)
	}
	if err := c.persistProgress(ctx, spec.progressName); err != nil {
		return err
	}
	return lifecycle.NewWaitErrorWithDuration(errors.New(item.Reason), campaignWaitDuration)
}

// parkItemOnErr records "failed to <action>: <err>" as the item's reason and parks — every
// infrastructure failure in a state machine funnels through here rather than failing the campaign.
func (c *Campaign) parkItemOnErr(ctx context.Context, spec *campaignSpec, item *CampaignItem, subject, action string, err error) error {
	item.Reason = fmt.Sprintf("failed to %s: %v", action, err)
	return c.parkItem(ctx, spec, item, subject)
}

// maybeWarnParked emits signal's throttled Warning event if the item has been parked (measured
// from since) long enough to warrant it. Pure observability — must never influence control flow.
func (c *Campaign) maybeWarnParked(spec *campaignSpec, subject string, since *metav1.Time, signal parkedWarnSignal, reason string) {
	if since == nil {
		return
	}
	elapsed := time.Since(since.Time)
	if !signal.shouldWarn(elapsed) {
		return
	}
	// Rounded to minutes, not seconds: two consecutive ticks can land in the same warn window and
	// each independently decide to warn — matching messages let the event recorder aggregate them
	// into one event instead of two. Don't narrow the window instead; a delayed tick could miss it.
	util.RecordEvent(c.recorder, c.ownerRef, corev1.EventTypeWarning, signal.eventReason, spec.action,
		fmt.Sprintf("Node %s has been %s for %s: %s", subject, signal.description, elapsed.Round(time.Minute), reason))
}

// maybeWarnParkedCampaign is maybeWarnParked's campaign-scoped sibling, keyed on the campaign's own
// BlockedSince since a campaign-scope park has no item to attach to.
func (c *Campaign) maybeWarnParkedCampaign(spec *campaignSpec, status *CampaignStatus, reason string) {
	if status.BlockedSince == nil {
		return
	}
	elapsed := time.Since(status.BlockedSince.Time)
	signal, message := spec.campaignWarning(elapsed, reason)
	if !signal.shouldWarn(elapsed) {
		return
	}
	util.RecordEvent(c.recorder, c.ownerRef, corev1.EventTypeWarning, signal.eventReason, spec.action, message)
}

// failCampaign records err, marks the owner Failed, and returns a WaitError so the engine requeues
// instead of hot-looping. Reserved for errors that cannot clear on their own. onFirstFail, if set,
// runs once, right before the owner is marked Failed.
func (c *Campaign) failCampaign(ctx context.Context, status *CampaignStatus, err error, onFirstFail func()) error {
	status.Err = err.Error()
	if c.failureCallback != nil && !ownerFailed(c.ownerRef) {
		// Guarded so a permanently-misconfigured campaign rewrites its status once, not every ~15s tick.
		if onFirstFail != nil {
			onFirstFail()
		}
		c.failureCallback(ctx) //nolint:errcheck // callback error is informational; returning primary error
	}
	return lifecycle.NewWaitErrorWithDuration(err, campaignWaitDuration)
}

// parkCampaign records a transient Plan failure and requeues, leaving the owner Running (a
// resolvable condition, not Failed). Stamps BlockedSince on first park (one stable origin, like
// parkItem's) and emits the throttled campaign-scoped Warning.
func (c *Campaign) parkCampaign(ctx context.Context, spec *campaignSpec, status *CampaignStatus, err error) error {
	status.Err = err.Error()
	if status.BlockedSince == nil {
		now := metav1.Now()
		status.BlockedSince = &now
	}
	c.maybeWarnParkedCampaign(spec, status, err.Error())
	if perr := c.persistProgress(ctx, spec.progressName); perr != nil {
		return perr
	}
	return lifecycle.NewWaitErrorWithDuration(err, campaignWaitDuration)
}

// proxyCampaignActions are the campaigns that disrupt ssdproxies node by node. They exclude each
// other: two of them could take down the same node, or one could undo what another just flipped.
var proxyCampaignActions = []weka.WekaManualOperationAction{
	weka.WekaManualOperationActionRotateSsdProxy,
	weka.WekaManualOperationActionMigrateToDriveSharing,
	weka.WekaManualOperationActionMigrateToSsdProxyV2,
}

// refuseIfCampaignRunning enforces cross-campaign exclusion: at most one non-terminal proxy
// campaign (proxyCampaignActions) may exist. Both sides refuse rather than picking a winner — see
// doc/operator/operations/rotate-ssdproxy.md for why. Callers skip it while they have an item
// InFlight: that item is already disrupted, and only finishing it makes the node whole again.
func refuseIfCampaignRunning(ctx context.Context, mgr ctrl.Manager, owner client.Object) error {
	// Uncached read: a second campaign created moments ago must never be missed due to cache lag,
	// mirroring buildClaimedSet/buildLiveClusterGUIDs in stale_virtual_drives.go.
	var list weka.WekaManualOperationList
	if err := mgr.GetAPIReader().List(ctx, &list); err != nil {
		return errors.Wrap(err, "failed to list WekaManualOperations for cross-campaign exclusion")
	}

	for i := range list.Items {
		other := &list.Items[i]
		if other.UID == owner.GetUID() {
			continue
		}
		if !slices.Contains(proxyCampaignActions, other.Spec.Action) {
			continue
		}
		// A terminal (Done/Failed) or deleting campaign is safely ignored; everything else is a
		// contender, including status "" — a campaign created moments ago, before its first status write.
		if ownerDone(other) || ownerFailed(other) || other.DeletionTimestamp != nil {
			continue
		}
		return fmt.Errorf(
			"another %s operation (%s/%s) exists and has not finished; only one may run "+
				"at a time — delete one of them to continue",
			other.Spec.Action, other.Namespace, other.Name,
		)
	}
	return nil
}
