package wekacontainer

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/weka/go-steps-engine/lifecycle"
	"github.com/weka/go-steps-engine/throttling"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/controllers/resources"
	"github.com/weka/weka-operator/internal/services"
	"github.com/weka/weka-operator/internal/services/kubernetes"
)

var drainScheduling = services.SchedulingSettings{BackendsDrainAnnotation: consts.AnnotationDrainBackends}

func drainNode(value string) *v1.Node {
	node := nodeWithReady(v1.ConditionTrue)
	if value != "" {
		node.Annotations = map[string]string{consts.AnnotationDrainBackends: value}
	}
	return node
}

func drainContainer(name, mode string, mutate ...func(*weka.WekaContainer)) *weka.WekaContainer {
	c := &weka.WekaContainer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "weka", Labels: map[string]string{"weka.io/mode": mode}},
		Spec:       weka.WekaContainerSpec{Mode: mode, NodeAffinity: "node-1", State: weka.ContainerStateActive},
		Status:     weka.WekaContainerStatus{Status: weka.Running},
	}
	for _, m := range mutate {
		m(c)
	}
	return c
}

// deletingDraining is a joined container being deleted, so it has a deactivation to run.
func deletingDraining(draining bool) *weka.WekaContainer {
	return drainContainer("compute-1", weka.WekaContainerModeCompute, func(c *weka.WekaContainer) {
		id := 1
		c.Spec.State, c.Spec.Draining, c.Status.ClusterContainerID = weka.ContainerStateDeleting, draining, &id
	})
}

func drainPod(name string) *v1.Pod {
	return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "weka", Finalizers: []string{consts.WekaFinalizer}}}
}

func newDrainLoop(t *testing.T, node *v1.Node, container *weka.WekaContainer, objs ...client.Object) *containerReconcilerLoop {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, container)...).
		WithStatusSubresource(&weka.WekaContainer{}).
		WithIndex(&v1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*v1.Pod).Spec.NodeName} }).Build()
	loaded := &weka.WekaContainer{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(container), loaded); err != nil {
		t.Fatal(err)
	}
	return &containerReconcilerLoop{
		Client: c, KubeService: kubernetes.NewKubeService(c), container: loaded, node: node, scheduling: drainScheduling,
		Recorder: events.NewFakeRecorder(20), ThrottlingMap: throttling.NewSyncMapThrottler(),
	}
}

