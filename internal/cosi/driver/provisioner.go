// Package driver implements the COSI Identity and Provisioner gRPC services on WEKA S3.
package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"

	"github.com/weka/go-weka-observability/instrumentation"

	"github.com/weka/weka-operator/internal/cosi/clusters"
	"github.com/weka/weka-operator/internal/cosi/credstore"
	"github.com/weka/weka-operator/internal/cosi/weka"
)

// region is what S3 clients are told; WEKA accepts any region.
const region = "us-east-1"

// Identity serves DriverGetInfo.
type Identity struct {
	cosi.UnimplementedIdentityServer
	Name string
}

// DriverGetInfo returns the driver name and S3 as the only protocol.
func (i *Identity) DriverGetInfo(context.Context, *cosi.DriverGetInfoRequest) (*cosi.DriverGetInfoResponse, error) {
	return &cosi.DriverGetInfoResponse{
		Name:               i.Name,
		SupportedProtocols: []*cosi.ObjectProtocol{{Type: cosi.ObjectProtocol_S3}},
	}, nil
}

// Provisioner serves the bucket and access RPCs.
type Provisioner struct {
	cosi.UnimplementedProvisionerServer
	clusters *clusters.Cache
	creds    *credstore.Store
	// mu serializes grants and revokes, so a key is issued and stored by one call at a time.
	// ponytail: global lock, per-account locks if grant throughput matters
	mu sync.Mutex
}

// NewProvisioner returns a Provisioner over the cluster cache and credential store.
func NewProvisioner(c *clusters.Cache, s *credstore.Store) *Provisioner {
	return &Provisioner{clusters: c, creds: s}
}

// cluster returns the cluster the class parameters select.
func (p *Provisioner) cluster(ctx context.Context, params map[string]string) (*clusters.Cluster, error) {
	c, err := p.clusters.Get(ctx, params)
	if err != nil {
		return nil, toStatus(ctx, err, "connect to WEKA")
	}
	return c, nil
}

// resolveBucket parses a bucket id and returns the class secret's cluster, which must be the one
// the id names, and the bucket name.
func (p *Provisioner) resolveBucket(ctx context.Context, id string, params map[string]string) (*clusters.Cluster, string, error) {
	guid, name, err := parseBucketID(id)
	if err != nil {
		return nil, "", err
	}
	c, err := p.cluster(ctx, params)
	if err != nil {
		return nil, "", err
	}
	return c, name, checkGUID(id, guid, c.GUID)
}

func s3Info(c *clusters.Cluster, name string) *cosi.BucketInfo {
	return &cosi.BucketInfo{S3: &cosi.S3BucketInfo{
		BucketName:      name,
		Endpoint:        c.S3Endpoint,
		Region:          region,
		AddressingStyle: &cosi.S3AddressingStyle{Style: cosi.S3AddressingStyle_PATH},
	}}
}

// DriverGenerateBucketId returns "<clusterGUID>/<name>" without writing anything.
func (p *Provisioner) DriverGenerateBucketId(ctx context.Context, req *cosi.DriverGenerateBucketIdRequest) (*cosi.DriverGenerateBucketIdResponse, error) {
	if err := validateBucketName(req.GetName()); err != nil {
		return nil, err
	}
	if err := validateProtocols(req.GetProtocols()); err != nil {
		return nil, err
	}
	if _, err := parseBucketParams(req.GetParameters()); err != nil {
		return nil, err
	}
	c, err := p.cluster(ctx, req.GetParameters())
	if err != nil {
		return nil, err
	}
	return &cosi.DriverGenerateBucketIdResponse{BucketId: bucketID(c.GUID, req.GetName())}, nil
}

