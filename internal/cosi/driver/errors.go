package driver

import (
	"context"
	"errors"

	"github.com/weka/go-weka-observability/instrumentation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/weka/weka-operator/internal/cosi/weka"
)

// logError logs err with WEKA's message to stdout only, not as a span event: the message may echo
// request data. The span is marked failed by the RPC interceptor with the returned status.
func logError(ctx context.Context, err error, what string) {
	log := instrumentation.CurrentSpanLogger(ctx).Logger
	var werr *weka.Error
	if errors.As(err, &werr) {
		log.Error(err, what+" failed", "s3Code", werr.S3Code, "wekaMessage", werr.Message)
	} else {
		log.Error(err, what+" failed")
	}
}

// toStatus turns err into a gRPC status. Statuses pass through. WEKA errors are mapped by type and
// never carry the backend message, which may echo request data; the full error is only logged.
func toStatus(ctx context.Context, err error, what string) error {
	if err == nil {
		return nil
	}
	if s, ok := status.FromError(err); ok {
		return s.Err()
	}
	logError(ctx, err, what)
	var werr *weka.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, weka.ErrUnreachable):
		return status.Errorf(codes.Unavailable, "%s: WEKA API unreachable", what)
	case errors.Is(err, weka.ErrAuth):
		return status.Errorf(codes.Unauthenticated, "%s: WEKA login failed, check the cluster secret credentials", what)
	case errors.As(err, &werr):
		return status.Errorf(codes.Internal, "%s: WEKA %s failed (%s)", what, werr.Method, werr.Class)
	default:
		return status.Errorf(codes.Internal, "%s failed", what)
	}
}