func storedContainer(t *testing.T, r *containerReconcilerLoop) *weka.WekaContainer {
	t.Helper()
	got := &weka.WekaContainer{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(r.container), got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSyncDraining(t *testing.T) {
	type state struct {
		draining, marked bool
		status           weka.ContainerStatus
	}
	running := state{status: weka.Running}
	drained := state{draining: true, marked: true, status: weka.Drained}
	manual := state{draining: true, status: weka.Drained}
	on := state{draining: true, marked: true, status: weka.Running}
	off := state{status: weka.PodNotRunning}

	for _, tc := range []struct {
		name       string
		annotation string
		disabled   bool
		deleting   bool
		from, want state
	}{
		{name: "absent leaves running", from: running, want: running},
		{name: "absent ends its own drain", from: drained, want: off},
		{name: "disabled ends its own drain", annotation: "true", disabled: true, from: drained, want: off},
		{name: "absent keeps a manual drain", from: manual, want: manual},
		{name: "true drains and marks", annotation: "true", from: running, want: on},
		{name: "true leaves a manual drain unmarked", annotation: "true", from: manual, want: manual},
		{name: "true keeps its own drain", annotation: "true", from: drained, want: drained},
		{name: "false ends its own drain", annotation: "false", from: drained, want: off},
		{name: "false ends a manual drain", annotation: "false", from: manual, want: off},
		{name: "false on running", annotation: "false", from: running, want: running},
		{name: "yes drains", annotation: "yes", from: running, want: on},
		{name: "0 ends its own drain", annotation: "0", from: drained, want: off},
		{name: "garbage keeps a drain", annotation: "maybe", from: drained, want: drained},
		{name: "garbage does not drain", annotation: "maybe", from: running, want: running},
		{name: "deleting, true drains", annotation: "true", deleting: true, from: running, want: on},
		{name: "deleting, false keeps", annotation: "false", deleting: true, from: drained, want: drained},
		{name: "deleting, absent keeps", deleting: true, from: drained, want: drained},
	} {
		t.Run(tc.name, func(t *testing.T) {
			container := drainContainer("compute-1", weka.WekaContainerModeCompute, func(c *weka.WekaContainer) {
				c.Spec.Draining, c.Status.Status = tc.from.draining, tc.from.status
				if tc.from.marked {
					c.Annotations = map[string]string{consts.AnnotationDrainingByNode: "true"}
				}
				if tc.deleting {
					c.Spec.State = weka.ContainerStateDeleting
				}
			})
			r := newDrainLoop(t, drainNode(tc.annotation), container)
			if tc.disabled {
				r.scheduling.BackendsDrainAnnotation = ""
			}
			if err := r.syncDraining(context.Background()); err != nil {
				t.Fatal(err)
			}
			for where, c := range map[string]*weka.WekaContainer{"stored": storedContainer(t, r), "in memory": r.container} {
				got := state{c.Spec.Draining, c.Annotations[consts.AnnotationDrainingByNode] == "true", c.Status.Status}
				if got != tc.want {
					t.Errorf("%s = %+v, want %+v", where, got, tc.want)
				}
			}
		})
	}
}

func TestDeletePodOnDrainSSDProxyWaitsForDrives(t *testing.T) {
	podOn := func(node, mode string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "other-cluster", Labels: map[string]string{"weka.io/mode": mode}},
			Spec:       v1.PodSpec{NodeName: node},
		}
	}
	terminating := podOn("node-1", weka.WekaContainerModeDrive)
	terminating.DeletionTimestamp, terminating.Finalizers = new(metav1.Now()), []string{consts.WekaFinalizer}

	for name, tc := range map[string]struct {
		other   *v1.Pod
		deleted bool
	}{
		"drive pod":                 {other: podOn("node-1", weka.WekaContainerModeDrive)},
		"terminating drive pod":     {other: terminating},
		"drive pod on another node": {other: podOn("node-2", weka.WekaContainerModeDrive), deleted: true},
		"compute pod":               {other: podOn("node-1", weka.WekaContainerModeCompute), deleted: true},
	} {
		t.Run(name, func(t *testing.T) {
			pod := drainPod("proxy")
			r := newDrainLoop(t, drainNode("true"), drainContainer("proxy", weka.WekaContainerModeSSDProxy), pod, tc.other)
			r.pod = pod
			var wait *lifecycle.WaitError
			if err := r.deletePodOnDrain(context.Background()); errors.As(err, &wait) != tc.deleted || (err != nil && wait == nil) {
				t.Fatalf("deletePodOnDrain() = %v", err)
			}
			got := &v1.Pod{}
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(pod), got); err != nil {
				t.Fatal(err)
			}
			if deleted := got.DeletionTimestamp != nil; deleted != tc.deleted {
				t.Errorf("proxy pod deleted = %v, want %v", deleted, tc.deleted)
			}
		})
	}
}

func TestImageUpdateSkippedWhileDraining(t *testing.T) {
	for _, draining := range []bool{false, true} {
		pod := drainPod("proxy")
		c := drainContainer("proxy", weka.WekaContainerModeSSDProxy)
		c.Spec.Draining = draining
		r := newDrainLoop(t, drainNode("true"), c, pod)
		r.pod = pod
		pass := predicatesPass(stepFor(t, "handleImageMismatch", ActiveStateFlow(r), r.handleImageMismatch))
		if pass == draining {
			t.Errorf("draining=%v: predicates pass = %v", draining, pass)
		}
	}
}

