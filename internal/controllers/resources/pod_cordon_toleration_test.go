package resources

import (
	"fmt"
	"slices"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"

	"github.com/weka/weka-operator/internal/config"
	"github.com/weka/weka-operator/internal/services"
)

// TestCordonToleration pins which modes may run on a cordoned node once the configuration policy opts
// in: the client and the node-local pods it depends on, so a node cordoned pending validation can still
// pass a storage health check; never backends. With the setting off only discovery tolerates it. Both settings
// of the skip* flags are covered because neither may switch the cordon toleration off — a deployment
// running with skipClientNoScheduleToleration still needs it once opted in.
func TestCordonToleration(t *testing.T) {
	cases := []struct {
		name string
		mode string
		// wantOptedIn is the expectation with scheduling.tolerateCordon enabled; with it disabled only
		// the always modes tolerate the cordon.
		wantOptedIn bool
		always      bool
	}{
		{name: "client", mode: weka.WekaContainerModeClient, wantOptedIn: true},
		{name: "drivers-loader", mode: weka.WekaContainerModeDriversLoader, wantOptedIn: true},
		{name: "drivers-dist", mode: weka.WekaContainerModeDriversDist, wantOptedIn: true},
		{name: "drivers-builder", mode: weka.WekaContainerModeDriversBuilder, wantOptedIn: true},
		{name: "discovery", mode: weka.WekaContainerModeDiscovery, wantOptedIn: true, always: true},
		{name: "adhoc-op", mode: weka.WekaContainerModeAdhocOp, wantOptedIn: true},
		{name: "adhoc-op-with-container", mode: weka.WekaContainerModeAdhocOpWC, wantOptedIn: true},
		{name: "drive", mode: weka.WekaContainerModeDrive, wantOptedIn: false},
		{name: "compute", mode: weka.WekaContainerModeCompute, wantOptedIn: false},
	}

	for _, tolerateCordon := range []bool{false, true} {
		for _, skipNoSchedule := range []bool{false, true} {
			for _, tc := range cases {
				name := fmt.Sprintf("%s/tolerateCordon=%v/skipNoSchedule=%v", tc.name, tolerateCordon, skipNoSchedule)
				t.Run(name, func(t *testing.T) {
					origClient := config.Config.SkipClientNoScheduleToleration
					origAux := config.Config.SkipAuxNoScheduleToleration
					config.Config.SkipClientNoScheduleToleration = skipNoSchedule
					config.Config.SkipAuxNoScheduleToleration = skipNoSchedule
					defer func() {
						config.Config.SkipClientNoScheduleToleration = origClient
						config.Config.SkipAuxNoScheduleToleration = origAux
					}()

					want := tc.always || (tolerateCordon && tc.wantOptedIn)
					container := &weka.WekaContainer{Spec: weka.WekaContainerSpec{Mode: tc.mode}}
					scheduling := services.SchedulingSettings{TolerateCordon: tolerateCordon}
					if got := ToleratesCordon(container, scheduling); got != want {
						t.Errorf("ToleratesCordon(%s, %v) = %v, want %v", tc.mode, tolerateCordon, got, want)
					}

					// ToleratesCordon answers from the policy and the mode; GetWekaPodTolerations
					// decides separately whether to put the toleration on the pod. Nothing but this
					// assertion keeps the two conditions in step, and a drift between them creates a
					// pod the operator believes may run on a cordoned node but the scheduler rejects.
					hasToleration := slices.Contains(GetWekaPodTolerations(container, scheduling), GetUnschedulableToleration())
					if hasToleration != want {
						t.Errorf("GetWekaPodTolerations(%s, %v) carries cordon toleration = %v, want %v (must agree with ToleratesCordon)",
							tc.mode, tolerateCordon, hasToleration, want)
					}

					// tolerationsCoverCordon is what NodeIneligibleReason asks, so this is the
					// assertion that keeps the planners and pod creation from reaching opposite
					// conclusions about the same node.
					if covers := tolerationsCoverCordon(GetWekaPodTolerations(container, scheduling)); covers != want {
						t.Errorf("tolerationsCoverCordon(GetWekaPodTolerations(%s, %v)) = %v, want %v (must agree with ToleratesCordon)",
							tc.mode, tolerateCordon, covers, want)
					}
				})
			}
		}
	}
}

