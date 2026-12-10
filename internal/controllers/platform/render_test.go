package platform

import (
	"reflect"
	"slices"
	"sort"
	"testing"
	"testing/fstest"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/weka/weka-operator/internal/services"
)

func testValues() *TemplateData {
	var settings services.ConfigurationSettings
	settings.Csi.InstallationEnabled = true
	return &TemplateData{Namespace: "weka-test", Settings: settings}
}

func allAvailable(schema.GroupVersionKind) bool { return true }

func componentByName(t *testing.T, name string) Component {
	t.Helper()
	for _, c := range Components() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("component %q not registered", name)
	return Component{}
}

func TestRenderAllComponentsUseKindsInInstallOrder(t *testing.T) {
	for _, c := range Components() {
		res, err := Render(c, testValues(), allAvailable)
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if len(res.Objects) == 0 {
			t.Fatalf("%s rendered no objects", c.Name)
		}
		for _, obj := range res.Objects {
			if _, ok := allowedKinds[obj.GroupVersionKind()]; !ok {
				t.Errorf("%s renders %s outside the allow-list", c.Name, obj.GroupVersionKind())
			}
			if kindRank(obj.GetKind()) == len(installOrder) {
				t.Errorf("%s renders %s, which is missing from installOrder", c.Name, obj.GetKind())
			}
		}
	}
}

func TestRenderSkipsObjectsOfUnservedAPIs(t *testing.T) {
	c := componentByName(t, "csi-base")
	full, err := Render(c, testValues(), allAvailable)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Skipped) != 0 {
		t.Fatalf("unexpected skipped objects: %v", full.Skipped)
	}

	plain, err := Render(c, testValues(), func(gvk schema.GroupVersionKind) bool { return gvk != sccGVK })
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Skipped) != 2 || len(plain.Objects) != len(full.Objects)-2 {
		t.Fatalf("skipped=%v objects=%d (full %d)", plain.Skipped, len(plain.Objects), len(full.Objects))
	}
	if !slices.Contains(plain.Skipped, "SecurityContextConstraints csi-wekafs-node-scc") {
		t.Errorf("skipped = %v", plain.Skipped)
	}

	var users []string
	for _, obj := range full.Objects {
		if obj.GetKind() != "SecurityContextConstraints" {
			continue
		}
		for _, u := range obj.Object["users"].([]any) {
			users = append(users, u.(string))
		}
	}
	sort.Strings(users)
	want := []string{
		"system:serviceaccount:weka-test:csi-wekafs-controller-sa",
		"system:serviceaccount:weka-test:csi-wekafs-node-sa",
	}
	if !reflect.DeepEqual(users, want) {
		t.Fatalf("SCC users = %v, want %v", users, want)
	}
}

func TestRenderRejectsInvalidObjects(t *testing.T) {
	cases := map[string]string{
		"kind outside allow-list":      "apiVersion: v1\nkind: Secret\nmetadata:\n  name: x\n  namespace: n\n",
		"namespaced without namespace": "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: x\n",
		"missing value":                "apiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: x\n  namespace: {{ .Nope }}\n",
	}
	for name, manifest := range cases {
		t.Run(name, func(t *testing.T) {
			c := Component{Name: "bad", Manifests: fstest.MapFS{"a.yaml": {Data: []byte(manifest)}}}
			if _, err := Render(c, testValues(), allAvailable); err == nil {
				t.Fatal("want error")
			}
		})
	}
}

func TestSortComponents(t *testing.T) {
	ordered, err := sortComponents([]Component{{Name: "b", DependsOn: []string{"a"}}, {Name: "a"}})
	if err != nil || ordered[0].Name != "a" {
		t.Fatalf("ordered=%v err=%v", ordered, err)
	}
	if _, err = sortComponents([]Component{{Name: "a", DependsOn: []string{"b"}}, {Name: "b", DependsOn: []string{"a"}}}); err == nil {
		t.Error("want cycle error")
	}
	if _, err = sortComponents([]Component{{Name: "a", DependsOn: []string{"missing"}}}); err == nil {
		t.Error("want unknown dependency error")
	}
}

func TestRenderAppliesRolesBeforeTheirBindings(t *testing.T) {
	for _, c := range Components() {
		res, err := Render(c, &TemplateData{Namespace: "ns"}, allAvailable)
		if err != nil {
			t.Fatalf("render %s: %v", c.Name, err)
		}
		seen := map[string]bool{}
		for _, obj := range res.Objects {
			switch obj.GetKind() {
			case "ClusterRole", "Role":
				seen[obj.GetKind()+"/"+obj.GetName()] = true
			case "ClusterRoleBinding", "RoleBinding":
				ref, _, _ := unstructured.NestedString(obj.Object, "roleRef", "name")
				kind, _, _ := unstructured.NestedString(obj.Object, "roleRef", "kind")
				if !seen[kind+"/"+ref] {
					t.Errorf("%s: %s/%s is applied before %s/%s", c.Name, obj.GetKind(), obj.GetName(), kind, ref)
				}
			}
		}
	}
}

func TestRenderCsiSecretsBindingFollowsRbacNamespaces(t *testing.T) {
	c := componentByName(t, "csi-base")
	secretsBindings := func(d *TemplateData) []string {
		t.Helper()
		res, err := Render(c, d, allAvailable)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, o := range res.Objects {
			if o.GetName() == "csi-wekafs-controller-secrets-crb" || o.GetName() == "csi-wekafs-controller-secrets-rb" {
				got = append(got, o.GetKind()+" "+o.GetNamespace()+"/"+o.GetName())
			}
		}
		sort.Strings(got)
		return got
	}

	if got, want := secretsBindings(testValues()), []string{"ClusterRoleBinding /csi-wekafs-controller-secrets-crb"}; !reflect.DeepEqual(got, want) {
		t.Errorf("cluster-wide: got %v, want %v", got, want)
	}

	restricted := testValues()
	restricted.RbacNamespaces = []string{"tenant-a", "weka-test"}
	want := []string{
		"RoleBinding tenant-a/csi-wekafs-controller-secrets-rb",
		"RoleBinding weka-test/csi-wekafs-controller-secrets-rb",
	}
	if got := secretsBindings(restricted); !reflect.DeepEqual(got, want) {
		t.Errorf("restricted: got %v, want %v", got, want)
	}
}