func TestDeletePodOnDrainKeepsFinalizer(t *testing.T) {
	pod := drainPod("compute-1")
	r := newDrainLoop(t, drainNode("true"), drainContainer("compute-1", weka.WekaContainerModeCompute), pod)
	r.pod = pod
	var wait *lifecycle.WaitError
	if err := r.deletePodOnDrain(context.Background()); !errors.As(err, &wait) {
		t.Fatalf("err = %v, want a WaitError", err)
	}
	got := &v1.Pod{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(pod), got); err != nil {
		t.Fatal(err)
	}
	if got.DeletionTimestamp == nil || !slices.Contains(got.Finalizers, consts.WekaFinalizer) {
		t.Errorf("deletionTimestamp = %v, finalizers = %v", got.DeletionTimestamp, got.Finalizers)
	}
}

// pickSteps returns the named steps of flow in the flow's own order, with their real predicates.
func pickSteps(t *testing.T, flow []lifecycle.Step, names ...string) []lifecycle.Step {
	t.Helper()
	var out []lifecycle.Step
	for _, step := range flow {
		if slices.Contains(names, step.GetName()) {
			out = append(out, step)
		}
	}
	if len(out) != len(names) {
		t.Fatalf("flow has %d of the steps %v", len(out), names)
	}
	return out
}

// A drained container on a cordoned node gets no pod although backends tolerate the cordon, until its drain
// ends; with the cordon not tolerated, the cordon gate keeps holding it.
func TestDrainedContainerPodRecreation(t *testing.T) {
	cordoned := func(value string) *v1.Node {
		node := drainNode(value)
		node.Spec.Unschedulable = true
		return node
	}

	for _, tc := range []struct {
		name     string
		lift     string
		tolerate bool
	}{
		{name: "annotation removed", tolerate: true},
		{name: "annotation false", lift: "false", tolerate: true},
		{name: "cordon not tolerated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDrainLoop(t, cordoned("true"), drainContainer("compute-1", weka.WekaContainerModeCompute))
			r.scheduling.BackendsTolerateCordon = tc.tolerate
			// EnsurePod runs only as far as its predicates: creating the pod needs discovery and exec
			steps := pickSteps(t, ActiveStateFlow(r), "SyncDraining", "DeletePodOnDrain", "HoldDrained", "EnsurePod")
			podCreations := 0
			steps[3].(*lifecycle.SimpleStep).Run = func(context.Context) error { podCreations++; return nil }
			pass := func() {
				t.Helper()
				engine := lifecycle.StepsEngine{
					StateKeeper: &lifecycle.K8sObject{Client: r.Client, Object: r.container, Conditions: &r.container.Status.Conditions},
					Throttler:   r.ThrottlingMap,
					Steps:       steps,
				}
				if err := engine.Run(context.Background()); err != nil {
					t.Fatal(err)
				}
			}

			for range 3 {
				pass()
			}
			if got := storedContainer(t, r); podCreations != 0 || got.Status.Status != weka.Drained || !got.Spec.Draining {
				t.Fatalf("drained: creations = %d, status = %s, draining = %v", podCreations, got.Status.Status, got.Spec.Draining)
			}

			r.node = cordoned(tc.lift)
			pass()
			got := storedContainer(t, r)
			if got.Spec.Draining || got.Status.Status != weka.PodNotRunning || podCreations != 1 {
				t.Fatalf("lifted: draining = %v, status = %s, creations = %d", got.Spec.Draining, got.Status.Status, podCreations)
			}

			var wait *lifecycle.WaitError
			if !tc.tolerate {
				if err := r.ensurePod(context.Background()); !errors.As(err, &wait) {
					t.Fatalf("ensurePod() = %v, want the cordon gate's WaitError", err)
				}
			} else if NodeIsUnschedulable(r.node) && !resources.ToleratesCordon(r.container, r.scheduling) {
				t.Fatal("the cordon gate would hold the pod")
			}
		})
	}
}

