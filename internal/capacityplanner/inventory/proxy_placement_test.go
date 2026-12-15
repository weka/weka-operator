package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/weka/go-steps-engine/lifecycle"
	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/pkg/domain"
)

func TestProxyPlacementSkips(t *testing.T) {
	now := metav1.Now()
	proxy := func(node, applied string, deleting bool) weka.WekaContainer {
		p := weka.WekaContainer{ObjectMeta: metav1.ObjectMeta{Name: "proxy-" + node}}
		p.Spec.NodeAffinity = weka.NodeName(node)
		p.Status.LastAppliedImage = applied
		if deleting {
			p.DeletionTimestamp = &now
		}
		return p
	}
	proxies := []weka.WekaContainer{
		proxy("deleting", "v2-image", true),
		proxy("unapplied", "", false),
		proxy("on-v1", "v1-image", false),
		proxy("on-v2", "v2-image", false),
		proxy("unreadable", "unknown-image", false),
	}
	proxyV2 := func(p *weka.WekaContainer) (bool, error) {
		v2, known := map[string]bool{"v1-image": false, "v2-image": true}[p.Status.LastAppliedImage]
		if !known {
			return false, errors.New("boom")
		}
		return v2, nil
	}

	for _, tt := range []struct {
		name   string
		wantV2 bool
		skip   map[string]bool
	}{
		{name: "cluster needs v2", wantV2: true, skip: map[string]bool{"deleting": true, "unapplied": true, "on-v1": true, "unreadable": true}},
		{name: "cluster needs v1", wantV2: false, skip: map[string]bool{"deleting": true, "unapplied": true, "on-v2": true, "unreadable": true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ProxyPlacementSkips(proxies, tt.wantV2, proxyV2)
			if err != nil {
				t.Fatal(err)
			}
			for _, node := range []string{"deleting", "unapplied", "on-v1", "on-v2", "unreadable", "no-proxy"} {
				if skipped := got[node] != ""; skipped != tt.skip[node] {
					t.Errorf("node %s skipped = %v (%q), want %v", node, skipped, got[node], tt.skip[node])
				}
			}
		})
	}

	_, err := ProxyPlacementSkips(proxies, true, func(*weka.WekaContainer) (bool, error) {
		return false, lifecycle.NewWaitError(errors.New("fetching flags"))
	})
	var wait *lifecycle.WaitError
	if !errors.As(err, &wait) {
		t.Fatalf("err = %v, want the WaitError of a proxy version still being fetched", err)
	}
}

// A skipped node keeps its FD and accounting but offers no drive headroom for new placement.
func TestNodeInventory_ProxySkipZeroesDriveHeadroom(t *testing.T) {
	n1 := sharedDrivesNode(t, "n1", []domain.SharedDriveInfo{{Serial: "s1", CapacityGiB: 20 * tib, Type: "TLC"}})
	n2 := sharedDrivesNode(t, "n2", []domain.SharedDriveInfo{{Serial: "s2", CapacityGiB: 20 * tib, Type: "TLC"}})
	collector := NewCollector(newInventoryTestClient(t, n1, n2))
	collector.ProxySkips = map[string]string{"n1": "ssdproxy runs ssdproxy v1 but the cluster image needs ssdproxy v2"}

	fds, inv, _, err := collector.NodeInventory(context.Background(), &weka.WekaCluster{}, nil, testCons())
	if err != nil {
		t.Fatalf("NodeInventory: %v", err)
	}
	byName := invByName(inv)
	if n := byName["n1"]; n.TlcGiB != 0 || n.QlcGiB != 0 {
		t.Errorf("skipped n1 headroom = %d/%d GiB, want 0", n.TlcGiB, n.QlcGiB)
	}
	if _, ok := fds["n1"]; !ok {
		t.Error("skipped n1 lost its failure domain")
	}
	if byName["n2"].TlcGiB == 0 {
		t.Error("n2 without a skip has no headroom")
	}
}
