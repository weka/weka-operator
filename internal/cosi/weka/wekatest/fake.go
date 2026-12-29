// Package wekatest is an in-memory WEKA APIv3 JSON-RPC server for tests.
package wekatest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/weka/weka-operator/internal/cosi/weka"
)

// Username is the fake's login user.
const Username = "admin"

// Bucket is a fake bucket.
type Bucket struct {
	FS        string
	HardQuota *uint64
	NotEmpty  bool
}

// Server is a fake WEKA cluster. Lock Mu to read or change its state while it runs.
type Server struct {
	*httptest.Server

	Mu                 sync.Mutex
	GUID               string
	OrgID              string // getCurrentUser org_id
	APIMinor           int
	Password           string
	Buckets            map[string]*Bucket
	OtherTenantBuckets map[string]bool
	Users              map[string]bool
	Policies           map[string]string // name -> content
	Attached           map[string]string // user -> policy
	Keys               map[string]string // user -> secret key
	// Fail makes the next call of a method fail with an internal error.
	Fail map[string]bool
	// FailClass makes the next call of a method fail with the given WEKA exception class.
	FailClass map[string]string
	// SkipQuota makes createS3Bucket ignore hard_quota, like a crash between bucket and quota.
	SkipQuota bool

	eos map[string][]byte // exactly-once answers by "<id>/<method>"
	// ExpiresIn is the access token lifetime in seconds reported at login.
	ExpiresIn int
	// ExpireNext makes the next authenticated call answer "token expired".
	ExpireNext bool

	calls  []string // methods called, in order
	tokens int
}

// MissingFS is a filesystem name createS3Bucket rejects as not existing, as WEKA does.
const MissingFS = "no-such-fs"

// New starts a fake cluster with user Username, password "secret".
func New() *Server {
	s := &Server{
		GUID: "11111111-2222-3333-4444-555555555555", OrgID: "OrgId<0>", APIMinor: 8, ExpiresIn: 300, Password: "secret",
		Buckets: map[string]*Bucket{}, OtherTenantBuckets: map[string]bool{}, Users: map[string]bool{},
		Policies: map[string]string{}, Attached: map[string]string{}, Keys: map[string]string{},
		Fail: map[string]bool{}, FailClass: map[string]string{}, eos: map[string][]byte{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Endpoint is host:port of the fake.
func (s *Server) Endpoint() string { return strings.TrimPrefix(s.URL, "http://") }

// Count returns how many times method was called.
func (s *Server) Count(method string) int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c == method {
			n++
		}
	}
	return n
}

type rpcErr struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
}

func s3Err(code string) *rpcErr {
	return &rpcErr{Code: -32098, Message: code, Data: map[string]any{
		"error": code, "exceptionClass": []string{"S3OperationFailed", "NonRetriableException"},
	}}
}

func classErr(class, msg string) *rpcErr {
	return &rpcErr{Code: -32098, Message: msg, Data: map[string]any{"exceptionClass": []string{class, "OperationFailedException"}}}
}

