// Package weka is a minimal WEKA APIv3 JSON-RPC client: login, endpoint failover, and the few S3
// and user methods the COSI driver needs.
package weka

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/weka/go-weka-observability/instrumentation"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	// JRPCPath is the APIv3 JSON-RPC URL path.
	JRPCPath = "/api/v3/jrpc"
	// CodeUnauthorized is the JSON-RPC code WEKA returns for a missing or expired token (HTTP 401).
	CodeUnauthorized = -32094
	// reloginMargin logs in again this long before the access token (5 minutes by default) expires.
	reloginMargin = 30 * time.Second
)

var (
	// ErrUnreachable means no endpoint answered.
	ErrUnreachable = errors.New("weka API unreachable")
	// ErrAuth means the configured user could not log in.
	ErrAuth = errors.New("weka login failed")
)

// Error is a JSON-RPC error returned by WEKA. Message is the backend text: match on it, but never
// put it in a gRPC status, since backend messages may echo request data.
type Error struct {
	Method  string
	Code    int
	Class   string // most specific exception class, e.g. S3OperationFailed
	S3Code  string // S3OperationFailed.error, e.g. NoSuchBucket
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("weka %s failed: %s (code %d)", e.Method, e.Class, e.Code)
}

// Config is how to reach and log in to one WEKA cluster.
type Config struct {
	Username     string
	Password     string
	Organization string
	Endpoints    []string // host:port of the management API
	Scheme       string   // http or https
	CACert       []byte   // PEM; system roots when empty
	// InsecureSkipVerify skips server certificate checks, for WEKA's default self-signed
	// certificate (CN=localhost, no names). Embedded CSI does the same unless trusted HTTPS is
	// enforced.
	InsecureSkipVerify bool
}

// Client talks to one WEKA cluster. It is safe for concurrent use.
type Client struct {
	cfg  Config
	http *http.Client

	ep atomic.Int64 // index of the last endpoint that answered

	mu      sync.Mutex // guards the token; held across login so only one runs
	access  string
	expires time.Time
}

// New validates cfg and returns a client. It does not contact WEKA.
func New(cfg Config) (*Client, error) { //nolint:gocritic // by value: New fills in the default scheme on its own copy
	if len(cfg.Endpoints) == 0 {
		return nil, errors.New("no endpoints")
	}
	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("username and password are required")
	}
	switch cfg.Scheme {
	case "":
		cfg.Scheme = "https"
	case "http", "https":
	default:
		return nil, fmt.Errorf("scheme must be http or https, got %q", cfg.Scheme)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.InsecureSkipVerify} // opt-in per cluster secret
	if len(cfg.CACert) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(cfg.CACert) {
			return nil, errors.New("caCertificate holds no PEM certificate")
		}
		tlsCfg.RootCAs = pool
	}
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // always *http.Transport in the stdlib
	transport.TLSClientConfig = tlsCfg
	return &Client{cfg: cfg, http: &http.Client{Transport: transport, Timeout: 2 * time.Minute}}, nil
}

// call runs an authenticated method, logging in again once if WEKA rejects the token.
func (c *Client) call(ctx context.Context, method string, params, out any) error {
	tok, err := c.token(ctx, false)
	if err != nil {
		return err
	}
	err = c.rpc(ctx, method, params, out, tok)
	var werr *Error
	if errors.As(err, &werr) && werr.Code == CodeUnauthorized {
		if tok, err = c.token(ctx, true); err != nil {
			return err
		}
		err = c.rpc(ctx, method, params, out, tok)
	}
	return err
}

