package driver

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	cosi "sigs.k8s.io/container-object-storage-interface/proto"
)

const (
	anyM = cosi.AccessMode_ANY
	ro   = cosi.AccessMode_READ_ONLY
	wo   = cosi.AccessMode_WRITE_ONLY
	rw   = cosi.AccessMode_READ_WRITE
)

// grants flattens a policy into "resource action" lines, sorted.
func grants(t *testing.T, policy string) []string {
	t.Helper()
	var doc struct {
		Version   string
		Statement []statement
	}
	if err := json.Unmarshal([]byte(policy), &doc); err != nil || doc.Version != "2012-10-17" {
		t.Fatalf("bad policy %s: %v", policy, err)
	}
	var out []string
	for _, s := range doc.Statement {
		if s.Effect != "Allow" {
			t.Fatalf("statement effect %q", s.Effect)
		}
		for _, r := range s.Resource {
			for _, a := range s.Action {
				out = append(out, strings.TrimPrefix(r, "arn:aws:s3:::")+" "+a)
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestPolicyModes(t *testing.T) {
	tests := []struct {
		name         string
		data, om, bm cosi.AccessMode_Mode
		want         []string
	}{
		{"data RO", ro, anyM, anyM, []string{"b s3:ListBucket", "b/* s3:GetObject"}},
		{"data WO", wo, anyM, anyM, []string{"b/* s3:AbortMultipartUpload", "b/* s3:ListMultipartUploadParts", "b/* s3:PutObject"}},
		{"data RW", rw, anyM, anyM, []string{"b s3:ListBucket", "b/* s3:AbortMultipartUpload", "b/* s3:DeleteObject", "b/* s3:GetObject", "b/* s3:ListMultipartUploadParts", "b/* s3:PutObject"}},
		{"object metadata RO", anyM, ro, anyM, []string{"b/* s3:GetObjectTagging"}},
		{"object metadata WO", anyM, wo, anyM, []string{"b/* s3:PutObjectTagging"}},
		{"object metadata RW", anyM, rw, anyM, []string{"b/* s3:DeleteObjectTagging", "b/* s3:GetObjectTagging", "b/* s3:PutObjectTagging"}},
		{"bucket metadata RO", anyM, anyM, ro, []string{"b s3:GetBucketLocation", "b s3:GetBucketTagging"}},
		{"bucket metadata WO", anyM, anyM, wo, []string{"b s3:PutBucketTagging"}},
		{"bucket metadata RW", anyM, anyM, rw, []string{"b s3:GetBucketLocation", "b s3:GetBucketTagging", "b s3:PutBucketTagging"}},
		{"RO data and metadata share statements", ro, ro, ro, []string{"b s3:GetBucketLocation", "b s3:GetBucketTagging", "b s3:ListBucket", "b/* s3:GetObject", "b/* s3:GetObjectTagging"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := buildPolicy([]bucketAccess{{bucket: "b", objectData: tt.data, objectMetadata: tt.om, bucketMeta: tt.bm}})
			if err != nil {
				t.Fatal(err)
			}
			if got := grants(t, p); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v\nwant %v", got, tt.want)
			}
		})
	}
}

func TestPolicyMergesBuckets(t *testing.T) {
	p, err := buildPolicy([]bucketAccess{
		{bucket: "a", objectData: rw, objectMetadata: anyM, bucketMeta: anyM},
		{bucket: "b", objectData: rw, objectMetadata: anyM, bucketMeta: anyM},
		{bucket: "c", objectData: ro, objectMetadata: anyM, bucketMeta: anyM},
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Statement []statement }
	_ = json.Unmarshal([]byte(p), &doc)
	// a+b objects (RW), c objects (RO), a+b+c bucket (ListBucket)
	if len(doc.Statement) != 3 {
		t.Fatalf("want 3 statements, got %d: %s", len(doc.Statement), p)
	}
	got := grants(t, p)
	for _, want := range []string{"a/* s3:DeleteObject", "b/* s3:DeleteObject", "c/* s3:GetObject", "c s3:ListBucket"} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
	if slices.Contains(got, "c/* s3:DeleteObject") {
		t.Fatal("RO bucket got DeleteObject")
	}
}

func TestPolicyLimits(t *testing.T) {
	if _, err := buildPolicy([]bucketAccess{{bucket: "b", objectData: anyM, objectMetadata: anyM, bucketMeta: anyM}}); err == nil {
		t.Fatal("all-ANY access must be rejected: it grants nothing")
	}
	if _, err := buildPolicy([]bucketAccess{{bucket: "b", objectData: cosi.AccessMode_UNKNOWN, objectMetadata: anyM, bucketMeta: anyM}}); err == nil {
		t.Fatal("UNKNOWN mode must be rejected")
	}
	var many []bucketAccess
	for i := range 40 {
		many = append(many, bucketAccess{bucket: fmt.Sprintf("bc-%08d-0000-0000-0000-000000000000", i), objectData: rw, objectMetadata: anyM, bucketMeta: anyM})
	}
	if _, err := buildPolicy(many); err == nil || !strings.Contains(err.Error(), "2048") {
		t.Fatalf("40 buckets: err = %v, want the 2048-byte limit", err)
	}
	if p, err := buildPolicy(many[:10]); err != nil || len(p) > maxPolicyBytes {
		t.Fatalf("10 buckets: %d bytes, %v", len(p), err)
	}
}
