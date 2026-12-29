package weka

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// MinAPIMinor is the lowest APIv3 minor the driver needs: ensureS3UserKeys is V3_4 (WEKA 5.1.30).
const MinAPIMinor = 4

// APIVersion returns the server's APIv3 major and minor version. It needs no login.
func (c *Client) APIVersion(ctx context.Context) (major, minor int, err error) {
	var info struct {
		Major int `json:"api_major_version"`
		Minor int `json:"api_minor_version"`
	}
	err = c.rpc(ctx, "apiInfo", map[string]any{}, &info, "")
	return info.Major, info.Minor, err
}

// CurrentOrg returns the id of the WEKA organization the client is logged in to, as WEKA reports
// it (getCurrentUser org_id), so spellings of the org name in the Secret don't matter.
func (c *Client) CurrentOrg(ctx context.Context) (string, error) {
	var u struct {
		OrgID json.RawMessage `json:"org_id"`
	}
	if err := c.call(ctx, "getCurrentUser", map[string]any{}, &u); err != nil {
		return "", err
	}
	if len(u.OrgID) == 0 || string(u.OrgID) == "null" {
		return "", errors.New("weka getCurrentUser returned no org_id")
	}
	return strings.Trim(string(u.OrgID), `"`), nil
}

// ClusterGUID returns the cluster GUID.
func (c *Client) ClusterGUID(ctx context.Context) (string, error) {
	var s struct {
		GUID string `json:"guid"`
	}
	if err := c.call(ctx, "getStatusSummary", map[string]any{}, &s); err != nil {
		return "", err
	}
	if s.GUID == "" {
		return "", errors.New("weka getStatusSummary returned an empty guid")
	}
	return s.GUID, nil
}

// Bucket is one S3 bucket of the caller's tenant.
type Bucket struct {
	Name           string  `json:"name"`
	FS             string  `json:"fs"`
	HardLimitBytes *uint64 `json:"hard_limit_bytes"`
}

// CreateBucket creates an S3 bucket. Empty fs means the S3 cluster default; nil quota means none.
func (c *Client) CreateBucket(ctx context.Context, name, fs string, hardQuota *uint64) error {
	p := map[string]any{"name": name}
	if fs != "" {
		p["fs_name"] = fs
	}
	if hardQuota != nil {
		p["hard_quota"] = *hardQuota
	}
	return c.call(ctx, "createS3Bucket", p, nil)
}

// SetBucketQuota sets a bucket's hard quota in bytes.
func (c *Client) SetBucketQuota(ctx context.Context, name string, hardQuota uint64) error {
	return c.call(ctx, "setS3BucketQuota", map[string]any{"name": name, "hard_quota": hardQuota}, nil)
}

// DestroyBucket deletes an S3 bucket and its data directory; a missing bucket is not an error.
func (c *Client) DestroyBucket(ctx context.Context, name string) error {
	err := c.call(ctx, "destroyS3Bucket", map[string]any{"name": name}, nil)
	if hasS3Code(err, "NoSuchBucket") {
		return nil
	}
	return err
}

// ListBuckets lists the buckets of the caller's tenant.
func (c *Client) ListBuckets(ctx context.Context) ([]Bucket, error) {
	var out []Bucket
	err := c.call(ctx, "listS3Buckets", map[string]any{}, &out)
	return out, err
}

// EnsureS3User creates a user with the S3 role in the caller's organization if it is missing, and
// reports whether it did.
func (c *Client) EnsureS3User(ctx context.Context, username string) (created bool, err error) {
	// The password is never used: S3 access goes through the key pair. The prefix meets WEKA's
	// complexity rules.
	raw := make([]byte, 24)
	if _, err = rand.Read(raw); err != nil {
		return false, err
	}
	password := "Aa1-" + base64.RawURLEncoding.EncodeToString(raw) // ggignore: random per user, never stored
	err = c.call(ctx, "createUser", map[string]any{"username": username, "password": password, "role": "S3"}, nil)
	if isUserExists(err) {
		return false, nil
	}
	return err == nil, err
}

// DeleteUser deletes a user of the caller's organization; a missing user is not an error.
func (c *Client) DeleteUser(ctx context.Context, username string) error {
	err := c.call(ctx, "deleteUser", map[string]any{"username": username}, nil)
	if hasMessage(err, "UserDeletionFailed", "unknown username") {
		return nil
	}
	return err
}

// AddS3Policy creates or replaces an IAM policy.
func (c *Client) AddS3Policy(ctx context.Context, name, content string) error {
	return c.call(ctx, "addS3Policy", map[string]any{"name": name, "content": content}, nil)
}

// AttachS3Policy makes name the only policy attached to user.
func (c *Client) AttachS3Policy(ctx context.Context, name, user string) error {
	return c.call(ctx, "attachS3Policy", map[string]any{"name": name, "user": user}, nil)
}

// RemoveS3Policy deletes an IAM policy, detaching it from its users; a missing policy is not an
// error.
func (c *Client) RemoveS3Policy(ctx context.Context, name string) error {
	err := c.call(ctx, "removeS3Policy", map[string]any{"name": name}, nil)
	// XMinioAdminNoSuchPolicy on WEKA 6.1.1; older versions are unverified, so also accept the usual text.
	var e *Error
	if hasS3Code(err, "NoSuchPolicy") || errors.As(err, &e) && strings.Contains(strings.ToLower(e.Message), "does not exist") {
		return nil
	}
	return err
}

// RotateS3UserKeys issues a new S3 key pair for the user (WEKA's ensureS3UserKeys); any previous key
// stops working.
func (c *Client) RotateS3UserKeys(ctx context.Context, user string) (accessKey, secretKey string, err error) {
	var k struct {
		AccessKey string `json:"access_key"`
		SecretKey string `json:"secret_key"`
	}
	err = c.call(ctx, "ensureS3UserKeys", map[string]any{"user_name": user}, &k)
	return k.AccessKey, k.SecretKey, err
}

// IsBucketOwnedByYou: the caller's tenant already has a bucket with this name.
func IsBucketOwnedByYou(err error) bool { return hasS3Code(err, "BucketAlreadyOwnedByYou") }

// IsBucketNameTaken: another tenant owns a bucket with this name.
func IsBucketNameTaken(err error) bool { return hasS3Code(err, "InvalidBucketName") }

// IsBucketNotEmpty: the bucket still holds objects or versions.
func IsBucketNotEmpty(err error) bool { return hasS3Code(err, "BucketNotEmpty") }

// IsFilesystemMissing reports a createS3Bucket error for a filesystem that does not exist.
func IsFilesystemMissing(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Class == "FilesystemDoesNotExistException"
}

func isUserExists(err error) bool { return hasMessage(err, "UserCreationFailed", "already in use") }