// TestCordonTolerationIgnoresContainerTolerations pins that the opt-in cannot be granted sideways. A
// cluster-wide catch-all lands on every container's spec, and a keyless Operator=Exists tolerates the
// cordon taint like any other NoSchedule taint — so answering from the pod's own tolerations would put
// backends on cordoned nodes, which cordonTolerantModes exists to prevent. An explicitly keyed cordon
// toleration is covered too: on a backend the mode decides, not the toleration.
func TestCordonTolerationIgnoresContainerTolerations(t *testing.T) {
	tolerations := []struct {
		name string
		tol  corev1.Toleration
	}{
		{name: "keyless-exists", tol: corev1.Toleration{Operator: corev1.TolerationOpExists}},
		{name: "keyless-exists-noschedule", tol: corev1.Toleration{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		{name: "explicit-cordon-toleration", tol: GetUnschedulableToleration()},
	}

	for _, mode := range []string{weka.WekaContainerModeDrive, weka.WekaContainerModeCompute} {
		for _, tt := range tolerations {
			t.Run(fmt.Sprintf("%s/%s", mode, tt.name), func(t *testing.T) {
				container := &weka.WekaContainer{Spec: weka.WekaContainerSpec{
					Mode:        mode,
					Tolerations: []corev1.Toleration{tt.tol},
				}}
				if ToleratesCordon(container, services.SchedulingSettings{TolerateCordon: true}) {
					t.Errorf("backend mode %s must not tolerate the cordon through its own tolerations", mode)
				}
			})
		}
	}
}

// TestCordonDecisionsAgree is the regression guard for the two cordon answers drifting apart. The
// planners ask tolerationsCoverCordon (through NodeIneligibleReason) while pod creation asks
// ToleratesCordon; when they disagree the planner picks a node ensurePod then refuses, and the container
// retries against that placement for as long as the node stays cordoned. A cordon toleration written
// into a spec by hand is the case that splits them, so it is crossed into every cell here.
func TestCordonDecisionsAgree(t *testing.T) {
	modes := []string{
		weka.WekaContainerModeClient,
		weka.WekaContainerModeDriversLoader,
		weka.WekaContainerModeDriversDist,
		weka.WekaContainerModeDriversBuilder,
		weka.WekaContainerModeDiscovery,
		weka.WekaContainerModeAdhocOp,
		weka.WekaContainerModeAdhocOpWC,
		weka.WekaContainerModeDrive,
		weka.WekaContainerModeCompute,
	}
	userTolerations := []struct {
		name string
		tols []corev1.Toleration
	}{
		{name: "no-user-tolerations"},
		{name: "user-cordon-toleration", tols: []corev1.Toleration{GetUnschedulableToleration()}},
		{name: "user-keyless-catch-all", tols: []corev1.Toleration{{Operator: corev1.TolerationOpExists}}},
		{name: "user-unrelated-toleration", tols: []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}}},
	}

	for _, tolerateCordon := range []bool{false, true} {
		for _, mode := range modes {
			for _, ut := range userTolerations {
				t.Run(fmt.Sprintf("%s/tolerateCordon=%v/%s", mode, tolerateCordon, ut.name), func(t *testing.T) {
					container := &weka.WekaContainer{Spec: weka.WekaContainerSpec{Mode: mode, Tolerations: ut.tols}}
					scheduling := services.SchedulingSettings{TolerateCordon: tolerateCordon}

					tolerates := ToleratesCordon(container, scheduling)
					covers := tolerationsCoverCordon(GetWekaPodTolerations(container, scheduling))
					if tolerates != covers {
						t.Errorf("ToleratesCordon = %v but tolerationsCoverCordon(GetWekaPodTolerations) = %v", tolerates, covers)
					}

					node := readyNode("n1")
					node.Spec.Unschedulable = true
					reason := NodeIneligibleReason(node, GetWekaPodTolerations(container, scheduling))
					wantEligible := tolerates
					if gotEligible := reason == ""; gotEligible != wantEligible {
						t.Errorf("NodeIneligibleReason on cordoned node = %q (eligible=%v), want eligible=%v",
							reason, gotEligible, wantEligible)
					}
				})
			}
		}
	}
}

