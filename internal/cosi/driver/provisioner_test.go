package driver

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"

	"github.com/weka/weka-operator/internal/cosi/clusters"
	"github.com/weka/weka-operator/internal/cosi/credstore"
	"github.com/weka/weka-operator/internal/cosi/weka/wekatest"
)

const (
	ns      = "weka-cosi"
	account = "ba-0b6b1c3e-7c1d-4e0e-9f4a-5d8e2c1b9a77"
	claim   = "bc-6f1d2a4b-1c2d-4e5f-8a9b-0c1d2e3f4a5b"
)

type env struct {
	p    *Provisioner
	weka *wekatest.Server
	kube *fake.Clientset
	ctx  context.Context
}

// testCA is a real PEM certificate: the driver rejects a caCertificate it cannot parse.
var testCA = func() string {
	ts := httptest.NewTLSServer(nil)
	defer ts.Close()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}))
}()

func clusterSecret(name, endpoint string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, ResourceVersion: "1"},
		Data: map[string][]byte{
			"username": []byte("admin"), "password": []byte("secret"), "organization": []byte("Root"),
			"endpoints": []byte(endpoint), "scheme": []byte("http"),
			"s3Endpoint": []byte("https://s3.example:9000"), "caCertificate": []byte(testCA),
		},
	}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	f := wekatest.New()
	t.Cleanup(f.Close)
	kube := fake.NewClientset(clusterSecret("weka", f.Endpoint()))
	cache := clusters.New(kube, "weka", ns)
	return &env{p: NewProvisioner(cache, credstore.New(kube, ns)), weka: f, kube: kube, ctx: context.Background()}
}

// storeFromOtherCluster marks the stored credential as issued by another WEKA cluster.
func (e *env) storeFromOtherCluster(t *testing.T) {
	e.editStored(t, func(c *credstore.Cred) { c.ClusterGUID = "other-guid" })
}

// editStored rewrites the stored credential with edit applied.
func (e *env) editStored(t *testing.T, edit func(*credstore.Cred)) {
	t.Helper()
	cred, err := e.p.creds.Get(e.ctx, account)
	if err != nil || cred == nil {
		t.Fatalf("no stored credential: %v", err)
	}
	edit(cred)
	if err = e.p.creds.Delete(e.ctx, account); err == nil {
		err = e.p.creds.Create(e.ctx, account, cred)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func (e *env) createBucket(t *testing.T, params map[string]string) string {
	t.Helper()
	gen, err := e.p.DriverGenerateBucketId(e.ctx, &cosi.DriverGenerateBucketIdRequest{Name: claim, Parameters: params})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: gen.BucketId, Parameters: params}); err != nil {
		t.Fatal(err)
	}
	return gen.BucketId
}

func grantReq(params map[string]string, buckets ...string) *cosi.DriverGrantBucketAccessRequest {
	req := &cosi.DriverGrantBucketAccessRequest{
		AccountId:          account,
		Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
		AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
		Parameters:         params,
	}
	for _, b := range buckets {
		req.Buckets = append(req.Buckets, &cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{
			BucketId:                 b,
			ObjectDataAccessMode:     &cosi.AccessMode{Mode: cosi.AccessMode_READ_WRITE},
			ObjectMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
			BucketMetadataAccessMode: &cosi.AccessMode{Mode: cosi.AccessMode_ANY},
		})
	}
	return req
}

func revokeReq() *cosi.DriverRevokeBucketAccessRequest {
	return &cosi.DriverRevokeBucketAccessRequest{
		AccountId:          account,
		Protocol:           &cosi.ObjectProtocol{Type: cosi.ObjectProtocol_S3},
		AuthenticationType: &cosi.AuthenticationType{Type: cosi.AuthenticationType_KEY},
	}
}