// DriverCreateBucket creates the bucket, treating an existing bucket with the same filesystem and
// quota as success.
func (p *Provisioner) DriverCreateBucket(ctx context.Context, req *cosi.DriverCreateBucketRequest) (*cosi.DriverCreateBucketResponse, error) {
	if err := validateProtocols(req.GetProtocols()); err != nil {
		return nil, err
	}
	params, err := parseBucketParams(req.GetParameters())
	if err != nil {
		return nil, err
	}
	c, name, err := p.resolveBucket(ctx, req.GetBucketId(), req.GetParameters())
	if err != nil {
		return nil, err
	}

	err = c.Client.CreateBucket(ctx, name, params.filesystem, params.hardQuota)
	switch {
	case err == nil:
	case weka.IsBucketNameTaken(err):
		return nil, status.Errorf(codes.AlreadyExists, "bucket name %q is used by another WEKA tenant", name)
	case params.filesystem != "" && weka.IsFilesystemMissing(err):
		// Final, so COSI stops retrying: a retry gets the same answer. Only for a filesystem the class
		// names: without one, WEKA's S3 default is missing, a cluster fault to retry once fixed. Only
		// here: elsewhere a filesystem removed on WEKA is a fault to retry (a stuck delete must finish).
		logError(ctx, err, "create bucket")
		return nil, status.Errorf(codes.InvalidArgument, "filesystem %q does not exist on WEKA: fix the BucketClass and re-create the claim", params.filesystem)
	case weka.IsBucketOwnedByYou(err):
		if adoptErr := adoptExisting(ctx, c, name, params); adoptErr != nil {
			return nil, adoptErr
		}
	default:
		return nil, toStatus(ctx, err, "create bucket")
	}
	instrumentation.CurrentSpanLogger(ctx).Info("bucket ready", "bucket", name, "cluster", c.GUID)
	return &cosi.DriverCreateBucketResponse{BucketInfo: s3Info(c, name)}, nil
}

// adoptExisting accepts an existing bucket only if it matches the requested parameters. WEKA sets
// the quota after creating the bucket, so a missing quota is re-applied rather than a mismatch.
func adoptExisting(ctx context.Context, c *clusters.Cluster, name string, params bucketParams) error {
	b, err := findBucket(ctx, c, name)
	if err != nil {
		return err
	}
	if b == nil {
		return status.Errorf(codes.AlreadyExists, "bucket %q exists but is not listed for this tenant", name)
	}
	if params.filesystem != "" && b.FS != params.filesystem {
		return status.Errorf(codes.AlreadyExists, "bucket %q exists on filesystem %q, not %q", name, b.FS, params.filesystem)
	}
	if params.hardQuota == nil {
		// no quota requested: an existing quota is a different bucket
		if b.HardLimitBytes != nil && *b.HardLimitBytes != 0 {
			return status.Errorf(codes.AlreadyExists, "bucket %q exists with hard quota %d bytes, but none was requested", name, *b.HardLimitBytes)
		}
		return nil
	}
	if b.HardLimitBytes == nil || *b.HardLimitBytes == 0 {
		return toStatus(ctx, c.Client.SetBucketQuota(ctx, name, *params.hardQuota), "set bucket quota")
	}
	if *b.HardLimitBytes != *params.hardQuota {
		return status.Errorf(codes.AlreadyExists, "bucket %q exists with hard quota %d bytes, not %d", name, *b.HardLimitBytes, *params.hardQuota)
	}
	return nil
}

func findBucket(ctx context.Context, c *clusters.Cluster, name string) (*weka.Bucket, error) {
	buckets, err := c.Client.ListBuckets(ctx)
	if err != nil {
		return nil, toStatus(ctx, err, "list buckets")
	}
	for i := range buckets {
		if buckets[i].Name == name {
			return &buckets[i], nil
		}
	}
	return nil, nil
}

// DriverGetBucket looks up a statically provisioned bucket by "<guid>/<name>" or plain name.
func (p *Provisioner) DriverGetBucket(ctx context.Context, req *cosi.DriverGetBucketRequest) (*cosi.DriverGetBucketResponse, error) {
	if err := validateProtocols(req.GetProtocols()); err != nil {
		return nil, err
	}
	params, err := parseBucketParams(req.GetParameters())
	if err != nil {
		return nil, err
	}
	// Static ids are plain WEKA bucket names: DriverDeleteBucket recognises static buckets by
	// the missing cluster GUID and never destroys them.
	if guid, _, idErr := parseBucketID(req.GetBucketId()); idErr == nil && guid != "" {
		return nil, status.Errorf(codes.InvalidArgument, "static bucket id %q must be the WEKA bucket name, without a cluster GUID", req.GetBucketId())
	}
	c, name, err := p.resolveBucket(ctx, req.GetBucketId(), req.GetParameters())
	if err != nil {
		return nil, err
	}
	b, err := findBucket(ctx, c, name)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, status.Errorf(codes.NotFound, "bucket %q not found", name)
	}
	// COSI: an existing bucket that does not match the parameters is AlreadyExists. The static bucket
	// is never changed, so an unset parameter matches anything.
	if params.filesystem != "" && b.FS != params.filesystem {
		return nil, status.Errorf(codes.AlreadyExists, "bucket %q is on filesystem %q, not %q", name, b.FS, params.filesystem)
	}
	if params.hardQuota != nil && (b.HardLimitBytes == nil || *b.HardLimitBytes != *params.hardQuota) {
		return nil, status.Errorf(codes.AlreadyExists, "bucket %q does not have the hard quota %d bytes", name, *params.hardQuota)
	}
	return &cosi.DriverGetBucketResponse{BucketInfo: s3Info(c, name)}, nil
}