// TestClusterTolerationsNeverCoverCordon pins the planner side of the same agreement. The capacity and
// daemonset planners read GetWekaPodTolerationsForCluster, which is faithful for drive and compute only —
// modes that never tolerate a cordon — so a cordon key reaching it from the cluster spec would have them
// plan backends onto nodes pod creation rejects. Both user routes are covered: ExpandTolerations turns
// each string in Spec.Tolerations into a NoSchedule *and* a NoExecute toleration, and RawTolerations is
// copied through verbatim.
func TestClusterTolerationsNeverCoverCordon(t *testing.T) {
	clusters := []struct {
		name    string
		cluster *weka.WekaCluster
	}{
		{
			name:    "via-tolerations-string-list",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{Tolerations: []string{CordonTaintKey}}},
		},
		{
			name:    "via-raw-tolerations",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{RawTolerations: []corev1.Toleration{GetUnschedulableToleration()}}},
		},
		{
			name: "via-both",
			cluster: &weka.WekaCluster{Spec: weka.WekaClusterSpec{
				Tolerations:    []string{CordonTaintKey},
				RawTolerations: []corev1.Toleration{GetUnschedulableToleration()},
			}},
		},
	}

	for _, tc := range clusters {
		t.Run(tc.name, func(t *testing.T) {
			tolerations := GetWekaPodTolerationsForCluster(tc.cluster, services.SchedulingSettings{TolerateCordon: true, ClientsTolerateAll: true})
			for _, tol := range tolerations {
				if tol.Key == CordonTaintKey {
					t.Errorf("cluster tolerations must not carry the cordon key, found %+v", tol)
				}
			}
			if tolerationsCoverCordon(tolerations) {
				t.Error("GetWekaPodTolerationsForCluster must never cover a cordon: drive and compute are not cordon-tolerant")
			}

			node := readyNode("n1")
			node.Spec.Unschedulable = true
			if reason := NodeIneligibleReason(node, tolerations); reason != "cordoned" {
				t.Errorf("NodeIneligibleReason on cordoned node = %q, want %q", reason, "cordoned")
			}
		})
	}
}

// TestUnhealthyTolerationsExcludeCordon guards the reason the cordon toleration lives on its own: the
// unschedulable taint is only ever applied with NoSchedule, so listing it among the NoExecute
// node-health tolerations matched nothing, and SkipUnhealthyToleration must not reach it.
func TestUnhealthyTolerationsExcludeCordon(t *testing.T) {
	for _, tol := range getUnhealthyTolerations() {
		if tol.Key == CordonTaintKey {
			t.Errorf("cordon toleration must not be in getUnhealthyTolerations, found %+v", tol)
		}
	}

	orig := config.Config.SkipUnhealthyToleration
	config.Config.SkipUnhealthyToleration = true
	defer func() { config.Config.SkipUnhealthyToleration = orig }()

	container := &weka.WekaContainer{Spec: weka.WekaContainerSpec{Mode: weka.WekaContainerModeClient}}
	if !ToleratesCordon(container, services.SchedulingSettings{TolerateCordon: true}) {
		t.Error("client must tolerate cordon with SkipUnhealthyToleration=true")
	}
}

