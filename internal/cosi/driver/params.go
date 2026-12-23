package driver

import (
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"

	"github.com/weka/weka-operator/internal/cosi/clusters"
	"github.com/weka/weka-operator/internal/cosi/credstore"
)

// BucketClass parameters.
const (
	paramFilesystem = "filesystem"
	paramHardQuota  = "hardQuota"
)

var (
	bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	// Account IDs become WEKA usernames and, prefixed with "cosi-", policy names (≤128 chars).
	accountIDRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,121}[a-z0-9])?$`)
)

type bucketParams struct {
	filesystem string
	hardQuota  *uint64
}

// parseBucketParams validates BucketClass parameters; unknown keys are InvalidArgument.
func parseBucketParams(params map[string]string) (bucketParams, error) {
	var p bucketParams
	for k, v := range params {
		switch {
		case clusters.IsParam(k):
		case k == paramFilesystem:
			p.filesystem = v
		case k == paramHardQuota:
			q, err := resource.ParseQuantity(v)
			if err != nil || q.Sign() <= 0 {
				return p, status.Errorf(codes.InvalidArgument, "%s %q must be a positive quantity such as 10Gi", paramHardQuota, v)
			}
			bytes := uint64(q.Value()) // positive, checked above
			p.hardQuota = &bytes
		default:
			return p, status.Errorf(codes.InvalidArgument, "unknown BucketClass parameter %q", k)
		}
	}
	return p, nil
}

// validateAccessParams validates BucketAccessClass parameters; only the secret reference is known.
func validateAccessParams(params map[string]string) error {
	for k := range params {
		if !clusters.IsParam(k) {
			return status.Errorf(codes.InvalidArgument, "unknown BucketAccessClass parameter %q", k)
		}
	}
	return nil
}

func validateProtocols(protocols []*cosi.ObjectProtocol) error {
	for _, p := range protocols {
		if p.GetType() != cosi.ObjectProtocol_S3 {
			return status.Errorf(codes.InvalidArgument, "protocol %s is not supported, only S3", p.GetType())
		}
	}
	return nil
}

func validateBucketName(name string) error {
	if !bucketNameRe.MatchString(name) || strings.Contains(name, "..") {
		return status.Errorf(codes.InvalidArgument, "%q is not a valid S3 bucket name (3-63 lowercase letters, digits, '.', '-')", name)
	}
	return nil
}

func validateAccountID(id string) error {
	// The id also names the stored-key Secret weka-cosi-<id>, which must be a DNS subdomain.
	if !accountIDRe.MatchString(id) || len(validation.IsDNS1123Subdomain(credstore.SecretPrefix+id)) > 0 {
		return status.Errorf(codes.InvalidArgument, "%q is not a valid account id (at most 123 lowercase letters, digits, '.', '-', forming a DNS subdomain)", id)
	}
	return nil
}

// bucketID is "<clusterGUID>/<bucket name>": the GUID stops a bucket being granted through a
// class that points at another cluster.
func bucketID(guid, name string) string { return guid + "/" + name }

// parseBucketID splits a bucket id. A plain name (static Bucket) has no GUID and belongs to the
// cluster of the class secret.
func parseBucketID(id string) (guid, name string, err error) {
	name = id
	if i := strings.LastIndex(id, "/"); i >= 0 {
		guid, name = id[:i], id[i+1:]
	}
	return guid, name, validateBucketName(name)
}

// checkGUID rejects a bucket id that names another cluster than the class secret's. It is
// FailedPrecondition, which the sidecar retries, so pointing the secret back recovers.
func checkGUID(id, guid, clusterGUID string) error {
	if guid != "" && guid != clusterGUID {
		return status.Errorf(codes.FailedPrecondition, "bucket %q belongs to WEKA cluster %s, but the class secret points to cluster %s", id, guid, clusterGUID)
	}
	return nil
}

// checkBuckets runs parseBucketID and checkGUID on every bucket. lenient skips invalid ids (revoke:
// grant never accepted them).
func checkBuckets[B interface{ GetBucketId() string }](buckets []B, clusterGUID string, lenient bool) error {
	for _, b := range buckets {
		guid, _, err := parseBucketID(b.GetBucketId())
		if err != nil && lenient {
			continue
		}
		if err == nil {
			err = checkGUID(b.GetBucketId(), guid, clusterGUID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
