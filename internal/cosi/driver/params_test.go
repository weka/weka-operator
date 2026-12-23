package driver

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseBucketParams(t *testing.T) {
	p, err := parseBucketParams(map[string]string{"filesystem": "fs1", "hardQuota": "1Gi", "secretName": "s", "secretNamespace": "ns"})
	if err != nil || p.filesystem != "fs1" || p.hardQuota == nil || *p.hardQuota != 1<<30 {
		t.Fatalf("got %+v, %v", p, err)
	}
	if p, _ := parseBucketParams(map[string]string{"hardQuota": "500M"}); *p.hardQuota != 500_000_000 {
		t.Fatalf("500M = %d", *p.hardQuota)
	}
	for _, bad := range []map[string]string{
		{"hardQuota": "lots"},
		{"hardQuota": "0"},
		{"hardQuota": "-1Gi"},
		{"versioning": "on"},
	} {
		if _, err := parseBucketParams(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%v: err = %v, want InvalidArgument", bad, err)
		}
	}
	if err := validateAccessParams(map[string]string{"filesystem": "x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("filesystem on an access class: %v", err)
	}
	if err := validateAccessParams(map[string]string{"secretName": "s"}); err != nil {
		t.Error(err)
	}
}

func TestBucketIDs(t *testing.T) {
	id := bucketID("g-1", "bc-abc")
	if guid, name, err := parseBucketID(id); err != nil || guid != "g-1" || name != "bc-abc" {
		t.Fatalf("parse %q = %q %q %v", id, guid, name, err)
	}
	if guid, name, err := parseBucketID("pre1"); err != nil || guid != "" || name != "pre1" {
		t.Fatalf("plain name: %q %q %v", guid, name, err)
	}
	for _, bad := range []string{"", "ab", "UPPER", "g/-x-", "g/a..b", "g/" + string(make([]byte, 64))} {
		if _, _, err := parseBucketID(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: err = %v, want InvalidArgument", bad, err)
		}
	}
	if err := checkGUID("x", "other", "mine"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("cross-cluster: %v", err)
	}
	if checkGUID("x", "", "mine") != nil || checkGUID("x", "mine", "mine") != nil {
		t.Error("same cluster or plain name must pass")
	}
}

func TestAccountIDs(t *testing.T) {
	if err := validateAccountID("ba-0b6b1c3e-7c1d-4e0e-9f4a-5d8e2c1b9a77"); err != nil {
		t.Fatal(err)
	}
	long := make([]byte, 124)
	for i := range long {
		long[i] = 'a'
	}
	for _, bad := range []string{"", "Ba-x", "a/b", "-a", string(long)} {
		if err := validateAccountID(bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestAccountIDMustNameASecret(t *testing.T) {
	for _, id := range []string{"a..b", "a.-b", "a-.b"} {
		if err := validateAccountID(id); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: err = %v, want InvalidArgument", id, err)
		}
	}
	if err := validateAccountID("ba-0b6b1c3e-7c1d-4e0e-9f4a-5d8e2c1b9a77"); err != nil {
		t.Fatal(err)
	}
}