// TestClientsTolerateAll pins which pods get operator: Exists from scheduling.clientsTolerateAll: the
// client lifecycle by mode, minus the adhoc ops that run drive signing/discovery or kernelize on
// backends. Every client-lifecycle mode also gets the cordon bypass; tolerateCordon alone never adds Exists.
func TestClientsTolerateAll(t *testing.T) {
	pod := func(mode string, instr weka.InstructionType) *weka.WekaContainer {
		c := &weka.WekaContainer{Spec: weka.WekaContainerSpec{Mode: mode}}
		if instr != "" {
			c.Spec.Instructions = &weka.Instructions{Type: instr}
		}
		return c
	}
	cases := []struct {
		name       string
		container  *weka.WekaContainer
		wantAll    bool
		wantCordon bool
	}{
		{"client", pod(weka.WekaContainerModeClient, ""), true, true},
		{"drivers-loader", pod(weka.WekaContainerModeDriversLoader, ""), true, true},
		{"drivers-dist", pod(weka.WekaContainerModeDriversDist, ""), true, true},
		{"drivers-builder", pod(weka.WekaContainerModeDriversBuilder, ""), true, true},
		{"discovery", pod(weka.WekaContainerModeDiscovery, ""), true, true},
		{"umount", pod(weka.WekaContainerModeAdhocOp, weka.InstructionTypeUmount), true, true},
		{"feature-flags", pod(weka.WekaContainerModeAdhocOpWC, weka.InstructionTypeFeatureFlagsUpdate), true, true},
		{"ensure-nics", pod(weka.WekaContainerModeAdhocOpWC, weka.InstructionTypeEnsureNICs), true, true},
		{"sign-drives", pod(weka.WekaContainerModeAdhocOp, weka.InstructionTypeSignDrives), false, false},
		{"force-resign-drives", pod(weka.WekaContainerModeAdhocOp, weka.InstructionTypeForceResignDrives), false, true},
		{"discover-drives", pod(weka.WekaContainerModeAdhocOp, weka.InstructionTypeDiscoverDrives), false, false},
		{"kernelize", pod(weka.WekaContainerModeAdhocOp, weka.InstructionTypeKernelize), false, false},
		{"drive", pod(weka.WekaContainerModeDrive, ""), false, false},
		{"compute", pod(weka.WekaContainerModeCompute, ""), false, false},
	}
	exists := corev1.Toleration{Operator: corev1.TolerationOpExists}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			on := GetWekaPodTolerations(tc.container, services.SchedulingSettings{ClientsTolerateAll: true})
			if got := slices.Contains(on, exists); got != tc.wantAll {
				t.Errorf("has Exists = %v, want %v", got, tc.wantAll)
			}
			if got := tolerationsCoverCordon(on); got != tc.wantCordon {
				t.Errorf("covers cordon = %v, want %v", got, tc.wantCordon)
			}
		})
	}
	if slices.Contains(GetWekaPodTolerations(pod(weka.WekaContainerModeClient, ""), services.SchedulingSettings{TolerateCordon: true}), exists) {
		t.Error("tolerateCordon alone added Exists")
	}
}

func TestTolerateCordonStillCoversBackendAdhocOps(t *testing.T) {
	c := &weka.WekaContainer{Spec: weka.WekaContainerSpec{
		Mode: weka.WekaContainerModeAdhocOp, Instructions: &weka.Instructions{Type: weka.InstructionTypeSignDrives},
	}}
	if !ToleratesCordon(c, services.SchedulingSettings{TolerateCordon: true}) {
		t.Error("deprecated tolerateCordon no longer covers a backend adhoc op")
	}
	if ToleratesCordon(c, services.SchedulingSettings{ClientsTolerateAll: true}) {
		t.Error("clientsTolerateAll covers the cordon for a backend adhoc op")
	}
}

// TestForceResignToleratesCordonByDefault pins that teardown is not held by a cordon: with no policy
// flag, force-resign gets the cordon toleration (so a cluster on cordoned nodes can be deleted), while
// the other backend adhoc ops stay off cordoned nodes.
func TestForceResignToleratesCordonByDefault(t *testing.T) {
	for instr, want := range map[weka.InstructionType]bool{
		weka.InstructionTypeForceResignDrives: true,
		weka.InstructionTypeSignDrives:        false,
		weka.InstructionTypeDiscoverDrives:    false,
		weka.InstructionTypeKernelize:         false,
	} {
		c := &weka.WekaContainer{Spec: weka.WekaContainerSpec{
			Mode: weka.WekaContainerModeAdhocOp, Instructions: &weka.Instructions{Type: instr},
		}}
		if got := ToleratesCordon(c, services.SchedulingSettings{}); got != want {
			t.Errorf("%s: ToleratesCordon = %v, want %v", instr, got, want)
		}
		if got := tolerationsCoverCordon(GetWekaPodTolerations(c, services.SchedulingSettings{})); got != want {
			t.Errorf("%s: pod tolerations cover cordon = %v, want %v", instr, got, want)
		}
	}
}

