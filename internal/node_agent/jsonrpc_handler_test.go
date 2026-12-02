package node_agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONRPCHandlerTimeoutSeconds(t *testing.T) {
	dir, err := os.MkdirTemp("", "na") // short path: unix socket paths are limited to ~104 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	slowContainer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1500 * time.Millisecond):
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":true}`))
		case <-r.Context().Done():
		}
	})}
	go func() { _ = slowContainer.Serve(ln) }()
	t.Cleanup(func() { _ = slowContainer.Close() })

	const id = "0b6c3f6e-3c1a-4c55-9a8e-2f1d5a7b9c10"
	svc := NewWekaJSONRPCService()
	svc.clients[id] = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	a := &NodeAgent{
		token:          "tok",
		lastTokenPull:  time.Now(),
		containersData: containersData{data: map[string]*ContainerInfo{id: {containerId: id}}},
		jsonrpcService: svc,
	}

	for _, tt := range []struct {
		timeout string
		want    int
	}{
		{timeout: "2", want: http.StatusOK},
		{timeout: "1", want: http.StatusInternalServerError},
	} {
		t.Run("timeout_seconds="+tt.timeout, func(t *testing.T) {
			body := `{"container_id":"` + id + `","method":"ssd_proxy_add_virtual_drive","timeout_seconds":` + tt.timeout + `}`
			req := httptest.NewRequest(http.MethodPost, "/jsonrpc", strings.NewReader(body))
			req.Header.Set("Authorization", "Token tok")
			rec := httptest.NewRecorder()
			a.jsonrpcHandler(rec, req)
			if rec.Code != tt.want {
				t.Errorf("got status %d, body: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestJSONRPCHandlerUnregisteredContainer(t *testing.T) {
	tests := []struct {
		name string
		body string
		want int
	}{
		{name: "without name", body: `{"container_id":"uid","method":"cluster_identity"}`, want: http.StatusNotFound},
		{name: "with name", body: `{"container_id":"0b6c3f6e-3c1a-4c55-9a8e-2f1d5a7b9c10","method":"cluster_identity","weka_container_name":"drives0"}`, want: http.StatusInternalServerError},
		{name: "non-uuid id", body: `{"container_id":"../../x","method":"cluster_identity","weka_container_name":"drives0"}`, want: http.StatusBadRequest},
		{name: "path in name", body: `{"container_id":"0b6c3f6e-3c1a-4c55-9a8e-2f1d5a7b9c10","method":"cluster_identity","weka_container_name":"../drives0"}`, want: http.StatusBadRequest},
		{name: "dot-dot name", body: `{"container_id":"0b6c3f6e-3c1a-4c55-9a8e-2f1d5a7b9c10","method":"cluster_identity","weka_container_name":".."}`, want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &NodeAgent{
				token:          "tok",
				lastTokenPull:  time.Now(),
				containersData: containersData{data: map[string]*ContainerInfo{}},
				jsonrpcService: NewWekaJSONRPCService(),
			}
			req := httptest.NewRequest(http.MethodPost, "/jsonrpc", strings.NewReader(tt.body))
			req.Header.Set("Authorization", "Token tok")
			rec := httptest.NewRecorder()
			a.jsonrpcHandler(rec, req)
			if rec.Code != tt.want {
				t.Errorf("got status %d, body: %s", rec.Code, rec.Body.String())
			}
		})
	}
}