func TestCreateBucket(t *testing.T) {
	e := newEnv(t)
	params := map[string]string{"filesystem": "fs1", "hardQuota": "1Gi"}
	id := e.createBucket(t, params)
	if id != e.weka.GUID+"/"+claim {
		t.Fatalf("bucket id %q", id)
	}
	b := e.weka.Buckets[claim]
	if b == nil || b.FS != "fs1" || *b.HardQuota != 1<<30 {
		t.Fatalf("WEKA bucket %+v", b)
	}

	// Retry with the same parameters: OK.
	resp, err := e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: id, Parameters: params})
	if err != nil {
		t.Fatal(err)
	}
	s3 := resp.GetBucketInfo().GetS3()
	if s3.GetBucketName() != claim || s3.GetEndpoint() != "https://s3.example:9000" || s3.GetRegion() != "us-east-1" ||
		s3.GetAddressingStyle().GetStyle() != cosi.S3AddressingStyle_PATH {
		t.Fatalf("bucket info %v", s3)
	}

	// Same name, different parameters: AlreadyExists.
	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: id, Parameters: map[string]string{"hardQuota": "2Gi"}})
	wantCode(t, err, codes.AlreadyExists)
	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: id, Parameters: map[string]string{"filesystem": "fs2"}})
	wantCode(t, err, codes.AlreadyExists)
}

func TestCreateBucketReappliesLostQuota(t *testing.T) {
	e := newEnv(t)
	params := map[string]string{"hardQuota": "1Gi"}
	e.weka.SkipQuota = true // first attempt dies between bucket and quota
	id := e.createBucket(t, params)
	e.weka.SkipQuota = false
	if _, err := e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: id, Parameters: params}); err != nil {
		t.Fatal(err)
	}
	if q := e.weka.Buckets[claim].HardQuota; q == nil || *q != 1<<30 {
		t.Fatalf("quota not re-applied: %v", q)
	}
}

func TestCreateBucketErrors(t *testing.T) {
	e := newEnv(t)
	e.weka.OtherTenantBuckets[claim] = true
	_, err := e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: e.weka.GUID + "/" + claim})
	wantCode(t, err, codes.AlreadyExists)

	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: "other-guid/" + claim})
	wantCode(t, err, codes.FailedPrecondition)

	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: claim, Parameters: map[string]string{"bogus": "1"}})
	wantCode(t, err, codes.InvalidArgument)

	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: claim, Protocols: []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_AZURE}}})
	wantCode(t, err, codes.InvalidArgument)
	if len(e.weka.Buckets) != 0 {
		t.Fatal("invalid requests must not create buckets")
	}

	// A filesystem that does not exist is final: COSI must not retry it forever.
	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: "new-bucket", Parameters: map[string]string{"filesystem": wekatest.MissingFS}})
	wantCode(t, err, codes.InvalidArgument)
	if !strings.Contains(err.Error(), wekatest.MissingFS) || strings.Contains(err.Error(), "The given filesystem") {
		t.Fatalf("status should name the class's filesystem, not carry WEKA's message: %v", err)
	}

	// Without a filesystem in the class, a missing filesystem is WEKA's S3 default: a cluster
	// fault, retried until fixed.
	e.weka.FailClass["createS3Bucket"] = "FilesystemDoesNotExistException"
	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: "new-bucket"})
	wantCode(t, err, codes.Internal)

	e.weka.Fail["createS3Bucket"] = true
	_, err = e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: "new-bucket"})
	wantCode(t, err, codes.Internal)
	if strings.Contains(err.Error(), "secret backend detail") {
		t.Fatalf("backend message leaked into status: %v", err)
	}
}

func TestGetBucket(t *testing.T) {
	e := newEnv(t)
	e.weka.Buckets["pre1"] = &wekatest.Bucket{FS: "default"}
	resp, err := e.p.DriverGetBucket(e.ctx, &cosi.DriverGetBucketRequest{BucketId: "pre1"})
	if err != nil || resp.GetBucketInfo().GetS3().GetBucketName() != "pre1" {
		t.Fatalf("pre1: %v %v", resp, err)
	}
	// A GUID would make DriverDeleteBucket treat the static bucket as dynamic and destroy it.
	_, err = e.p.DriverGetBucket(e.ctx, &cosi.DriverGetBucketRequest{BucketId: e.weka.GUID + "/pre1"})
	wantCode(t, err, codes.InvalidArgument)
	_, err = e.p.DriverGetBucket(e.ctx, &cosi.DriverGetBucketRequest{BucketId: "missing"})
	wantCode(t, err, codes.NotFound)
}

