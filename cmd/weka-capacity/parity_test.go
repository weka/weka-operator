package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/capacityplanner"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

// proxySkips keeps new drive capacity off the nodes the operator would: a deleting proxy and one with no
// applied image always, and a proxy on the other ssdproxy version only when --ssdproxy-version is given;
// a proxy whose node has no version label is reported as unchecked, not skipped.
func TestPlanProxySkips(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := weka.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	proxy := func(node, image string, deleting bool) *weka.WekaContainer {
		p := &weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{
			Name: "proxy-" + node, Namespace: opts.OperatorNamespace,
			Labels: map[string]string{domain.WekaLabelMode: weka.WekaContainerModeSSDProxy},
		}}
		p.Spec.NodeAffinity = weka.NodeName(node)
		p.Status.LastAppliedImage = image
		if deleting {
			p.DeletionTimestamp, p.Finalizers = &now, []string{"x"}
		}
		return p
	}
	node := func(name, version string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{domain.WekaLabelSsdProxyVersion: version}}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		proxy("deleting", "img", true), proxy("unapplied", "", false), proxy("on-v1", "img", false), proxy("on-v2", "img", false),
		proxy("unlabeled", "img", false), proxy("on-v3", "img", false),
		node("deleting", "v2"), node("unapplied", "v2"), node("on-v1", "v1"), node("on-v2", "v2"), node("unlabeled", ""), node("on-v3", "v3"),
	).Build()

	for _, tc := range []struct {
		version     string
		want        []string
		wantUnknown string
	}{
		{"", []string{"deleting", "unapplied"}, ""},
		{"v2", []string{"deleting", "on-v1", "unapplied"}, "on-v3,unlabeled"},
		{"v1", []string{"deleting", "on-v2", "unapplied"}, "on-v3,unlabeled"},
	} {
		cmd := planCommand{SsdProxyVersion: tc.version}
		skips, unknown, err := cmd.proxySkips(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(unknown)
		if strings.Join(unknown, ",") != tc.wantUnknown {
			t.Errorf("--ssdproxy-version=%q: unknown %v, want %q", tc.version, unknown, tc.wantUnknown)
		}
		var got []string
		for _, n := range []string{"deleting", "on-v1", "on-v2", "unapplied", "unlabeled"} {
			if skips[n] != "" {
				got = append(got, n)
			}
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("--ssdproxy-version=%q: skipped %v, want %v (%v)", tc.version, got, tc.want, skips)
		}
	}
}

// A deferral is shown as such with the operator's reason and the plan placed after it, in text and JSON,
// and skipped nodes are listed with theirs.
func TestRenderPlanText_DeferredAndSkips(t *testing.T) {
	d := planData{
		Cluster: "c", SW: 3, RL: 2, HS: 1,
		Plan: &capacityplanner.CapacityPlan{Create: []capacityplanner.NewContainer{
			{Node: "n1", FDValue: "n1", TlcGiB: 3840, Type: "tlc", NumCores: 1},
		}},
		Deferred:   "deferring clusterCapacity planning: waiting for drive container(s) d1 on n9 to finish deleting before placing replacements",
		ProxySkips: map[string]string{"n2": "ssdproxy is being deleted"},
	}
	js, err := renderPlanJSON(&d)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Feasible    bool                           `json:"feasible"`
		Deferred    string                         `json:"deferred"`
		CreateDrive []capacityplanner.NewContainer `json:"createDrive"`
		Skips       map[string]string              `json:"noNewDriveCapacity"`
	}
	if err := json.Unmarshal([]byte(js), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Feasible || parsed.Deferred != d.Deferred || len(parsed.CreateDrive) != 1 || parsed.Skips["n2"] == "" {
		t.Errorf("JSON: want feasible=false, the deferral, the plan placed afterwards and the skip, got %+v", parsed)
	}
	out := renderPlanText(&d)
	for _, want := range []string{"FEASIBILITY  DEFERRED", "waiting for drive container(s) d1 on n9", "the plan below is the one placed once that is done", "NO NEW DRIVE CAPACITY", "n2: ssdproxy is being deleted"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan text missing %q\n---\n%s", want, out)
		}
	}
}
