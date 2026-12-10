package platform

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sort"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/weka/weka-operator/internal/services"
)

var (
	sccGVK = schema.GroupVersionKind{Group: "security.openshift.io", Version: "v1", Kind: "SecurityContextConstraints"}

	// allowedKinds maps each kind the controller may apply to whether it is namespaced.
	allowedKinds = map[schema.GroupVersionKind]bool{
		{Version: "v1", Kind: "ServiceAccount"}:                                         true,
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "Role"}:               true,
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "RoleBinding"}:        true,
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}:        false,
		{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleBinding"}: false,
		sccGVK: false,
	}
)

type TemplateData struct {
	Namespace string
	// RbacNamespaces mirrors the chart's rbac.namespaces: when set, namespaced grants are bound per namespace
	// instead of cluster-wide.
	RbacNamespaces []string
	Settings       services.ConfigurationSettings
}

// RenderResult is the output of rendering one component.
type RenderResult struct {
	Objects []*unstructured.Unstructured
	// Skipped lists "Kind name" of objects left out because the cluster does not serve their API.
	Skipped []string
}

// installOrder is Helm's kind install order (subset). Applying in file order fails for RBAC: the operator holds no
// `bind`, so the API server must read a binding's role to check escalation, and the role has to exist first.
var installOrder = [][]string{
	{"Namespace"}, {"ServiceAccount"}, {"SecurityContextConstraints"}, {"Secret"}, {"ConfigMap"}, {"StorageClass"},
	{"ClusterRole", "Role"}, {"ClusterRoleBinding", "RoleBinding"},
	{"Service"}, {"DaemonSet"}, {"Deployment"},
}

// kindRank returns len(installOrder) for a kind missing from installOrder.
func kindRank(kind string) int {
	for i, kinds := range installOrder {
		if slices.Contains(kinds, kind) {
			return i
		}
	}
	return len(installOrder)
}

// Render renders every manifest file of the component and returns the objects in install order, leaving out objects
// whose kind is not available.
func Render(c Component, d *TemplateData, available func(schema.GroupVersionKind) bool) (RenderResult, error) {
	var res RenderResult
	files, err := fs.Glob(c.Manifests, "*.yaml")
	if err != nil {
		return res, fmt.Errorf("list manifests of %s: %w", c.Name, err)
	}
	for _, file := range files {
		objs, err := renderFile(c, file, d)
		if err != nil {
			return res, fmt.Errorf("render %s/%s: %w", c.Name, file, err)
		}
		for _, obj := range objs {
			if !available(obj.GroupVersionKind()) {
				res.Skipped = append(res.Skipped, obj.GetKind()+" "+obj.GetName())
				continue
			}
			res.Objects = append(res.Objects, obj)
		}
	}
	sort.SliceStable(res.Objects, func(i, j int) bool {
		return kindRank(res.Objects[i].GetKind()) < kindRank(res.Objects[j].GetKind())
	})
	return res, nil
}

func renderFile(c Component, file string, d *TemplateData) ([]*unstructured.Unstructured, error) {
	raw, err := fs.ReadFile(c.Manifests, file)
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New(file).Funcs(sprig.TxtFuncMap()).Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return nil, err
	}
	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, d); err != nil {
		return nil, err
	}

	var objs []*unstructured.Unstructured
	reader := utilyaml.NewYAMLReader(bufio.NewReader(&rendered))
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return objs, nil
		}
		if err != nil {
			return nil, err
		}
		content := map[string]any{}
		if err := sigsyaml.Unmarshal(doc, &content); err != nil {
			return nil, err
		}
		if len(content) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{Object: content}
		if err := validateObject(obj); err != nil {
			return nil, err
		}
		objs = append(objs, obj)
	}
}

func validateObject(obj *unstructured.Unstructured) error {
	gvk := obj.GroupVersionKind()
	namespaced, ok := allowedKinds[gvk]
	if !ok {
		return fmt.Errorf("kind %s is not in the platform allow-list", gvk)
	}
	if obj.GetName() == "" {
		return fmt.Errorf("%s has no name", gvk.Kind)
	}
	if namespaced && obj.GetNamespace() == "" {
		return fmt.Errorf("%s %s has no namespace", gvk.Kind, obj.GetName())
	}
	return nil
}