// COSI: a static bucket that does not match the class parameters is AlreadyExists; unset ones match.
func TestGetBucketParams(t *testing.T) {
	e := newEnv(t)
	quota := uint64(100 << 20)
	e.weka.Buckets["pre1"] = &wekatest.Bucket{FS: "fs2", HardQuota: &quota}
	e.weka.Buckets["pre2"] = &wekatest.Bucket{FS: "fs2"}
	for _, tc := range []struct {
		id     string
		params map[string]string
		code   codes.Code
	}{
		{"pre1", nil, codes.OK},
		{"pre1", map[string]string{"filesystem": "fs2", "hardQuota": "100Mi"}, codes.OK},
		{"pre1", map[string]string{"filesystem": "fs1"}, codes.AlreadyExists},
		{"pre1", map[string]string{"hardQuota": "10Gi"}, codes.AlreadyExists},
		{"pre2", map[string]string{"hardQuota": "100Mi"}, codes.AlreadyExists},
	} {
		_, err := e.p.DriverGetBucket(e.ctx, &cosi.DriverGetBucketRequest{BucketId: tc.id, Parameters: tc.params})
		if status.Code(err) != tc.code {
			t.Errorf("%s %v: err = %v, want %s", tc.id, tc.params, err, tc.code)
		}
	}
	if *e.weka.Buckets["pre1"].HardQuota != quota || e.weka.Buckets["pre2"].HardQuota != nil {
		t.Error("a static bucket was changed")
	}
}

func TestDeleteBucket(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	e.weka.Buckets[claim].NotEmpty = true
	_, err := e.p.DriverDeleteBucket(e.ctx, &cosi.DriverDeleteBucketRequest{BucketId: id})
	wantCode(t, err, codes.FailedPrecondition)

	// A filesystem removed on WEKA is retried on delete, so the Bucket can still go once WEKA is fixed.
	e.weka.FailClass["destroyS3Bucket"] = "FilesystemDoesNotExistException"
	_, err = e.p.DriverDeleteBucket(e.ctx, &cosi.DriverDeleteBucketRequest{BucketId: id})
	wantCode(t, err, codes.Internal)

	e.weka.Buckets[claim].NotEmpty = false
	for range 2 { // second call: already gone → OK
		if _, err := e.p.DriverDeleteBucket(e.ctx, &cosi.DriverDeleteBucketRequest{BucketId: id}); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.weka.Buckets) != 0 {
		t.Fatal("bucket not deleted")
	}
}

func TestGrantIssuesKeyOnce(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	first, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	if n := e.weka.Count("ensureS3UserKeys"); n != 1 {
		t.Fatalf("ensureS3UserKeys called %d times, want 1", n)
	}
	c1, c2 := first.GetCredentials(), second.GetCredentials()
	if c1.GetS3().GetAccessSecretKey() == "" || c1.GetS3().GetAccessSecretKey() != c2.GetS3().GetAccessSecretKey() ||
		c1.GetS3().GetAccessSecretKey() != e.weka.Keys[userName(account)] {
		t.Fatalf("re-grant returned another key: %v vs %v (WEKA %s)", c1, c2, e.weka.Keys[userName(account)])
	}
	if c1.GetCertificateAuthority() != testCA {
		t.Fatalf("CA %q", c1.GetCertificateAuthority())
	}
	if got := second.GetBuckets(); len(got) != 1 || got[0].GetBucketId() != id || got[0].GetBucketInfo().GetS3().GetBucketName() != claim {
		t.Fatalf("granted buckets %v", got)
	}
	if e.weka.Attached[userName(account)] != policyName(account) || !strings.Contains(e.weka.Policies[policyName(account)], "arn:aws:s3:::"+claim) {
		t.Fatalf("policy %v attached %v", e.weka.Policies, e.weka.Attached)
	}

	// Drift: someone detached the policy. A re-grant repairs it without rotating the key.
	delete(e.weka.Attached, userName(account))
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	if e.weka.Attached[userName(account)] == "" || e.weka.Count("ensureS3UserKeys") != 1 {
		t.Fatal("re-grant must repair the policy and not rotate the key")
	}
}