// token returns a valid access token: cached, or from a new login when it is about to expire.
func (c *Client) token(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.access != "" && time.Now().Before(c.expires.Add(-reloginMargin)) {
		return c.access, nil
	}
	var creds struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	err := c.rpc(ctx, "login", map[string]any{
		"username": c.cfg.Username, "password": c.cfg.Password, "org": c.cfg.Organization,
	}, &creds, "")
	var werr *Error
	if errors.Is(err, ErrUnreachable) { // e.g. every endpoint answered NotLeaderException
		return "", err
	}
	if errors.As(err, &werr) {
		return "", fmt.Errorf("%w: %s", ErrAuth, werr.Class)
	}
	if err != nil {
		return "", err
	}
	ttl := time.Duration(creds.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	c.access, c.expires = creds.AccessToken, time.Now().Add(ttl)
	return c.access, nil
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// rpc posts one JSON-RPC request, trying every endpoint from the last good one until one answers.
// Every method sent through rpc must be safe to replay: a request that reached WEKA but whose
// answer was lost (connection reset, timeout, bad response) is sent again to the next endpoint.
func (c *Client) rpc(ctx context.Context, method string, params, out any, tok string) (err error) {
	// The span carries the method, the endpoint that answered and the WEKA error class, never the
	// params (login has the password) nor WEKA's message (it may echo request data).
	ctx, logger := instrumentation.CreateClientLogSpan(ctx, "weka."+method, "method", method)
	defer func() {
		var werr *Error
		switch {
		case errors.As(err, &werr):
			logger.SetAttributes(attribute.String("weka.error_class", werr.Class))
			logger.SetStatus(codes.Error, werr.Class)
		case err != nil:
			logger.SetStatus(codes.Error, err.Error())
		}
		logger.End()
	}()
	// WEKA runs write methods exactly once per "<id>/<method>", across all clients: every call
	// needs its own id. The same body (same id) is resent on failover, so a retry of a request
	// that already ran gets its stored answer instead of running twice.
	rid := make([]byte, 12)
	if _, err = rand.Read(rid); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": hex.EncodeToString(rid), "method": method, "params": params})
	if err != nil {
		return err
	}
	start := int(c.ep.Load())
	var lastErr error
	for i := range c.cfg.Endpoints {
		idx := (start + i) % len(c.cfg.Endpoints)
		resp, err := c.post(ctx, c.cfg.Endpoints[idx], body, tok)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			logger.Debug("WEKA endpoint did not answer", "endpoint", c.cfg.Endpoints[idx], "error", err.Error())
			lastErr = err
			continue
		}
		if resp.Error != nil {
			e := newError(method, resp.Error)
			// Only some WEKA containers serve management calls; the others answer
			// NotLeaderException (e.g. compute containers), so try the next endpoint.
			if e.Class == "NotLeaderException" {
				logger.Debug("WEKA endpoint is not the leader", "endpoint", c.cfg.Endpoints[idx])
				lastErr = e
				continue
			}
			c.ep.Store(int64(idx))
			logger.SetAttributes(attribute.String("weka.endpoint", c.cfg.Endpoints[idx]))
			return e
		}
		c.ep.Store(int64(idx))
		logger.SetAttributes(attribute.String("weka.endpoint", c.cfg.Endpoints[idx]))
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("weka %s: decode result: %w", method, err)
		}
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUnreachable, lastErr)
}

// post sends body to one endpoint. An error means no usable answer came back; the request may
// still have been applied.
func (c *Client) post(ctx context.Context, endpoint string, body []byte, tok string) (*rpcResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Scheme+"://"+endpoint+JRPCPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // response already read
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var out rpcResponse
	if err := json.Unmarshal(raw, &out); err != nil || (out.Error == nil && out.Result == nil) {
		if resp.StatusCode == http.StatusUnauthorized {
			return &rpcResponse{Error: &rpcError{Code: CodeUnauthorized}}, nil
		}
		return nil, fmt.Errorf("%s: HTTP %d without a JSON-RPC response", endpoint, resp.StatusCode)
	}
	return &out, nil
}

func newError(method string, re *rpcError) *Error {
	e := &Error{Method: method, Code: re.Code, Message: re.Message}
	var d struct {
		ExceptionClass json.RawMessage `json:"exceptionClass"`
		Error          string          `json:"error"`
	}
	if json.Unmarshal(re.Data, &d) == nil {
		e.S3Code = d.Error
		var classes []string
		if json.Unmarshal(d.ExceptionClass, &classes) == nil && len(classes) > 0 {
			e.Class = classes[0]
		} else {
			_ = json.Unmarshal(d.ExceptionClass, &e.Class) //nolint:errcheck // best effort: Class falls back to "unknown"
		}
	}
	if e.Class == "" {
		e.Class = "unknown"
	}
	return e
}

// hasS3Code reports whether err is an S3 error with the given code (e.g. NoSuchBucket).
func hasS3Code(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && strings.Contains(e.S3Code, code)
}

func hasMessage(err error, class, text string) bool {
	var e *Error
	return errors.As(err, &e) && e.Class == class && strings.Contains(strings.ToLower(e.Message), text)
}