func TestWekaPodTolerationsDedupeUserExists(t *testing.T) {
	exists := corev1.Toleration{Operator: corev1.TolerationOpExists}
	c := &weka.WekaContainer{Spec: weka.WekaContainerSpec{Mode: weka.WekaContainerModeDriversBuilder, Tolerations: []corev1.Toleration{exists}}}
	got := GetWekaPodTolerations(c, services.SchedulingSettings{ClientsTolerateAll: true})
	n := 0
	for _, tol := range got {
		if tol.Key == "" && tol.Operator == corev1.TolerationOpExists && tol.Effect == "" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("Exists appears %d times, want 1: %v", n, got)
	}
}

func TestNodePlacementRequirementsOnEveryTerm(t *testing.T) {
	term := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "os", Operator: corev1.NodeSelectorOpIn, Values: []string{"linux"}}}}
	affinity := func() *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{*term.DeepCopy(), *term.DeepCopy(), {}},
		}}}
	}
	a := affinity()
	ExcludeNotReadyNodes(a)
	terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if !isEmptyNodeSelectorTerm(terms[2]) {
		t.Errorf("empty term became %v", terms[2])
	}
	for i := range terms[:2] {
		if len(terms[i].MatchExpressions) != 2 {
			t.Errorf("term %d = %v, want the os requirement plus one", i, terms[i].MatchExpressions)
		}
	}

	a = affinity()
	PinToNode(a, "n1")
	terms = a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if !isEmptyNodeSelectorTerm(terms[2]) {
		t.Errorf("pin: empty term became %v", terms[2])
	}
	for i := range terms[:2] {
		if len(terms[i].MatchExpressions) != 1 || len(terms[i].MatchFields) != 1 || terms[i].MatchFields[0].Key != "metadata.name" {
			t.Errorf("pin: term %d = %v / %v", i, terms[i].MatchExpressions, terms[i].MatchFields)
		}
	}

}

// backendsTolerateCordon covers backends and the helpers they need, adds only the cordon toleration and
// leaves clients alone.
func TestBackendsTolerateCordon(t *testing.T) {
	scheduling := services.SchedulingSettings{BackendsTolerateCordon: true}
	specs := map[string]weka.WekaContainerSpec{}
	for _, instruction := range []weka.InstructionType{
		weka.InstructionTypeSignDrives, weka.InstructionTypeDiscoverDrives, weka.InstructionTypeKernelize,
	} {
		specs[string(instruction)] = weka.WekaContainerSpec{
			Mode: weka.WekaContainerModeAdhocOp, Instructions: &weka.Instructions{Type: instruction},
		}
	}
	for _, mode := range []string{
		weka.WekaContainerModeDrive, weka.WekaContainerModeCompute, weka.WekaContainerModeS3,
		weka.WekaContainerModeNfs, weka.WekaContainerModeSmbw, weka.WekaContainerModeDataServices,
		weka.WekaContainerModeEnvoy, weka.WekaContainerModeForwarder, weka.WekaContainerModeSSDProxy,
		weka.WekaContainerModeTelemetry, weka.WekaContainerModeDriversLoader, weka.WekaContainerModeDriversDist,
		weka.WekaContainerModeDriversBuilder, weka.WekaContainerModeDiscovery, weka.WekaContainerModeAdhocOpWC,
		weka.WekaContainerModeClient,
	} {
		specs[mode] = weka.WekaContainerSpec{Mode: mode}
	}

	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			container := &weka.WekaContainer{Spec: spec}
			want := spec.Mode != weka.WekaContainerModeClient
			if got := ToleratesCordon(container, scheduling); got != want {
				t.Errorf("ToleratesCordon = %v, want %v", got, want)
			}
			expected := GetWekaPodTolerations(container, services.SchedulingSettings{})
			// discovery tolerates the cordon without any setting
			if want && spec.Mode != weka.WekaContainerModeDiscovery {
				expected = append(expected, GetUnschedulableToleration())
			}
			if got := GetWekaPodTolerations(container, scheduling); !slices.Equal(got, expected) {
				t.Errorf("tolerations = %+v, want %+v", got, expected)
			}
		})
	}

	if !tolerationsCoverCordon(GetWekaPodTolerationsForCluster(&weka.WekaCluster{}, scheduling)) {
		t.Error("GetWekaPodTolerationsForCluster must cover a cordon")
	}
}