func TestGrantRetryAfterLostStoreRotatesOnce(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	// The credential write fails, as if the driver crashed after ensureS3UserKeys.
	failed := false
	e.kube.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, errors.New("apiserver down")
	})
	_, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	wantCode(t, err, codes.Internal)

	resp, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	if n := e.weka.Count("ensureS3UserKeys"); n != 2 {
		t.Fatalf("ensureS3UserKeys called %d times, want 2", n)
	}
	if resp.GetCredentials().GetS3().GetAccessSecretKey() != e.weka.Keys[userName(account)] {
		t.Fatal("returned key is not the current WEKA key")
	}
}

func TestGrantReissuesKeyForRecreatedUser(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	first, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	// The user is deleted out of band (or the cluster rebuilt): the stored key is dead.
	delete(e.weka.Users, userName(account))
	delete(e.weka.Keys, userName(account))
	second, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	if n := e.weka.Count("ensureS3UserKeys"); n != 2 {
		t.Fatalf("ensureS3UserKeys called %d times, want 2 (once per user)", n)
	}
	key := second.GetCredentials().GetS3().GetAccessSecretKey()
	if key == first.GetCredentials().GetS3().GetAccessSecretKey() || key != e.weka.Keys[userName(account)] {
		t.Fatalf("re-grant returned %q, WEKA has %q", key, e.weka.Keys[userName(account)])
	}
	cred, err := e.p.creds.Get(e.ctx, account)
	if err != nil || cred.SecretKey != key {
		t.Fatalf("stored credential not replaced: %v", err)
	}
}

func TestGrantRefusesOtherCluster(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	e.storeFromOtherCluster(t) // class secret repointed after the grant
	_, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	wantCode(t, err, codes.FailedPrecondition)
	if n := e.weka.Count("ensureS3UserKeys"); n != 1 {
		t.Fatalf("ensureS3UserKeys called %d times, want 1 (no re-issue on another cluster)", n)
	}
}

func TestDeleteStaticBucketKeepsIt(t *testing.T) {
	e := newEnv(t)
	e.weka.Buckets["pre1"] = &wekatest.Bucket{} // made with the weka CLI, adopted as a static bucket
	if _, err := e.p.DriverDeleteBucket(e.ctx, &cosi.DriverDeleteBucketRequest{BucketId: "pre1"}); err != nil {
		t.Fatal(err)
	}
	if n := e.weka.Count("destroyS3Bucket"); n != 0 {
		t.Fatalf("static bucket destroyed (%d calls)", n)
	}
}

func TestGrantKeepsReissuedKeyWhenPolicyFails(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	// The user is deleted out of band; the re-grant re-creates it, then the policy step fails.
	delete(e.weka.Users, userName(account))
	delete(e.weka.Keys, userName(account))
	e.weka.Fail["addS3Policy"] = true
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err == nil {
		t.Fatal("want the injected policy failure")
	}
	// The retry sees "user exists" but must still return the key WEKA now holds.
	resp, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetCredentials().GetS3().GetAccessSecretKey(); got != e.weka.Keys[userName(account)] {
		t.Fatalf("retry returned %q, WEKA has %q", got, e.weka.Keys[userName(account)])
	}
}

func TestGrantRecoversWhenReissueFails(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	// The user is gone on WEKA; the re-grant re-creates it, then issuing its key fails.
	delete(e.weka.Users, userName(account))
	delete(e.weka.Keys, userName(account))
	e.weka.Fail["ensureS3UserKeys"] = true
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err == nil {
		t.Fatal("want the injected key failure")
	}
	// The retry sees "user exists"; it must not fall back to the dead stored key.
	resp, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetCredentials().GetS3().GetAccessSecretKey(); got != e.weka.Keys[userName(account)] {
		t.Fatalf("retry returned %q, WEKA has %q", got, e.weka.Keys[userName(account)])
	}
}

