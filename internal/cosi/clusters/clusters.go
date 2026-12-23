// Package clusters turns a WEKA cluster Secret (keys: see README) into a ready WEKA client, cached
// per Secret.
package clusters

import (
	"context"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/weka/weka-operator/internal/cosi/clustersecret"
	"github.com/weka/weka-operator/internal/cosi/weka"
)

// IsParam reports whether k is a class parameter that selects the cluster Secret.
func IsParam(k string) bool {
	return k == clustersecret.ParamSecretName || k == clustersecret.ParamSecretNamespace
}

// Cluster is one WEKA cluster the driver can provision on.
type Cluster struct {
	Client     *weka.Client
	GUID       string
	Org        string // id of the WEKA organization the driver is logged in to, as WEKA reports it
	S3Endpoint string
	CACert     string
}

type entry struct {
	resourceVersion string
	cluster         *Cluster
	at              time.Time // when connect ran
}

// reconnectAfter bounds how long a cached GUID is trusted: the Secret's endpoints may come to
// reach another cluster (DNS moved, cluster rebuilt in place) without the Secret changing.
var reconnectAfter = 5 * time.Minute

// Cache resolves class parameters to a Cluster. A Secret change (new resourceVersion) rebuilds it.
type Cache struct {
	kube          kubernetes.Interface
	defaultSecret string // <name> or <namespace>/<name>; empty: no default
	namespace     string // default namespace for secret references

	// mu guards entries and is held across connect, so concurrent RPCs log in once.
	// ponytail: one lock for all Secrets, so a slow cluster delays others' (re)connects; per-Secret locks if that bites
	mu      sync.Mutex
	entries map[types.NamespacedName]entry
}

// New returns a Cache. defaultSecret is <name> in namespace, <namespace>/<name>, or empty for
// none; namespace is the driver's own namespace.
func New(kube kubernetes.Interface, defaultSecret, namespace string) *Cache {
	return &Cache{kube: kube, defaultSecret: defaultSecret, namespace: namespace, entries: map[types.NamespacedName]entry{}}
}

// Get returns the Cluster for the class parameters. Errors are gRPC statuses, or WEKA errors
// for the caller to map.
func (c *Cache) Get(ctx context.Context, params map[string]string) (*Cluster, error) {
	ref, err := c.secretRef(params)
	if err != nil {
		return nil, err
	}
	secret, err := c.kube.CoreV1().Secrets(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, status.Errorf(codes.FailedPrecondition, "WEKA cluster secret %s not found", ref)
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "read WEKA cluster secret %s: %v", ref, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[ref]; ok && e.resourceVersion == secret.ResourceVersion && time.Since(e.at) < reconnectAfter {
		return e.cluster, nil
	}
	cluster, err := connect(ctx, ref, secret)
	if err != nil {
		return nil, err
	}
	c.entries[ref] = entry{resourceVersion: secret.ResourceVersion, cluster: cluster, at: time.Now()}
	return cluster, nil
}

func (c *Cache) secretRef(params map[string]string) (types.NamespacedName, error) {
	name, ns := params[clustersecret.ParamSecretName], params[clustersecret.ParamSecretNamespace]
	if name == "" {
		if ns != "" {
			return types.NamespacedName{}, status.Errorf(codes.InvalidArgument, "%s needs %s", clustersecret.ParamSecretNamespace, clustersecret.ParamSecretName)
		}
		if c.defaultSecret == "" {
			return types.NamespacedName{}, status.Errorf(codes.InvalidArgument,
				"no WEKA cluster secret: set the %s class parameter or install the driver with a default secret", clustersecret.ParamSecretName)
		}
		name = c.defaultSecret
		if n, nm, ok := strings.Cut(name, "/"); ok {
			ns, name = n, nm
		}
	}
	if ns == "" {
		ns = c.namespace
	}
	return types.NamespacedName{Namespace: ns, Name: name}, nil
}

func connect(ctx context.Context, ref types.NamespacedName, s *corev1.Secret) (*Cluster, error) {
	get := func(k string) string { return strings.TrimSpace(string(s.Data[k])) }
	ca := s.Data[clustersecret.CACertificate]
	var endpoints []string
	for _, ep := range strings.Split(get(clustersecret.Endpoints), ",") {
		if ep = strings.TrimSpace(ep); ep != "" {
			endpoints = append(endpoints, ep)
		}
	}
	cfg := weka.Config{
		Username:     get(clustersecret.Username),
		Password:     string(s.Data[clustersecret.Password]),
		Organization: get(clustersecret.Organization),
		Endpoints:    endpoints,
		Scheme:       get(clustersecret.Scheme),
		CACert:       ca,
		// The cluster secret opts in with allowInsecureHttps: "true".
		InsecureSkipVerify: get(clustersecret.AllowInsecureHttps) == "true",
	}
	client, err := weka.New(cfg)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "WEKA cluster secret %s: %v", ref, err)
	}
	s3Endpoint := get(clustersecret.S3Endpoint)
	if s3Endpoint == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "WEKA cluster secret %s: s3Endpoint is required", ref)
	}

	major, minor, err := client.APIVersion(ctx)
	if err != nil {
		return nil, err
	}
	if major != 3 || minor < weka.MinAPIMinor {
		return nil, status.Errorf(codes.FailedPrecondition,
			"WEKA cluster of secret %s serves APIv%d.%d; weka-cosi needs APIv3.%d or newer (WEKA 5.1.30+)", ref, major, minor, weka.MinAPIMinor)
	}
	guid, err := client.ClusterGUID(ctx)
	if err != nil {
		return nil, err
	}
	org, err := client.CurrentOrg(ctx)
	if err != nil {
		return nil, err
	}
	return &Cluster{Client: client, GUID: guid, Org: org, S3Endpoint: s3Endpoint, CACert: string(ca)}, nil
}
