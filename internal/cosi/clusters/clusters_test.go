package clusters

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/weka/weka-operator/internal/cosi/weka/wekatest"
)

func TestReconnectRereadsGUID(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	kube := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "weka", ResourceVersion: "1"},
		Data: map[string][]byte{
			"username": []byte(wekatest.Username), "password": []byte(f.Password),
			"endpoints": []byte(f.Endpoint()), "scheme": []byte("http"), "s3Endpoint": []byte("https://s3:9000"),
		},
	})
	c := New(kube, "weka", "ns")
	ctx := context.Background()
	if _, err := c.Get(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, nil); err != nil || f.Count("login") != 1 {
		t.Fatalf("within the window the cached cluster must be reused: logins=%d err=%v", f.Count("login"), err)
	}

	// The same Secret now reaches a rebuilt cluster with a new GUID.
	defer func(d time.Duration) { reconnectAfter = d }(reconnectAfter)
	reconnectAfter = 0
	f.Mu.Lock()
	f.GUID = "rebuilt-guid"
	f.Mu.Unlock()
	cl, err := c.Get(ctx, nil)
	if err != nil || cl.GUID != "rebuilt-guid" {
		t.Fatalf("after the window the GUID must be re-read: %v %v", cl, err)
	}
}