// DriverDeleteBucket deletes the bucket. A non-empty bucket stays until it is emptied.
func (p *Provisioner) DriverDeleteBucket(ctx context.Context, req *cosi.DriverDeleteBucketRequest) (*cosi.DriverDeleteBucketResponse, error) {
	// Existing (static) buckets have ids without a cluster GUID. They are never destroyed: COSI
	// says Delete should not apply to them, and the class secret may now point at another
	// cluster that has a bucket of the same name.
	if guid, name, err := parseBucketID(req.GetBucketId()); err == nil && guid == "" {
		instrumentation.CurrentSpanLogger(ctx).Warn("static bucket released, not destroyed on WEKA", "bucket", name)
		return &cosi.DriverDeleteBucketResponse{}, nil
	}
	// Parameters are not validated: a class edited after creation must not block the delete.
	c, name, err := p.resolveBucket(ctx, req.GetBucketId(), req.GetParameters())
	if err != nil {
		return nil, err
	}
	err = c.Client.DestroyBucket(ctx, name)
	switch {
	case err == nil:
		instrumentation.CurrentSpanLogger(ctx).Info("bucket deleted", "bucket", name, "cluster", c.GUID)
		return &cosi.DriverDeleteBucketResponse{}, nil
	case weka.IsBucketNotEmpty(err):
		return nil, status.Error(codes.FailedPrecondition, "bucket not empty")
	default:
		return nil, toStatus(ctx, err, "delete bucket")
	}
}

// DriverGenerateBucketAccessId returns the account name as-is; it becomes the WEKA username.
func (p *Provisioner) DriverGenerateBucketAccessId(ctx context.Context, req *cosi.DriverGenerateBucketAccessIdRequest) (*cosi.DriverGenerateBucketAccessIdResponse, error) {
	if err := validateAccountID(req.GetAccountName()); err != nil {
		return nil, err
	}
	// Protocol and authentication type are optional previews of Grant's: reject an unsupported one
	// now rather than at Grant.
	if req.GetProtocol().GetType() != cosi.ObjectProtocol_UNKNOWN {
		if err := validateProtocols([]*cosi.ObjectProtocol{req.GetProtocol()}); err != nil {
			return nil, err
		}
	}
	if a := req.GetAuthenticationType().GetType(); a != cosi.AuthenticationType_UNKNOWN && a != cosi.AuthenticationType_KEY {
		return nil, status.Errorf(codes.InvalidArgument, "authentication type %s is not supported, only Key", a)
	}
	// Fail before the sidecar records an id that revoke could never clean up: no cluster secret
	// resolves, or a bucket belongs to another cluster than the secret's.
	c, err := p.cluster(ctx, req.GetParameters())
	if err != nil {
		return nil, err
	}
	if err := checkBuckets(req.GetBuckets(), c.GUID, false); err != nil {
		return nil, err
	}
	return &cosi.DriverGenerateBucketAccessIdResponse{AccountId: req.GetAccountName()}, nil
}

func validateKeyAuth(protocol *cosi.ObjectProtocol, auth *cosi.AuthenticationType) error {
	if err := validateProtocols([]*cosi.ObjectProtocol{protocol}); err != nil {
		return err
	}
	if auth.GetType() != cosi.AuthenticationType_KEY {
		return status.Errorf(codes.InvalidArgument, "authentication type %s is not supported, only Key", auth.GetType())
	}
	return nil
}

