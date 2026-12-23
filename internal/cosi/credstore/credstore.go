// Package credstore keeps the S3 key issued for each BucketAccess in a driver-namespace Secret.
// WEKA rotates a user's key on every ensureS3UserKeys call and never shows it again, while the
// COSI sidecar re-grants on every reconcile, so the stored key is what re-grants return.
package credstore

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Cred is one issued key with the fingerprint of the grant request it was issued for and the
// GUID of the WEKA cluster that issued it.
type Cred struct {
	AccessKey   string
	SecretKey   string
	Fingerprint string
	ClusterGUID string
	// Organization is the WEKA org the key was issued in; with the GUID it names where the user lives.
	Organization string
}

// Store reads and writes Secrets weka-cosi-<accountID> in one namespace.
type Store struct {
	kube      kubernetes.Interface
	namespace string
}

// New returns a Store over namespace.
func New(kube kubernetes.Interface, namespace string) *Store {
	return &Store{kube: kube, namespace: namespace}
}

// SecretPrefix starts the name of every stored-key Secret.
const SecretPrefix = "weka-cosi-"

func secretName(accountID string) string { return SecretPrefix + accountID }

// Get returns the stored credential, or nil if there is none.
func (s *Store) Get(ctx context.Context, accountID string) (*Cred, error) {
	sec, err := s.kube.CoreV1().Secrets(s.namespace).Get(ctx, secretName(accountID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Cred{
		AccessKey:    string(sec.Data["accessKey"]),
		SecretKey:    string(sec.Data["secretKey"]),
		Fingerprint:  string(sec.Data["fingerprint"]),
		ClusterGUID:  string(sec.Data["clusterGUID"]),
		Organization: string(sec.Data["organization"]),
	}, nil
}

// Create stores a credential. It fails if one is already stored.
func (s *Store) Create(ctx context.Context, accountID string, c *Cred) error {
	_, err := s.kube.CoreV1().Secrets(s.namespace).Create(ctx, secret(accountID, c), metav1.CreateOptions{})
	return err
}

func secret(accountID string, c *Cred) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   secretName(accountID),
			Labels: map[string]string{"app.kubernetes.io/managed-by": "weka-cosi"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"accessKey":    []byte(c.AccessKey),
			"secretKey":    []byte(c.SecretKey),
			"fingerprint":  []byte(c.Fingerprint),
			"clusterGUID":  []byte(c.ClusterGUID),
			"organization": []byte(c.Organization),
		},
	}
}

// Delete removes the stored credential; a missing one is not an error.
func (s *Store) Delete(ctx context.Context, accountID string) error {
	err := s.kube.CoreV1().Secrets(s.namespace).Delete(ctx, secretName(accountID), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