// eosMethods are the APIv3 methods the driver uses that WEKA marks UseEOS.
var eosMethods = map[string]bool{
	"createUser": true, "deleteUser": true, "createS3Bucket": true, "destroyS3Bucket": true,
	"setS3BucketQuota": true, "addS3Policy": true, "attachS3Policy": true, "removeS3Policy": true,
	"ensureS3UserKeys": true,
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params map[string]any  `json:"params"`
	}
	if r.URL.Path != weka.JRPCPath || json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	// Like WEKA, write methods are exactly-once: a request id seen before for the same method
	// gets the stored answer back without running again (key "<id>/<method>", any client).
	eosKey := ""
	if eosMethods[req.Method] {
		eosKey = string(req.ID) + "/" + req.Method
		if cached, ok := s.eos[eosKey]; ok {
			_, _ = w.Write(cached)
			return
		}
	}
	s.calls = append(s.calls, req.Method)

	write := func(result any, e *rpcErr) {
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if e != nil {
			resp["error"] = e
		} else {
			resp["result"] = result
		}
		raw, _ := json.Marshal(resp)
		if eosKey != "" {
			s.eos[eosKey] = raw
		}
		_, _ = w.Write(raw)
	}
	if s.Fail[req.Method] {
		delete(s.Fail, req.Method)
		write(nil, classErr("InternalError", "secret backend detail"))
		return
	}
	if class := s.FailClass[req.Method]; class != "" {
		delete(s.FailClass, req.Method)
		write(nil, classErr(class, "secret backend detail"))
		return
	}
	str := func(k string) string { v, _ := req.Params[k].(string); return v }

	switch req.Method {
	case "apiInfo":
		write(map[string]any{"api_major_version": 3, "api_minor_version": s.APIMinor}, nil)
		return
	case "login":
		if str("username") != Username || str("password") != s.Password {
			write(nil, classErr("AuthenticationFailed", "bad password"))
			return
		}
		s.tokens++
		write(map[string]any{"access_token": fmt.Sprintf("tok-%d", s.tokens), "expires_in": s.ExpiresIn}, nil)
		return
	}

	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(tok, "tok-") {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if s.ExpireNext {
		s.ExpireNext = false
		write(nil, &rpcErr{Code: weka.CodeUnauthorized, Message: "token expired"})
		return
	}

	switch req.Method {
	case "getStatusSummary":
		write(map[string]any{"guid": s.GUID}, nil)
	case "getCurrentUser":
		write(map[string]any{"username": Username, "org_id": s.OrgID}, nil)
	case "createS3Bucket":
		name := str("name")
		if s.OtherTenantBuckets[name] {
			write(nil, s3Err("InvalidBucketName"))
			return
		}
		if s.Buckets[name] != nil {
			write(nil, s3Err("BucketAlreadyOwnedByYou"))
			return
		}
		if str("fs_name") == MissingFS {
			write(nil, classErr("FilesystemDoesNotExistException", `The given filesystem "`+MissingFS+`" does not exist.`))
			return
		}
		b := &Bucket{FS: str("fs_name")}
		if b.FS == "" {
			b.FS = "default"
		}
		if q, ok := req.Params["hard_quota"].(float64); ok && !s.SkipQuota {
			u := uint64(q)
			b.HardQuota = &u
		}
		s.Buckets[name] = b
		write(nil, nil)
	case "setS3BucketQuota":
		b := s.Buckets[str("name")]
		if b == nil {
			write(nil, s3Err("NoSuchBucket"))
			return
		}
		u := uint64(req.Params["hard_quota"].(float64))
		b.HardQuota = &u
		write(nil, nil)
	case "destroyS3Bucket":
		b := s.Buckets[str("name")]
		switch {
		case b == nil:
			write(nil, s3Err("NoSuchBucket"))
		case b.NotEmpty:
			write(nil, s3Err("BucketNotEmpty"))
		default:
			delete(s.Buckets, str("name"))
			write(nil, nil)
		}
	case "listS3Buckets":
		out := []map[string]any{}
		for name, b := range s.Buckets {
			out = append(out, map[string]any{"name": name, "fs": b.FS, "hard_limit_bytes": b.HardQuota})
		}
		write(out, nil)
	case "createUser":
		if s.Users[str("username")] {
			write(nil, classErr("UserCreationFailed", "Username already in use"))
			return
		}
		s.Users[str("username")] = true
		write(nil, nil)
	case "deleteUser":
		if !s.Users[str("username")] {
			write(nil, classErr("UserDeletionFailed", "unknown username"))
			return
		}
		delete(s.Users, str("username"))
		delete(s.Keys, str("username"))
		delete(s.Attached, str("username"))
		write(nil, nil)
	case "addS3Policy":
		s.Policies[str("name")] = str("content")
		write(nil, nil)
	case "attachS3Policy":
		if s.Policies[str("name")] == "" || !s.Users[str("user")] {
			write(nil, s3Err("XMinioAdminNoSuchPolicy"))
			return
		}
		s.Attached[str("user")] = str("name")
		write(nil, nil)
	case "removeS3Policy":
		if _, ok := s.Policies[str("name")]; !ok {
			write(nil, s3Err("XMinioAdminNoSuchPolicy"))
			return
		}
		delete(s.Policies, str("name"))
		for u, p := range s.Attached {
			if p == str("name") {
				delete(s.Attached, u)
			}
		}
		write(nil, nil)
	case "ensureS3UserKeys":
		u := str("user_name")
		if !s.Users[u] {
			write(nil, classErr("UserNotFound", "no such user"))
			return
		}
		s.Keys[u] = fmt.Sprintf("secret-%d", len(s.calls))
		write(map[string]any{"access_key": "AK-" + u, "secret_key": s.Keys[u]}, nil)
	default:
		write(nil, &rpcErr{Code: -32601, Message: "method not found"})
	}
}