// userName and policyName are the WEKA S3 user and IAM policy of an access. The "cosi-" prefix keeps
// the driver's users apart from every other user of the org it logs in to.
func userName(accountID string) string   { return "cosi-" + accountID }
func policyName(accountID string) string { return "cosi-" + accountID }

// DriverGrantBucketAccess gives one WEKA S3 user (cosi-<account>) one policy over the
// requested buckets and returns its key. The key is issued once and stored; the sidecar
// re-grants on every reconcile, and those calls return the stored key.
func (p *Provisioner) DriverGrantBucketAccess(ctx context.Context, req *cosi.DriverGrantBucketAccessRequest) (*cosi.DriverGrantBucketAccessResponse, error) {
	account := req.GetAccountId()
	if err := validateAccountID(account); err != nil {
		return nil, err
	}
	if err := validateKeyAuth(req.GetProtocol(), req.GetAuthenticationType()); err != nil {
		return nil, err
	}
	if err := validateAccessParams(req.GetParameters()); err != nil {
		return nil, err
	}
	if len(req.GetBuckets()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no buckets requested")
	}
	c, err := p.cluster(ctx, req.GetParameters())
	if err != nil {
		return nil, err
	}

	if bErr := checkBuckets(req.GetBuckets(), c.GUID, false); bErr != nil {
		return nil, bErr
	}

	accesses := make([]bucketAccess, 0, len(req.GetBuckets()))
	resp := &cosi.DriverGrantBucketAccessResponse{}
	for _, b := range req.GetBuckets() {
		_, name, _ := parseBucketID(b.GetBucketId()) //nolint:errcheck // checked by checkBuckets
		accesses = append(accesses, bucketAccess{
			id:             b.GetBucketId(),
			bucket:         name,
			objectData:     b.GetObjectDataAccessMode().GetMode(),
			objectMetadata: b.GetObjectMetadataAccessMode().GetMode(),
			bucketMeta:     b.GetBucketMetadataAccessMode().GetMode(),
		})
		resp.Buckets = append(resp.Buckets, &cosi.DriverGrantBucketAccessResponse_AccessGrantedBucket{
			BucketId: b.GetBucketId(), BucketInfo: s3Info(c, name),
		})
	}
	policy, err := buildPolicy(accesses)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	fingerprint := grantFingerprint(accesses, req.GetParameters())

	p.mu.Lock()
	defer p.mu.Unlock()
	cred, err := p.creds.Get(ctx, account)
	if err != nil {
		return nil, toStatus(ctx, err, "read stored credential")
	}
	if cred != nil && cred.Fingerprint != fingerprint {
		return nil, status.Errorf(codes.AlreadyExists, "access %q was granted with different buckets, modes or parameters", account)
	}
	// Re-issuing here would leave a live user and key on the old cluster or org.
	if iErr := checkIssuedHere(account, cred, c); iErr != nil {
		return nil, iErr
	}
	// Create or repair the user; idempotent.
	created, err := c.Client.EnsureS3User(ctx, userName(account))
	if err != nil {
		return nil, toStatus(ctx, err, "create S3 user")
	}
	// Issue a key only when none is stored, or when the user was just re-created (deleted out of band,
	// cluster rebuilt), which makes the stored key dead. This runs right after the user step, so a
	// failing policy step can't lose the "just created" signal; a crash before the store makes the
	// retry issue once more, and the lost key was never handed out.
	// ponytail: if a create's answer is lost and failover resends it, "user exists" hides the
	// re-create and the dead stored key stays; verify the key with a signed S3 call if this bites.
	if cred != nil && created {
		// The stored key is dead. Drop it first: if issuing or storing the new key fails below,
		// the retry sees no stored key and issues one, instead of returning the dead one.
		if err := p.creds.Delete(ctx, account); err != nil {
			return nil, toStatus(ctx, err, "delete dead credential")
		}
		cred = nil
	}
	if cred == nil {
		access, secret, err := c.Client.RotateS3UserKeys(ctx, userName(account))
		if err != nil {
			return nil, toStatus(ctx, err, "issue S3 keys")
		}
		newCred := credstore.Cred{AccessKey: access, SecretKey: secret, Fingerprint: fingerprint, ClusterGUID: c.GUID, Organization: c.Org}
		if err := p.creds.Create(ctx, account, &newCred); err != nil {
			return nil, toStatus(ctx, err, "store credential")
		}
		cred = &newCred
		instrumentation.CurrentSpanLogger(ctx).Info("access granted", "account", account, "cluster", c.GUID, "buckets", len(accesses))
	}
	// Create or repair the policy; both steps are idempotent (add is an upsert, attach replaces).
	if err := c.Client.AddS3Policy(ctx, policyName(account), policy); err != nil {
		return nil, toStatus(ctx, err, "add S3 policy")
	}
	if err := c.Client.AttachS3Policy(ctx, policyName(account), userName(account)); err != nil {
		return nil, toStatus(ctx, err, "attach S3 policy")
	}
	resp.Credentials = &cosi.CredentialInfo{
		S3:                   &cosi.S3CredentialInfo{AccessKeyId: cred.AccessKey, AccessSecretKey: cred.SecretKey},
		CertificateAuthority: c.CACert,
	}
	return resp, nil
}

