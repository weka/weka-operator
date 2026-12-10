package platform

import (
	"os"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

type ruleKey struct{ group, resource, verb string }

func expandRules(rules []rbacv1.PolicyRule) map[ruleKey]bool {
	keys := map[ruleKey]bool{}
	for _, r := range rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					keys[ruleKey{g, res, v}] = true
				}
			}
		}
	}
	return keys
}

func covered(held map[ruleKey]bool, k ruleKey) bool {
	for _, g := range []string{k.group, "*"} {
		for _, r := range []string{k.resource, "*"} {
			for _, v := range []string{k.verb, "*"} {
				if held[ruleKey{g, r, v}] {
					return true
				}
			}
		}
	}
	return false
}

func TestOperatorRoleCoversPlatformRules(t *testing.T) {
	var heldRules []rbacv1.PolicyRule
	for _, path := range []string{
		"../../../charts/weka-operator/files/rbac/role.yaml",
		"../../../charts/weka-operator/files/rbac/platform/role.yaml",
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range strings.Split(string(raw), "\n---\n") {
			if strings.TrimSpace(doc) == "" {
				continue
			}
			var role rbacv1.ClusterRole
			if err := yaml.Unmarshal([]byte(doc), &role); err != nil {
				t.Fatal(err)
			}
			heldRules = append(heldRules, role.Rules...)
		}
	}
	held := expandRules(heldRules)

	for _, c := range Components() {
		{
			res, err := Render(c, testValues(), allAvailable)
			if err != nil {
				t.Fatal(err)
			}
			for _, obj := range res.Objects {
				if obj.GetKind() != "ClusterRole" && obj.GetKind() != "Role" {
					continue
				}
				var rules []rbacv1.PolicyRule
				if obj.GetKind() == "ClusterRole" {
					var role rbacv1.ClusterRole
					if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &role); err != nil {
						t.Fatal(err)
					}
					rules = role.Rules
				} else {
					var role rbacv1.Role
					if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &role); err != nil {
						t.Fatal(err)
					}
					rules = role.Rules
				}
				for _, rule := range rules {
					if len(rule.ResourceNames) > 0 || len(rule.NonResourceURLs) > 0 {
						t.Fatalf("%s %s: resourceNames and nonResourceURLs rules are not checked", obj.GetKind(), obj.GetName())
					}
				}
				for k := range expandRules(rules) {
					if !covered(held, k) {
						t.Errorf("%s %s/%s: operator role lacks %s %s %s; add a +kubebuilder:rbac marker in internal/platformrbac/rbac.go and run make rbac",
							c.Name, obj.GetKind(), obj.GetName(), k.group, k.resource, k.verb)
					}
				}
			}
		}
	}
}
