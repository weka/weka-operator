package weka_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/weka/weka-operator/internal/cosi/weka"
	"github.com/weka/weka-operator/internal/cosi/weka/wekatest"
)

func deadEndpoint(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func newClient(t *testing.T, endpoints ...string) *weka.Client {
	t.Helper()
	c, err := weka.New(weka.Config{Username: wekatest.Username, Password: "secret", Endpoints: endpoints, Scheme: "http"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLoginOnceAndReuseToken(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	c := newClient(t, f.Endpoint())
	ctx := context.Background()
	for range 3 {
		if guid, err := c.ClusterGUID(ctx); err != nil || guid != f.GUID {
			t.Fatalf("ClusterGUID = %q, %v", guid, err)
		}
	}
	if n := f.Count("login"); n != 1 {
		t.Fatalf("login called %d times, want 1", n)
	}
}

func TestReloginOnExpiredToken(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	c := newClient(t, f.Endpoint())
	f.ExpireNext = true
	if _, err := c.ClusterGUID(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := f.Count("login"); n != 2 {
		t.Fatalf("login called %d times, want 2 (initial + after 401)", n)
	}
}

func TestReloginBeforeExpiry(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	f.ExpiresIn = 1 // inside the relogin margin: every call logs in
	c := newClient(t, f.Endpoint())
	for range 2 {
		if _, err := c.ClusterGUID(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.Count("login"); n != 2 {
		t.Fatalf("login called %d times, want 2", n)
	}
}

func TestEndpointFailover(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	c := newClient(t, deadEndpoint(t), f.Endpoint())
	if _, err := c.ClusterGUID(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestUnreachable(t *testing.T) {
	c := newClient(t, deadEndpoint(t))
	if _, err := c.ClusterGUID(context.Background()); !errors.Is(err, weka.ErrUnreachable) {
		t.Fatalf("err = %v, want ErrUnreachable", err)
	}
}

func TestBadPassword(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	f.Password = "other"
	c := newClient(t, f.Endpoint())
	if _, err := c.ClusterGUID(context.Background()); !errors.Is(err, weka.ErrAuth) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestAPIVersionNeedsNoLogin(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	f.APIMinor = 3
	major, minor, err := newClient(t, f.Endpoint()).APIVersion(context.Background())
	if err != nil || major != 3 || minor != 3 {
		t.Fatalf("APIVersion = %d.%d, %v", major, minor, err)
	}
	if f.Count("login") != 0 {
		t.Fatal("apiInfo must not log in")
	}
}

func TestErrorPredicates(t *testing.T) {
	f := wekatest.New()
	defer f.Close()
	c := newClient(t, f.Endpoint())
	ctx := context.Background()

	if err := c.CreateBucket(ctx, "b1", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateBucket(ctx, "b1", "", nil); !weka.IsBucketOwnedByYou(err) {
		t.Fatalf("second create: %v", err)
	}
	f.OtherTenantBuckets["taken"] = true
	if err := c.CreateBucket(ctx, "taken", "", nil); !weka.IsBucketNameTaken(err) {
		t.Fatalf("create taken: %v", err)
	}
	f.Buckets["b1"].NotEmpty = true
	if err := c.DestroyBucket(ctx, "b1"); !weka.IsBucketNotEmpty(err) {
		t.Fatalf("destroy non-empty: %v", err)
	}
	if err := c.DestroyBucket(ctx, "missing"); err != nil {
		t.Fatalf("destroy missing: %v", err)
	}
	if created, err := c.EnsureS3User(ctx, "u"); err != nil || !created {
		t.Fatalf("first user ensure: %v %v", created, err)
	}
	if created, err := c.EnsureS3User(ctx, "u"); err != nil || created {
		t.Fatalf("second user ensure: %v %v", created, err)
	}
	if err := c.DeleteUser(ctx, "nobody"); err != nil {
		t.Fatalf("delete unknown user: %v", err)
	}
	if err := c.RemoveS3Policy(ctx, "nope"); err != nil {
		t.Fatalf("remove missing policy: %v", err)
	}

	f.Fail["listS3Buckets"] = true
	_, err := c.ListBuckets(ctx)
	var werr *weka.Error
	if !errors.As(err, &werr) || werr.Class != "InternalError" || werr.Method != "listS3Buckets" {
		t.Fatalf("injected failure: %#v", err)
	}
}

func TestInsecureSkipVerify(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"api_major_version":3,"api_minor_version":7}}`))
	}))
	defer srv.Close()
	ep := strings.TrimPrefix(srv.URL, "https://")
	for _, insecure := range []bool{false, true} {
		c, err := weka.New(weka.Config{Username: "u", Password: "p", Endpoints: []string{ep}, InsecureSkipVerify: insecure})
		if err != nil {
			t.Fatal(err)
		}
		_, minor, err := c.APIVersion(context.Background())
		if insecure && (err != nil || minor != 7) {
			t.Fatalf("insecure: got %d, %v", minor, err)
		}
		if !insecure && err == nil {
			t.Fatal("an untrusted self-signed certificate must be rejected by default")
		}
	}
}

func TestNotLeaderTriesNextEndpoint(t *testing.T) {
	notLeader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32098,"message":"not leader","data":{"exceptionClass":["NotLeaderException"]}}}`))
	}))
	defer notLeader.Close()
	f := wekatest.New()
	defer f.Close()
	c, err := weka.New(weka.Config{Username: wekatest.Username, Password: f.Password, Scheme: "http",
		Endpoints: []string{strings.TrimPrefix(notLeader.URL, "http://"), f.Endpoint()}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ClusterGUID(context.Background()); err != nil {
		t.Fatalf("want the call served by the leader endpoint: %v", err)
	}
}

func TestAllNotLeaderIsUnreachableNotAuth(t *testing.T) {
	notLeader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"x","error":{"code":-32098,"message":"not leader","data":{"exceptionClass":["NotLeaderException"]}}}`))
	}))
	defer notLeader.Close()
	c, err := weka.New(weka.Config{Username: "u", Password: "p", Scheme: "http", Endpoints: []string{strings.TrimPrefix(notLeader.URL, "http://")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ClusterGUID(context.Background())
	if !errors.Is(err, weka.ErrUnreachable) || errors.Is(err, weka.ErrAuth) {
		t.Fatalf("want ErrUnreachable, not ErrAuth: %v", err)
	}
}

func TestCurrentOrg(t *testing.T) {
	for raw, want := range map[string]string{`"OrgId<3>"`: "OrgId<3>", `3`: "3"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Method == "login" {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"x","result":{"access_token":"t","expires_in":300}}`))
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"x","result":{"org_id":` + raw + `}}`))
		}))
		c, err := weka.New(weka.Config{Username: "u", Password: "p", Scheme: "http", Endpoints: []string{strings.TrimPrefix(srv.URL, "http://")}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.CurrentOrg(context.Background())
		srv.Close()
		if err != nil || got != want {
			t.Fatalf("org_id %s: got %q, %v; want %q", raw, got, err, want)
		}
	}
}

// Each WEKA call is a span named after its method, with the endpoint that answered; the params
// (login carries the password) never reach the span.
func TestCallSpansCarryNoParams(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	defer otel.SetTracerProvider(prev)

	f := wekatest.New()
	defer f.Close()
	c := newClient(t, f.Endpoint())
	if _, err := c.ClusterGUID(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A failed call shows as an error with WEKA's class, not its message ("secret backend detail").
	f.Fail["getStatusSummary"] = true
	_, _ = c.ClusterGUID(context.Background())
	failed := false
	names := map[string]bool{}
	for _, s := range rec.Ended() {
		names[s.Name()] = true
		if s.Status().Code == codes.Error {
			failed = true
			if s.Status().Description != "InternalError" {
				t.Errorf("span %s status = %q, want the WEKA error class", s.Name(), s.Status().Description)
			}
		}
		for _, a := range s.Attributes() {
			if strings.Contains(a.Value.Emit(), "secret") {
				t.Errorf("span %s attribute %s carries the password", s.Name(), a.Key)
			}
		}
		for _, e := range s.Events() {
			for _, a := range e.Attributes {
				if strings.Contains(a.Value.Emit(), "secret") {
					t.Errorf("span %s event %s carries the password", s.Name(), e.Name)
				}
			}
		}
	}
	if !failed {
		t.Error("the failed call's span has no error status")
	}
	if !names["weka.login"] || len(names) < 2 {
		t.Errorf("spans = %v, want weka.login and the GUID call", names)
	}
}