// grantFingerprint identifies a grant request: same fingerprint means same buckets, modes and
// parameters, so a stored key may be returned. Its JSON shape must not change, or stored keys
// stop matching their re-grants.
func grantFingerprint(accesses []bucketAccess, params map[string]string) string {
	type bucket struct {
		ID                                     string
		ObjectData, ObjectMetadata, BucketMeta cosi.AccessMode_Mode
	}
	buckets := make([]bucket, 0, len(accesses))
	for _, a := range accesses {
		buckets = append(buckets, bucket{a.id, a.objectData, a.objectMetadata, a.bucketMeta})
	}
	slices.SortFunc(buckets, func(a, b bucket) int { return strings.Compare(a.ID, b.ID) })
	raw, _ := json.Marshal(struct { //nolint:errcheck // strings and ints only: cannot fail
		Params  map[string]string // encoding/json sorts map keys
		Buckets []bucket
	}{params, buckets})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// DriverRevokeBucketAccess deletes the user, its policy and the stored key; each step treats
// "already gone" as done. If the class secret now points to another cluster or org than the one
// that issued the access, revoke refuses: deleting there would find nothing and report success
// while the user and key stay live where they were issued.
func (p *Provisioner) DriverRevokeBucketAccess(ctx context.Context, req *cosi.DriverRevokeBucketAccessRequest) (*cosi.DriverRevokeBucketAccessResponse, error) {
	account := req.GetAccountId()
	if err := validateAccountID(account); err != nil {
		return nil, err
	}
	// Protocol, auth type and parameters are not validated: grant refused anything unsupported, so
	// such an access has nothing to remove, and refusing here would leave it stuck in deletion.
	c, err := p.cluster(ctx, req.GetParameters())
	if err != nil {
		return nil, err
	}
	// The buckets show which cluster the access was granted on, even when no key is stored.
	if bErr := checkBuckets(req.GetBuckets(), c.GUID, true); bErr != nil {
		return nil, bErr
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	cred, err := p.creds.Get(ctx, account)
	if err != nil {
		return nil, toStatus(ctx, err, "read stored credential")
	}
	if iErr := checkIssuedHere(account, cred, c); iErr != nil {
		return nil, iErr
	}
	if err := c.Client.DeleteUser(ctx, userName(account)); err != nil {
		return nil, toStatus(ctx, err, "delete S3 user")
	}
	if err := c.Client.RemoveS3Policy(ctx, policyName(account)); err != nil {
		return nil, toStatus(ctx, err, "remove S3 policy")
	}
	if err := p.creds.Delete(ctx, account); err != nil {
		return nil, toStatus(ctx, err, "delete stored credential")
	}
	instrumentation.CurrentSpanLogger(ctx).Info("access revoked", "account", account, "cluster", c.GUID)
	return &cosi.DriverRevokeBucketAccessResponse{}, nil
}

// checkIssuedHere rejects a stored key issued on another WEKA cluster or org than the class secret's.
func checkIssuedHere(account string, cred *credstore.Cred, c *clusters.Cluster) error {
	if cred == nil || cred.ClusterGUID == c.GUID && cred.Organization == c.Org {
		return nil
	}
	return status.Errorf(codes.FailedPrecondition, "access %q was granted on WEKA cluster %s org %q, but the class secret points to cluster %s org %q",
		account, cred.ClusterGUID, cred.Organization, c.GUID, c.Org)
}
