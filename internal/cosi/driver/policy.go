package driver

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

// maxPolicyBytes is WEKA's IAM policy content limit.
const maxPolicyBytes = 2048

// bucketAccess is the access requested for one bucket.
type bucketAccess struct {
	id                                     string // COSI bucket id
	bucket                                 string // WEKA bucket name
	objectData, objectMetadata, bucketMeta cosi.AccessMode_Mode
}

// S3 actions per access mode. WEKA accepts exact action names only (no wildcards like s3:Get*).
// ANY grants nothing (least privilege, as COSI recommends).
var (
	objectDataActions = map[cosi.AccessMode_Mode][]string{
		cosi.AccessMode_READ_ONLY:  {"s3:GetObject"},
		cosi.AccessMode_WRITE_ONLY: {"s3:PutObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts"},
		cosi.AccessMode_READ_WRITE: {"s3:GetObject", "s3:PutObject", "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts", "s3:DeleteObject"},
	}
	objectMetadataActions = map[cosi.AccessMode_Mode][]string{
		cosi.AccessMode_READ_ONLY:  {"s3:GetObjectTagging"},
		cosi.AccessMode_WRITE_ONLY: {"s3:PutObjectTagging"},
		cosi.AccessMode_READ_WRITE: {"s3:GetObjectTagging", "s3:PutObjectTagging", "s3:DeleteObjectTagging"},
	}
	bucketMetadataActions = map[cosi.AccessMode_Mode][]string{
		cosi.AccessMode_READ_ONLY:  {"s3:GetBucketTagging", "s3:GetBucketLocation"},
		cosi.AccessMode_WRITE_ONLY: {"s3:PutBucketTagging"},
		cosi.AccessMode_READ_WRITE: {"s3:GetBucketTagging", "s3:PutBucketTagging", "s3:GetBucketLocation"},
	}
)

// validMode: every action map has the same keys, so objectDataActions stands for all three.
func validMode(m cosi.AccessMode_Mode) bool {
	_, ok := objectDataActions[m]
	return ok || m == cosi.AccessMode_ANY
}

type statement struct {
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource []string `json:"Resource"`
}

// buildPolicy returns the IAM policy for accesses. Buckets that need the same actions on the
// same resource kind share one statement, which keeps multi-bucket policies under 2048 bytes.
func buildPolicy(accesses []bucketAccess) (string, error) {
	var stmts []statement
	add := func(actions []string, resource string) {
		if len(actions) == 0 {
			return
		}
		actions = slices.Sorted(slices.Values(actions))
		for i := range stmts {
			if slices.Equal(stmts[i].Action, actions) && strings.HasSuffix(stmts[i].Resource[0], "/*") == strings.HasSuffix(resource, "/*") {
				stmts[i].Resource = append(stmts[i].Resource, resource)
				return
			}
		}
		stmts = append(stmts, statement{Effect: "Allow", Action: actions, Resource: []string{resource}})
	}
	for _, a := range accesses {
		for _, m := range []cosi.AccessMode_Mode{a.objectData, a.objectMetadata, a.bucketMeta} {
			if !validMode(m) {
				return "", fmt.Errorf("bucket %q: unsupported access mode %s", a.bucket, m)
			}
		}
		arn := "arn:aws:s3:::" + a.bucket
		add(slices.Concat(objectDataActions[a.objectData], objectMetadataActions[a.objectMetadata]), arn+"/*")
		var bucketActions []string
		if a.objectData == cosi.AccessMode_READ_ONLY || a.objectData == cosi.AccessMode_READ_WRITE {
			bucketActions = append(bucketActions, "s3:ListBucket")
		}
		add(append(bucketActions, bucketMetadataActions[a.bucketMeta]...), arn)
	}
	if len(stmts) == 0 {
		return "", fmt.Errorf("the requested access modes grant nothing")
	}
	out, err := json.Marshal(struct {
		Version   string      `json:"Version"`
		Statement []statement `json:"Statement"`
	}{"2012-10-17", stmts})
	if err != nil {
		return "", err
	}
	if len(out) > maxPolicyBytes {
		return "", fmt.Errorf("access policy for %d buckets is %d bytes, over the WEKA limit of %d: request fewer buckets", len(accesses), len(out), maxPolicyBytes)
	}
	return string(out), nil
}