func TestGrantConflicts(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	ro := grantReq(nil, id)
	ro.Buckets[0].ObjectDataAccessMode.Mode = cosi.AccessMode_READ_ONLY
	_, err := e.p.DriverGrantBucketAccess(e.ctx, ro)
	wantCode(t, err, codes.AlreadyExists)

	_, err = e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, "other-guid/"+claim))
	wantCode(t, err, codes.FailedPrecondition)

	sa := grantReq(nil, id)
	sa.AuthenticationType.Type = cosi.AuthenticationType_SERVICE_ACCOUNT
	_, err = e.p.DriverGrantBucketAccess(e.ctx, sa)
	wantCode(t, err, codes.InvalidArgument)

	_, err = e.p.DriverGrantBucketAccess(e.ctx, grantReq(map[string]string{"hardQuota": "1Gi"}, id))
	wantCode(t, err, codes.InvalidArgument)
}

func TestRevoke(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	req := revokeReq()
	for range 2 { // second call: everything already gone → OK
		if _, err := e.p.DriverRevokeBucketAccess(e.ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if e.weka.Users[userName(account)] || e.weka.Policies[policyName(account)] != "" {
		t.Fatal("user or policy left on WEKA")
	}
	if cred, err := e.p.creds.Get(e.ctx, account); err != nil || cred != nil {
		t.Fatalf("stored credential left behind: %v", err)
	}
}

func TestRevokeRefusesOtherCluster(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	// The key was issued by another cluster than the one the class secret now points to.
	e.storeFromOtherCluster(t)
	_, err := e.p.DriverRevokeBucketAccess(e.ctx, revokeReq())
	wantCode(t, err, codes.FailedPrecondition)
	if !e.weka.Users[userName(account)] || e.weka.Count("deleteUser") != 0 {
		t.Fatal("revoke must not touch WEKA")
	}
	if cred, err := e.p.creds.Get(e.ctx, account); err != nil || cred == nil {
		t.Fatalf("stored credential deleted: %v", err)
	}
}

func TestRevokeRefusesBucketOfOtherClusterWithoutStoredKey(t *testing.T) {
	e := newEnv(t)
	req := revokeReq()
	req.Buckets = []*cosi.DriverRevokeBucketAccessRequest_AccessedBucket{{BucketId: "other-guid/" + claim}}
	_, err := e.p.DriverRevokeBucketAccess(e.ctx, req)
	wantCode(t, err, codes.FailedPrecondition)
	if e.weka.Count("deleteUser") != 0 {
		t.Fatal("revoke must not touch WEKA")
	}
}

func TestGrantAndRevokeRefuseOtherOrg(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	// The class secret now logs in to another org of the same cluster.
	e.editStored(t, func(c *credstore.Cred) { c.Organization = "other-org" })
	_, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id))
	wantCode(t, err, codes.FailedPrecondition)
	_, err = e.p.DriverRevokeBucketAccess(e.ctx, revokeReq())
	wantCode(t, err, codes.FailedPrecondition)
	if e.weka.Count("deleteUser") != 0 || e.weka.Count("ensureS3UserKeys") != 1 {
		t.Fatal("nothing may change on WEKA for another org")
	}
}

func TestRevokeIgnoresUnsupportedAuth(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, nil)
	if _, err := e.p.DriverGrantBucketAccess(e.ctx, grantReq(nil, id)); err != nil {
		t.Fatal(err)
	}
	req := revokeReq()
	req.AuthenticationType = &cosi.AuthenticationType{Type: cosi.AuthenticationType_SERVICE_ACCOUNT}
	if _, err := e.p.DriverRevokeBucketAccess(e.ctx, req); err != nil {
		t.Fatalf("revoke must not validate the auth type: %v", err)
	}
	if e.weka.Users[userName(account)] || e.weka.Policies[policyName(account)] != "" {
		t.Fatal("user or policy left on WEKA")
	}
	if cred, err := e.p.creds.Get(e.ctx, account); err != nil || cred != nil {
		t.Fatalf("stored credential left behind: %v", err)
	}
}

func TestCreateBucketWithoutQuotaRejectsExistingQuota(t *testing.T) {
	e := newEnv(t)
	id := e.createBucket(t, map[string]string{"hardQuota": "1Gi"})
	_, err := e.p.DriverCreateBucket(e.ctx, &cosi.DriverCreateBucketRequest{BucketId: id})
	wantCode(t, err, codes.AlreadyExists)
}

