package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"sync"
	"time"

	weka "github.com/weka/weka-operator/pkg/weka-k8s-api/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//go:embed serve.html
var serveHTML []byte

type serveCommand struct {
	Listen string `long:"listen" default:"127.0.0.1:8080" description:"Address the web UI listens on"`
}

func (cmd *serveCommand) Execute(_ []string) error {
	c, err := newClient()
	if err != nil {
		return err
	}
	log.Printf("weka-capacity UI on http://%s", cmd.Listen)
	srv := &http.Server{Addr: cmd.Listen, Handler: newServeMux(c, opts.Namespace, opts.OperatorNamespace), ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}

type server struct {
	c                            client.Client
	namespace, operatorNamespace string
	// One request at a time, since loadConstraints reloads the global config from the process
	// env; make constraint loading global-free if requests ever need to run in parallel.
	mu sync.Mutex
}

func newServeMux(c client.Client, namespace, operatorNamespace string) http.Handler {
	s := &server{c: c, namespace: namespace, operatorNamespace: operatorNamespace}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(serveHTML) //nolint:errcheck // the client has gone; nothing to report to
	})
	mux.HandleFunc("GET /api/clusters", s.clusters)
	mux.HandleFunc("GET /api/nodes", s.nodes)
	mux.HandleFunc("POST /api/plan", s.plan)
	// Answer only requests addressed to the loopback, so a page on another site cannot reach the API
	// through a port-forward by rebinding its DNS name to 127.0.0.1.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "only requests to localhost are served", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *server) exclusive(f func() (string, error)) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return f()
}

func (s *server) plan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		planCommand
		Namespace string
	}
	// A cross-site form or text/plain POST needs no CORS preflight; a JSON content type does.
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid request body: data after the JSON object", http.StatusBadRequest)
		return
	}
	if err := req.validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Namespace == "" {
		req.Namespace = s.namespace
	}
	out, err := s.exclusive(func() (string, error) {
		d, err := req.run(r.Context(), s.c, req.Namespace, s.operatorNamespace)
		if err != nil {
			return "", err
		}
		return renderPlanJSON(d)
	})
	writeResult(w, out, err)
}

func (s *server) nodes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cmd := exploreNodesCommand{Selector: "weka.io/supports-backends=true", FDLabel: q.Get("fdLabel")}
	cmd.Constraints.FromOperator = q.Get("fromOperator")
	if err := validateFromOperator(&cmd.Constraints); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if q.Has("selector") {
		cmd.Selector = q.Get("selector")
	}
	out, err := s.exclusive(func() (string, error) {
		nodes, err := cmd.run(r.Context(), s.c, s.operatorNamespace)
		if err != nil {
			return "", err
		}
		return renderNodesJSON(nodes)
	})
	writeResult(w, out, err)
}

func (s *server) clusters(w http.ResponseWriter, r *http.Request) {
	ns := s.namespace
	if q := r.URL.Query().Get("namespace"); q != "" {
		ns = q
	}
	var list weka.WekaClusterList
	if err := s.c.List(r.Context(), &list, client.InNamespace(ns)); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type row struct {
		Name                string                `json:"name"`
		Namespace           string                `json:"namespace"`
		UsesClusterCapacity bool                  `json:"usesClusterCapacity"`
		ClusterCapacity     string                `json:"clusterCapacity"`
		DriveTypesRatio     *weka.DriveTypesRatio `json:"driveTypesRatio"`
		StripeWidth         int                   `json:"stripeWidth"`
		RedundancyLevel     int                   `json:"redundancyLevel"`
		HotSpare            int                   `json:"hotSpare"`
		DriveContainers     int                   `json:"driveContainers"`
		DriveCores          int                   `json:"driveCores"`
		ComputeContainers   int                   `json:"computeContainers"`
		ComputeCores        int                   `json:"computeCores"`
		FailureDomainLabel  string                `json:"failureDomainLabel"`
	}
	rows := make([]row, 0, len(list.Items))
	for i := range list.Items {
		wc := &list.Items[i]
		d := wc.Spec.Dynamic
		if d == nil {
			d = &weka.WekaClusterTemplate{}
		}
		rw := row{
			Name: wc.Name, Namespace: wc.Namespace,
			UsesClusterCapacity: d.UsesClusterCapacity(), ClusterCapacity: d.ClusterCapacity, DriveTypesRatio: d.DriveTypesRatio,
			StripeWidth: wc.Spec.StripeWidth, RedundancyLevel: wc.Spec.RedundancyLevel, HotSpare: wc.Spec.HotSpare,
			DriveContainers: d.DriveContainers, DriveCores: d.DriveCores, ComputeContainers: d.ComputeContainers, ComputeCores: d.ComputeCores,
		}
		if fd := wc.Spec.FailureDomain; fd != nil && fd.Label != nil {
			rw.FailureDomainLabel = *fd.Label
		}
		rows = append(rows, rw)
	}
	out, err := jsonString(map[string]any{"namespace": ns, "operatorNamespace": s.operatorNamespace, "kubeconfig": opts.Kubeconfig, "clusters": rows})
	writeResult(w, out, err)
}

func writeResult(w http.ResponseWriter, out string, err error) {
	switch {
	case errors.As(err, new(inputError)):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(out)) //nolint:errcheck // the client has gone; nothing to report to
	}
}
