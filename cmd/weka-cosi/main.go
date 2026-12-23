// Command weka-cosi is the COSI driver for WEKA S3. It serves the COSI gRPC API on a Unix socket
// shared with the objectstorage-sidecar.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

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
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("weka-cosi stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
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
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if c, getErr := cache.Get(ctx, nil); getErr != nil {
				slog.Error("default WEKA cluster not usable", "secret", *defaultSecret, "error", getErr)
			} else {
				slog.Info("default WEKA cluster connected", "secret", *defaultSecret, "guid", c.GUID)
			}
		}()
	}

	lis, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", socket, err)
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(logRequests, recoverPanics))
	cosi.RegisterIdentityServer(srv, &driver.Identity{Name: *driverName})
	cosi.RegisterProvisionerServer(srv, driver.NewProvisioner(cache, credstore.New(kube, namespace)))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		slog.Info("shutting down")
		srv.GracefulStop() // kubelet's grace period bounds a stuck drain
	}()
	slog.Info("serving COSI", "driver", *driverName, "socket", socket)
	return srv.Serve(lis)
}

func logRequests(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	level := slog.LevelDebug
	if err != nil {
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "rpc", "method", info.FullMethod, "code", status.Code(err).String(),
		"duration", time.Since(start).String(), "error", status.Convert(err).Message())
	return resp, err
}

func recoverPanics(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic in RPC handler", "panic", r, "stack", string(debug.Stack()))
			err = status.Error(codes.Internal, "internal error")
		}
	}()
	return handler(ctx, req)
}

// prepareSocket turns endpoint (unix:///path or /path) into a path and removes a stale socket
// file left by a previous run.
func prepareSocket(endpoint string) (string, error) {
	path := strings.TrimPrefix(endpoint, "unix://")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("remove stale socket: %w", err)
	}
	return path, nil
}
