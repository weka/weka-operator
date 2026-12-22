package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/weka/weka-operator/internal/consts"
	"github.com/weka/weka-operator/internal/pkg/domain"
)

const testNS = "weka-operator-system"

func serveTestServer(t *testing.T) (*httptest.Server, client.Client) {
	t.Helper()
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	objs := []client.Object{&weka.WekaCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: testNS},
		Spec: weka.WekaClusterSpec{
			StripeWidth: 3, RedundancyLevel: 2, HotSpare: 1,
			Dynamic: &weka.WekaClusterTemplate{ClusterCapacity: "20TiB"},
		},
	}}
	for i := range 6 {
		drives, err := json.Marshal([]domain.SharedDriveInfo{
			{PhysicalUUID: fmt.Sprintf("u%d", i), Serial: fmt.Sprintf("s%d", i), CapacityGiB: 7680, Type: "TLC"},
		})
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        fmt.Sprintf("n%d", i),
				Labels:      map[string]string{"weka.io/supports-backends": "true"},
				Annotations: map[string]string{consts.AnnotationSharedDrives: string(drives)},
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:                   resource.MustParse("64"),
					corev1.ResourceMemory:                resource.MustParse("512Gi"),
					corev1.ResourceName("hugepages-2Mi"): resource.MustParse("64Gi"),
				},
			},
		})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	srv := httptest.NewServer(newServeMux(c, testNS, testNS))
	t.Cleanup(srv.Close)
	return srv, c
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url+"/api/plan", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// POST /api/plan answers exactly what `plan -o json` prints for the same inputs given as flags.
func TestServePlanMatchesCLI(t *testing.T) {
	srv, c := serveTestServer(t)
	for _, tc := range []struct {
		name string
		args []string
		body string
	}{
		{
			"existing cluster",
			[]string{"plan", "--cluster", "c1", "--cluster-capacity", "30TiB", "--drive-cores", "2", "--from-operator=false", "--tlc-per-core-gib", "4096"},
			`{"cluster":"c1","clusterCapacity":"30TiB","driveCores":2,"constraints":{"fromOperator":"false","tlcPerCoreGiB":4096}}`,
		},
		{
			"new cluster",
			[]string{"plan", "--new-cluster", "--cluster-capacity", "20TiB", "--stripe-width", "3", "--redundancy", "2", "--hot-spare", "1",
				"--node-selector", "weka.io/supports-backends=true", "--from-operator=false", "--allow-single-parity"},
			`{"newCluster":true,"clusterCapacity":"20TiB","stripeWidth":3,"redundancy":2,"hotSpare":1,
			  "nodeSelector":"weka.io/supports-backends=true","constraints":{"fromOperator":"false","allowSingleParity":true}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := parseOpts(t, tc.args)
			d, err := o.Plan.run(context.Background(), c, testNS, testNS)
			if err != nil {
				t.Fatal(err)
			}
			want, err := renderPlanJSON(d)
			if err != nil {
				t.Fatal(err)
			}
			code, got := post(t, srv.URL, tc.body)
			if code != http.StatusOK || got != want {
				t.Errorf("POST /api/plan = %d\n%s\nwant 200 and the CLI output\n%s", code, got, want)
			}
		})
	}
}

func TestServePlanInvalidInput(t *testing.T) {
	srv, _ := serveTestServer(t)
	for body, want := range map[string]string{
		`{"clusterCapacity":"30TiB"}`:                                                         "exactly one of --cluster or --new-cluster must be set",
		`{"cluster":"c1","driveTypesRatio":"x"}`:                                              "invalid drive-types-ratio",
		`{"cluster":"c1","ssdProxyVersion":"v3"}`:                                             "allowed values are v1 or v2",
		`{"cluster":"c1","constraints":{"fromOperator":"False"}}`:                             "allowed values are true or false",
		`{"cluster":"missing","constraints":{"fromOperator":"false"}}`:                        "not found",
		`{"cluster":"c1","constraints":{"nope":1}}`:                                           "unknown field",
		`{"newCluster":true,"clusterCapacity":"lots","constraints":{"fromOperator":"false"}}`: "parsing clusterCapacity",
		`{"cluster":"c1"} {"cluster":"c2"}`:                                                   "data after the JSON object",
		`{"cluster":"c1"}}`:                                                                   "data after the JSON object",
		`{"newCluster":true,"clusterCapacity":"1TiB","x":1}`:                                  "unknown field",
	} {
		code, got := post(t, srv.URL, body)
		if code != http.StatusBadRequest || !strings.Contains(got, want) {
			t.Errorf("POST %s = %d %q, want 400 containing %q", body, code, got, want)
		}
	}
}

func TestServeClusters(t *testing.T) {
	srv, c := serveTestServer(t)
	other := &weka.WekaCluster{ObjectMeta: metav1.ObjectMeta{Name: "c2", Namespace: "other"}}
	if err := c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/clusters", "/api/clusters?namespace="} {
		checkClusters(t, srv.URL+path)
	}
}

func checkClusters(t *testing.T, url string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Namespace, OperatorNamespace string
		Clusters                     []struct {
			Name                string
			UsesClusterCapacity bool
			ClusterCapacity     string
			StripeWidth         int
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Namespace != testNS || body.OperatorNamespace != testNS {
		t.Errorf("GET %s namespaces = %q, %q, want %q for both", url, body.Namespace, body.OperatorNamespace, testNS)
	}
	got := body.Clusters
	if len(got) != 1 || got[0].Name != "c1" || !got[0].UsesClusterCapacity || got[0].ClusterCapacity != "20TiB" || got[0].StripeWidth != 3 {
		t.Errorf("GET %s = %+v, want only c1 with clusterCapacity 20TiB and stripeWidth 3", url, got)
	}
}

func TestServeRejectsNonLocalHost(t *testing.T) {
	srv, _ := serveTestServer(t)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/clusters", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "attacker.example:8080"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("GET with Host attacker.example = %d, want 403", resp.StatusCode)
	}
}

func TestServePlanRequiresJSONContentType(t *testing.T) {
	srv, _ := serveTestServer(t)
	resp, err := http.Post(srv.URL+"/api/plan", "text/plain", strings.NewReader(`{"cluster":"c1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("text/plain POST /api/plan = %d, want 415", resp.StatusCode)
	}
}

// Every plan input on the page must decode into planCommand, so renaming a Go field cannot silently break it.
func TestServePageFieldsDecode(t *testing.T) {
	srv, _ := serveTestServer(t)
	page := string(serveHTML)
	cons := regexp.MustCompile(`(?s)<fieldset id="constraints">.*?</fieldset>`).FindStringIndex(page)
	fields := regexp.MustCompile(`<(input|select) name="(\w+)" data-flag="[^"]*"([^>]*)>`).FindAllStringSubmatchIndex(page, -1)
	if cons == nil || len(fields) < 20 {
		t.Fatalf("found %d plan inputs and constraints fieldset %v in serve.html; the page layout changed", len(fields), cons)
	}
	for _, m := range fields {
		tag, name, attrs := page[m[2]:m[3]], page[m[4]:m[5]], page[m[6]:m[7]]
		inCons := m[0] > cons[0] && m[0] < cons[1]
		value := `"1:1"`
		switch {
		case strings.Contains(attrs, `type="number"`):
			value = "1"
		case tag == "select" && inCons:
			value = "true"
		case tag == "select":
			value = `"v1"`
		}
		field := fmt.Sprintf("%q:%s", name, value)
		body := `{"newCluster":true,"clusterCapacity":"30TiB","constraints":{"fromOperator":"false"},` + field + `}`
		if inCons {
			body = `{"newCluster":true,"clusterCapacity":"30TiB","constraints":{"fromOperator":"false",` + field + `}}`
		}
		if code, got := post(t, srv.URL, body); code == http.StatusBadRequest && strings.Contains(got, "unknown field") {
			t.Errorf("page field %s is not a plan request field: %s", name, got)
		}
	}
}