func TestEnsurePodOnDeletionSkippedWhileDraining(t *testing.T) {
	for _, draining := range []bool{false, true} {
		r := newDrainLoop(t, drainNode("true"), deletingDraining(draining))
		step := pickSteps(t, DeletingStateFlow(r), "ensurePodOnDeletion")[0].(*lifecycle.SimpleStep)
		pass := predicatesPass(step)
		if pass == draining {
			t.Errorf("draining=%v: predicates pass = %v", draining, pass)
		}
	}
}

// Deactivation can take hours: a drain stops the pod without waiting for it and without holding it back.
func TestStopPodOnDrainOfDeletingContainer(t *testing.T) {
	for _, draining := range []bool{false, true} {
		pod := drainPod("compute-1")
		node := drainNode("true")
		// an unreachable node ends the stop before the exec channel
		node.Status.Conditions = []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionUnknown}}
		r := newDrainLoop(t, node, deletingDraining(draining), pod)
		r.pod = pod
		deactivated := false
		steps := append(pickSteps(t, DeletingStateFlow(r), "StopPodOnDrain"), &lifecycle.SimpleStep{
			Name: "Deactivate",
			Run:  func(context.Context) error { deactivated = true; return nil },
		})
		engine := lifecycle.StepsEngine{Steps: steps}
		if err := engine.Run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !deactivated {
			t.Errorf("draining=%v: stopping the pod holds back the deactivation", draining)
		}
		err := r.Get(context.Background(), client.ObjectKeyFromObject(pod), &v1.Pod{})
		if client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
		if deleted := err != nil; deleted != draining {
			t.Errorf("draining=%v: pod deleted = %v", draining, deleted)
		}
	}
}

func TestHandlePodTerminationStatus(t *testing.T) {
	for draining, want := range map[bool]weka.ContainerStatus{false: weka.PodTerminating, true: weka.Draining} {
		// a NotReady node ends the pass before the exec channel
		r := newTerminationLoop(t, nodeWithReady(v1.ConditionFalse), func(c *weka.WekaContainer, _ *v1.Pod) {
			c.Spec.Draining = draining
		})
		var wait *lifecycle.WaitError
		if err := r.handlePodTermination(context.Background()); !errors.As(err, &wait) {
			t.Fatalf("handlePodTermination() = %v, want WaitError", err)
		}
		if got := storedContainer(t, r).Status.Status; got != want {
			t.Errorf("draining=%v: status = %s, want %s", draining, got, want)
		}
	}
}

func TestConstrainPickedPlacementExcludesDrainingNodes(t *testing.T) {
	node := func(name, value string) v1.Node {
		n := drainNode(value)
		n.Name = name
		return *n
	}
	r := &containerReconcilerLoop{
		container:   drainContainer("compute-1", weka.WekaContainerModeCompute),
		KubeService: &fakeNodeKubeService{nodes: []v1.Node{node("c", "true"), node("b", "false"), node("a", "true")}},
		scheduling:  drainScheduling,
	}
	zone := func(z string) v1.NodeSelectorTerm {
		return v1.NodeSelectorTerm{MatchExpressions: []v1.NodeSelectorRequirement{{Key: "zone", Operator: v1.NodeSelectorOpIn, Values: []string{z}}}}
	}
	pod := &v1.Pod{Spec: v1.PodSpec{Affinity: &v1.Affinity{NodeAffinity: &v1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{zone("1"), zone("2")}},
	}}}}
	if _, err := r.pickMatchingNode(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.constrainPickedPlacement(pod, "b")
	for _, term := range pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		var excluded []string
		for _, req := range term.MatchFields {
			if req.Key != "metadata.name" || req.Operator != v1.NodeSelectorOpNotIn || len(req.Values) != 1 {
				t.Fatalf("requirement = %+v", req)
			}
			excluded = append(excluded, req.Values[0])
		}
		if !slices.Equal(excluded, []string{"c", "a"}) {
			t.Errorf("excluded = %v, want [c a]", excluded)
		}
	}
}