func TestGenerateAccessIdRejectsBucketOfOtherCluster(t *testing.T) {
	e := newEnv(t)
	_, err := e.p.DriverGenerateBucketAccessId(e.ctx, &cosi.DriverGenerateBucketAccessIdRequest{
		AccountName: account,
		Buckets:     []*cosi.DriverGrantBucketAccessRequest_AccessRequestedBucket{{BucketId: "other-guid/" + claim}}})
	wantCode(t, err, codes.FailedPrecondition)
}

func TestGenerateAccessIdChecksPreviews(t *testing.T) {
	e := newEnv(t)
	gen := func(p cosi.ObjectProtocol_Type, a cosi.AuthenticationType_Type) error {
		_, err := e.p.DriverGenerateBucketAccessId(e.ctx, &cosi.DriverGenerateBucketAccessIdRequest{
			AccountName:        account,
			Protocol:           &cosi.ObjectProtocol{Type: p},
			AuthenticationType: &cosi.AuthenticationType{Type: a}})
		return err
	}
	if err := gen(cosi.ObjectProtocol_UNKNOWN, cosi.AuthenticationType_UNKNOWN); err != nil {
		t.Fatalf("no previews: %v", err)
	}
	if err := gen(cosi.ObjectProtocol_S3, cosi.AuthenticationType_KEY); err != nil {
		t.Fatalf("S3 and Key: %v", err)
	}
	wantCode(t, gen(cosi.ObjectProtocol_AZURE, cosi.AuthenticationType_KEY), codes.InvalidArgument)
	wantCode(t, gen(cosi.ObjectProtocol_S3, cosi.AuthenticationType_SERVICE_ACCOUNT), codes.InvalidArgument)
}

func TestGenerateAccessIdNeedsClusterSecret(t *testing.T) {
	e := newEnv(t)
	_, err := e.p.DriverGenerateBucketAccessId(e.ctx, &cosi.DriverGenerateBucketAccessIdRequest{
		AccountName: account, Parameters: map[string]string{"secretName": "absent"}})
	wantCode(t, err, codes.FailedPrecondition)
}

func TestClassSecret(t *testing.T) {
	e := newEnv(t)
	bad := clusterSecret("wrong", e.weka.Endpoint())
	bad.Data["password"] = []byte("nope")
	if _, err := e.kube.CoreV1().Secrets(ns).Create(e.ctx, bad, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.DriverGenerateBucketId(e.ctx, &cosi.DriverGenerateBucketIdRequest{Name: claim, Parameters: map[string]string{"secretName": "wrong"}})
	wantCode(t, err, codes.Unauthenticated)

	_, err = e.p.DriverGenerateBucketId(e.ctx, &cosi.DriverGenerateBucketIdRequest{Name: claim, Parameters: map[string]string{"secretName": "absent"}})
	wantCode(t, err, codes.FailedPrecondition)

	if _, err = e.p.DriverGenerateBucketId(e.ctx, &cosi.DriverGenerateBucketIdRequest{Name: claim}); err != nil {
		t.Fatal(err)
	}
	e.weka.APIMinor = 3
	_, err = e.p.DriverGenerateBucketId(e.ctx, &cosi.DriverGenerateBucketIdRequest{Name: claim,
		Parameters: map[string]string{"secretName": "weka", "secretNamespace": ns}})
	if err != nil {
		t.Fatalf("cached cluster must not be re-checked: %v", err)
	}
	other := clusterSecret("old", e.weka.Endpoint())
	if _, err = e.kube.CoreV1().Secrets(ns).Create(e.ctx, other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err = e.p.DriverGenerateBucketId(e.ctx, &cosi.DriverGenerateBucketIdRequest{Name: claim, Parameters: map[string]string{"secretName": "old"}})
	wantCode(t, err, codes.FailedPrecondition)
	if !strings.Contains(err.Error(), "APIv3.4") {
		t.Fatalf("version error should name the minimum: %v", err)
	}
}

func TestConcurrentConnectLogsInOnce(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := e.p.cluster(e.ctx, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := e.weka.Count("login"); n != 1 {
		t.Fatalf("login called %d times, want 1", n)
	}
}
