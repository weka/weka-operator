package main

import (
	"strings"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"

	"github.com/weka/weka-operator/internal/capacityplanner"
	"github.com/weka/weka-operator/internal/capacityplanner/inventory"
)

func intPtr(i int) *int           { return &i }
func floatPtr(f float64) *float64 { return &f }
func boolPtr(b bool) *bool        { return &b }

func TestParseSelector(t *testing.T) {
	cases := []struct {
		in      string
		want    map[string]string
		wantErr bool
	}{
		{"", map[string]string{}, false},
		{"weka.io/supports-backends=true", map[string]string{"weka.io/supports-backends": "true"}, false},
		{"a=1,b=2", map[string]string{"a": "1", "b": "2"}, false},
		{" a = 1 ", map[string]string{"a ": " 1"}, false}, // only the pair is trimmed, not the k/v
		{"bad", nil, true},
		{"=v", nil, true},
	}
	for _, tc := range cases {
		got, err := parseSelector(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseSelector(%q) expected error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSelector(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if len(got) != len(tc.want) {
			t.Errorf("parseSelector(%q) = %v, want %v", tc.in, got, tc.want)
			continue
		}
		for k, v := range tc.want {
			if got[k] != v {
				t.Errorf("parseSelector(%q)[%q] = %q, want %q", tc.in, k, got[k], v)
			}
		}
	}
}

func TestParseRatio(t *testing.T) {
	r, err := parseRatio("1:90")
	if err != nil || r.Tlc != 1 || r.Qlc != 90 {
		t.Fatalf("parseRatio(1:90) = %+v, err=%v; want {1,90}", r, err)
	}
	if _, err := parseRatio("1"); err == nil {
		t.Errorf("parseRatio(1) expected error")
	}
	if _, err := parseRatio("a:b"); err == nil {
		t.Errorf("parseRatio(a:b) expected error")
	}
}

func TestRatioString(t *testing.T) {
	if got := ratioString(nil); !strings.Contains(got, "TLC-only") {
		t.Errorf("ratioString(nil) = %q, want a TLC-only default note", got)
	}
	if got := ratioString(&weka.DriveTypesRatio{Tlc: 3, Qlc: 7}); got != "3:7" {
		t.Errorf("ratioString({3,7}) = %q, want 3:7", got)
	}
}

// TestApplyConstraintOverrides verifies the top-layer precedence: only set (non-nil) flags override the
// base, and unset flags leave the base value untouched.
func TestApplyConstraintOverrides(t *testing.T) {
	base := &capacityplanner.CapacityConstraints{
		TlcCapacityPerCoreGiB:    5120,
		QlcCapacityPerCoreGiB:    51200,
		ImbalanceFactor:          8.0,
		CapacityDeadbandFraction: 0.05,
		MinGrowthFraction:        0.2,
		AllowInPlaceGrowth:       false,
		AllowSingleParity:        false,
	}
	applyConstraintOverrides(base, &constraintFlags{
		TlcPerCoreGiB:        intPtr(1024),
		MinGrowthFraction:    floatPtr(0.5),
		EnableDynamicScaling: boolPtr(true),
		AllowSingleParity:    boolPtr(true),
	})
	if base.TlcCapacityPerCoreGiB != 1024 {
		t.Errorf("TlcCapacityPerCoreGiB = %d, want 1024 (overridden)", base.TlcCapacityPerCoreGiB)
	}
	if base.MinGrowthFraction != 0.5 {
		t.Errorf("MinGrowthFraction = %v, want 0.5 (overridden)", base.MinGrowthFraction)
	}
	if !base.AllowInPlaceGrowth || !base.AllowSingleParity {
		t.Errorf("bool overrides not applied: inPlace=%v singleParity=%v", base.AllowInPlaceGrowth, base.AllowSingleParity)
	}
	// Untouched by unset flags.
	if base.QlcCapacityPerCoreGiB != 51200 || base.ImbalanceFactor != 8.0 || base.CapacityDeadbandFraction != 0.05 {
		t.Errorf("unset flags must not change base: qlc=%d imb=%v deadband=%v",
			base.QlcCapacityPerCoreGiB, base.ImbalanceFactor, base.CapacityDeadbandFraction)
	}
}

// An explicit computeHugepages replaces every planned compute hugepages figure, as the controller applies it.
func TestAppliedComputeLayout(t *testing.T) {
	layout := []capacityplanner.ComputeContainerSpec{{Node: "n1", NumCores: 4, HugepagesMiB: 12800}}
	if got := appliedComputeLayout(layout, 0); got[0].HugepagesMiB != 12800 {
		t.Errorf("no override: %+v", got)
	}
	if got := appliedComputeLayout(layout, 20000); got[0].HugepagesMiB != 20000 || layout[0].HugepagesMiB != 12800 {
		t.Errorf("override 20000: got %+v, plan's layout %+v (must stay untouched)", got, layout)
	}
}

// TestComputeGrowDiff covers the compute create/grow derivation from the ComputeLayout vs existing, with
// cores and hugepages ratcheting on their own as applyPlannerComputeGrowth applies them.
func TestComputeGrowDiff(t *testing.T) {
	existing := []capacityplanner.ExistingComputeContainer{
		{Name: "c-n1", Node: "n1", NumCores: 4, HugepagesMiB: 14000},
		{Name: "c-n2", Node: "n2", NumCores: 8, HugepagesMiB: 12800},
		{Name: "c-n4", Node: "n4", NumCores: 6, HugepagesMiB: 18000},
		{Name: "c-n5", Node: "n5", NumCores: 6, HugepagesMiB: 18000},
	}
	layout := []capacityplanner.ComputeContainerSpec{
		{Node: "n1", NumCores: 8, HugepagesMiB: 12800}, // grow 4->8, hugepages kept at the higher 14000
		{Node: "n2", NumCores: 8, HugepagesMiB: 12800}, // unchanged (no row)
		{Node: "n3", NumCores: 6, HugepagesMiB: 9600},  // create
		{Node: "n4", NumCores: 6, HugepagesMiB: 21890}, // hugepages-only grow
		{Node: "n5", NumCores: 4, HugepagesMiB: 30000}, // fewer cores: the controller leaves it untouched
	}
	create, grow := computeGrowDiff(existing, layout)
	if len(create) != 1 || create[0].Node != "n3" || create[0].Name != "" || create[0].ToCores != 6 || create[0].Deferred {
		t.Errorf("create = %+v, want one (non-deferred) create on node n3 @6 cores with no container name", create)
	}
	if len(grow) != 2 || grow[0].Name != "c-n1" || grow[0].ToCores != 8 || grow[0].HugepagesMiB != 14000 || !grow[0].Deferred ||
		grow[1].Name != "c-n4" || grow[1].ToCores != 6 || grow[1].HugepagesMiB != 21890 {
		t.Errorf("grow = %+v, want c-n1 4->8 cores keeping 14000 MiB, and c-n4 hugepages 18000->21890", grow)
	}
}

// TestRenderPlanText_Infeasible checks the INFEASIBLE section renders the reason, binding and fixes, and
// that a partial create table under an infeasible plan is relabeled as not applied (not a bare "create").
func TestRenderPlanText_Infeasible(t *testing.T) {
	d := planData{
		Cluster:         "test-cluster",
		ClusterCapacity: "100TiB",
		Ratio:           "1:0",
		SW:              3, RL: 2, HS: 1,
		MinChunkGiB: 384,
		Plan: &capacityplanner.CapacityPlan{
			Infeasible: "TLC: not enough failure domains",
			Infeasibility: &capacityplanner.InfeasibilityReport{
				Reason:  "TLC: not enough failure domains",
				Pool:    "tlc",
				Binding: "failure domains",
				Fixes:   []string{"add nodes / failure domains that can host a TLC drive container"},
			},
			// A partial TLC placement the planner reached before the pool became infeasible.
			Create: []capacityplanner.NewContainer{
				{Node: "node07", FDValue: "node07", TlcGiB: 3840, Type: "tlc", NumCores: 1},
			},
		},
		Summary: "infeasible",
	}
	out := renderPlanText(&d)
	for _, want := range []string{"FEASIBILITY  INFEASIBLE", "INFEASIBLE", "binding: failure domains", "FIXES:", "add nodes / failure domains", "create (PARTIAL"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan text missing %q\n---\n%s", want, out)
		}
	}
	// The bare, actionable-looking "  create\n" header must not appear when infeasible.
	if strings.Contains(out, "\n  create\n") {
		t.Errorf("infeasible plan text shows a bare 'create' header (should be relabeled)\n---\n%s", out)
	}
}

// TestPlanSummary covers the SUMMARY footer for both feasible and infeasible plans.
func TestPlanSummary(t *testing.T) {
	desired := capacityplanner.DesiredCapacity{TlcRawGiB: 23296, QlcRawGiB: 23296}
	create := []capacityplanner.NewContainer{
		{Node: "node07", TlcGiB: 3840, Type: "tlc", NumCores: 1},
		{Node: "node08", TlcGiB: 3840, Type: "tlc", NumCores: 1},
	}

	// Infeasible: QLC blocks; only a partial TLC placement exists — must be flagged not-applied.
	infeasible := &capacityplanner.CapacityPlan{
		Infeasible:    "QLC: not enough failure domains",
		Infeasibility: &capacityplanner.InfeasibilityReport{Pool: "qlc"},
		Create:        create,
	}
	got := planSummary(infeasible, &inventory.Result{}, desired)
	if !strings.HasPrefix(got, "INFEASIBLE") {
		t.Errorf("infeasible summary should lead with INFEASIBLE, got: %q", got)
	}
	for _, want := range []string{"no containers will be created or grown", "Blocking pool: qlc", "will NOT be applied", "target raw"} {
		if !strings.Contains(got, want) {
			t.Errorf("infeasible summary missing %q\n---\n%s", want, got)
		}
	}
	// The misleading feasible-style "create raw +" phrasing must not appear.
	if strings.Contains(got, "create raw +") {
		t.Errorf("infeasible summary must not use feasible 'create raw +' phrasing\n---\n%s", got)
	}

	// Infeasible with no partial placement → "No placement could be made."
	empty := &capacityplanner.CapacityPlan{Infeasible: "TLC: capacity bound", Infeasibility: &capacityplanner.InfeasibilityReport{Pool: "tlc"}}
	if got = planSummary(empty, &inventory.Result{}, desired); !strings.Contains(got, "No placement could be made") {
		t.Errorf("infeasible/no-create summary should say no placement could be made, got: %q", got)
	}

	// Feasible: format is "create raw +... target raw ...".
	feasible := &capacityplanner.CapacityPlan{Create: create}
	got = planSummary(feasible, &inventory.Result{}, desired)
	for _, want := range []string{"create raw +", "across 2 new node(s)", "target raw"} {
		if !strings.Contains(got, want) {
			t.Errorf("feasible summary missing %q\n---\n%s", want, got)
		}
	}
	if strings.Contains(got, "INFEASIBLE") {
		t.Errorf("feasible summary must not mention INFEASIBLE\n---\n%s", got)
	}
}

// TestNodeChanges covers the per-node view: existing drives with a grow, a create, an unchanged and a
// grown compute container, a compute create, and FDs from the inventory for compute-only nodes too.
func TestNodeChanges(t *testing.T) {
	result := &inventory.Result{
		FDByNode: map[string]string{"n1": "r1", "n2": "r1", "n3": "r2"}, // drive candidates only
		Inventory: []capacityplanner.NodeCapacity{{NodeName: "n1", FDValue: "r1"}, {NodeName: "n2", FDValue: "r1"},
			{NodeName: "n3", FDValue: "r2"}, {NodeName: "n4", FDValue: "r2"}},
		ExistingDrives:  []capacityplanner.ExistingContainer{{Name: "d1", Node: "n1", TlcGiB: 100, QlcGiB: 400, NumCores: 1}, {Name: "d2", Node: "n2", TlcGiB: 100, NumCores: 1}},
		ExistingCompute: []capacityplanner.ExistingComputeContainer{{Name: "c1", Node: "n1", NumCores: 2, HugepagesMiB: 6000}, {Name: "c4", Node: "n4", NumCores: 3, HugepagesMiB: 9000}},
	}
	plan := &capacityplanner.CapacityPlan{
		Grow:          []capacityplanner.ContainerGrowth{{Name: "d1", NewTlcGiB: 150, NewQlcGiB: 600, NewCores: 2}},
		Create:        []capacityplanner.NewContainer{{Node: "n3", FDValue: "r2", TlcGiB: 150, NumCores: 2}},
		ComputeLayout: []capacityplanner.ComputeContainerSpec{{Node: "n1", NumCores: 2, HugepagesMiB: 6000}, {Node: "n4", NumCores: 4, HugepagesMiB: 12000}, {Node: "n2", NumCores: 1, HugepagesMiB: 3000}},
	}
	got := map[string]nodeChange{}
	var order []string
	for _, n := range nodeChanges(result, plan, plan.ComputeLayout, true) {
		got[n.Node] = n
		order = append(order, n.Node)
	}
	if strings.Join(order, ",") != "n1,n2,n3,n4" {
		t.Errorf("order = %v, want by FD then node", order)
	}
	if d := got["n1"].Drive; d == nil || *d != (driveChange{FromTlcGiB: 100, ToTlcGiB: 150, FromQlcGiB: 400, ToQlcGiB: 600, FromCores: 1, ToCores: 2}) {
		t.Errorf("n1 drive = %+v, want the grow 100→150 TLC, 400→600 QLC, 1→2 cores", d)
	}
	if c := got["n1"].Compute; c == nil || c.FromCores != 2 || c.ToCores != 2 || c.Deferred {
		t.Errorf("n1 compute = %+v, want unchanged 2 cores", c)
	}
	if c := got["n2"].Compute; c == nil || c.FromCores != 0 || c.ToCores != 1 || c.HugepagesMiB != 3000 {
		t.Errorf("n2 compute = %+v, want a create with 1 core", c)
	}
	if d := got["n3"].Drive; d == nil || d.FromTlcGiB != 0 || d.ToTlcGiB != 150 || got["n3"].Compute != nil {
		t.Errorf("n3 = %+v, want a drive create and no compute", got["n3"])
	}
	if n := got["n4"]; n.FDValue != "r2" || n.Drive != nil || n.Compute == nil || n.Compute.ToCores != 4 || !n.Compute.Deferred {
		t.Errorf("n4 = %+v, want compute-only in r2, grown 3→4", n)
	}
	// An unscheduled drive container defers planning: there is no per-node plan.
	if got := nodeChanges(result, plan, plan.ComputeLayout, false); got == nil || len(got) != 0 {
		t.Errorf("deferred before planning: nodes = %+v, want none", got)
	}
	// No node matched the selectors: the existing containers are still shown.
	if got := nodeChanges(&inventory.Result{ExistingDrives: result.ExistingDrives}, &capacityplanner.CapacityPlan{}, nil, true); len(got) != 2 {
		t.Errorf("empty inventory: nodes = %+v, want the 2 existing drive nodes", got)
	}
}
