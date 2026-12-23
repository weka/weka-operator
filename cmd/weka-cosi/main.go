// Command weka-cosi is the COSI driver for WEKA S3. It serves the COSI gRPC API on a Unix socket
// shared with the objectstorage-sidecar.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/weka/go-weka-observability/instrumentation"
	obslogger "github.com/weka/go-weka-observability/logger"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	cosi "sigs.k8s.io/container-object-storage-interface/proto"

	"github.com/weka/weka-operator/internal/cosi/clusters"
	"github.com/weka/weka-operator/internal/cosi/credstore"
	"github.com/weka/weka-operator/internal/cosi/driver"
)

func main() {
	// logs and traces as the operator's: same logger, service weka-cosi, the operator's
	// deployment_identifier, exported to OTEL_EXPORTER_OTLP_ENDPOINT
	id := os.Getenv("OTEL_DEPLOYMENT_IDENTIFIER")
	if id == "" {
		id = os.Getenv("POD_UID")
	}
	logger := obslogger.NewZerologrWithLoggerNameInsteadCaller().WithValues("deployment_identifier", id)
	ctx := obslogger.ContextWithLogr(context.Background(), logger)
	shutdown, err := instrumentation.SetupOTelSDKWithOptions(ctx, "weka-cosi", os.Getenv("VERSION"), logger,
		instrumentation.WithResourceAttributes("deployment_identifier", id))
	if err != nil {
		// tracing is optional: serve COSI without it
		logger.Error(err, "OTel setup failed, traces are not exported")
		shutdown = func(context.Context) error { return nil }
	}
	err = run(ctx, logger)
	if sErr := shutdown(context.Background()); sErr != nil {
		logger.Error(sErr, "OTel shutdown failed")
	}
	if err != nil {
		logger.Error(err, "weka-cosi stopped")
		os.Exit(1)
	}
}

func run(ctx context.Context, logger logr.Logger) error {
	driverName := flag.String("driver-name", "", "COSI driver name, e.g. cosi.weka.io")
	defaultSecret := flag.String("default-secret", "",
		"WEKA cluster secret used when a class names none: <name> in the driver namespace, or <namespace>/<name>")
	flag.Parse()

	if *driverName == "" {
		return errors.New("--driver-name is required")
	}
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		return errors.New("POD_NAMESPACE is required")
	}
	endpoint := os.Getenv(cosi.RpcEndpointEnvVarName)
	if endpoint == "" {
		endpoint = cosi.RpcEndpointDefault
	}
	socket, err := prepareSocket(endpoint)
	if err != nil {
		return err
	}

	restCfg, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("kubernetes config: %w", err)
	}
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}

	cache := clusters.New(kube, *defaultSecret, namespace)
	if *defaultSecret != "" {
		// Report a wrong secret or a too-old WEKA at startup, without delaying serving; RPCs retry
		// on their own.
		go func() {
			checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			if c, getErr := cache.Get(checkCtx, nil); getErr != nil {
				logger.Error(getErr, "default WEKA cluster not usable", "secret", *defaultSecret)
			} else {
				logger.Info("default WEKA cluster connected", "secret", *defaultSecret, "guid", c.GUID)
			}
		}()
	}

	lis, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", socket, err)
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(traceRequests(logger), recoverPanics))
	cosi.RegisterIdentityServer(srv, &driver.Identity{Name: *driverName})
	cosi.RegisterProvisionerServer(srv, driver.NewProvisioner(cache, credstore.New(kube, namespace)))

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		logger.Info("shutting down")
		srv.GracefulStop() // kubelet's grace period bounds a stuck drain
	}()
	logger.Info("serving COSI", "driver", *driverName, "socket", socket)
	return srv.Serve(lis)
}

// traceRequests runs each RPC in a server span, named after the method (DriverCreateBucket), with the
// driver's logger. A failed RPC marks the span failed with its gRPC status, which never carries WEKA's
// message.
func traceRequests(logger logr.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		ctx, span := instrumentation.CreateServerLogSpan(obslogger.ContextWithLogr(ctx, logger), path.Base(info.FullMethod))
		defer span.End()
		resp, err := handler(ctx, req)
		if err != nil {
			span.SetError(err, "rpc failed", "code", status.Code(err).String())
		} else {
			span.Debug("rpc done")
		}
		return resp, err
	}
}

func recoverPanics(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			instrumentation.CurrentSpanLogger(ctx).Error(fmt.Errorf("panic: %v", r), "panic in RPC handler", "stack", string(debug.Stack()))
			err = status.Error(codes.Internal, "internal error")
		}
	}()
	return handler(ctx, req)
}

// prepareSocket turns endpoint (unix:///path or /path) into a path and removes a stale socket
// file left by a previous run.
func prepareSocket(endpoint string) (string, error) {
	sock := strings.TrimPrefix(endpoint, "unix://")
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("remove stale socket: %w", err)
	}
	return sock, nil
}
