package xgrpc

import (
	"context"
	"reflect"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// validator is implemented by a request or streamed message that carries its
// own request-only validation rules.
type validator interface{ Validate() error }

// validate passes messages without validation rules, such as raw proxy frames.
func validate(msg any) error {
	if request, ok := msg.(validator); ok {
		return ValidateRequest(request)
	}
	return nil
}

// ValidateRequest maps invalid input to InvalidArgument for both direct and RPC calls.
func ValidateRequest(request validator) error {
	value := reflect.ValueOf(request)
	if request == nil || (value.Kind() == reflect.Pointer && value.IsNil()) {
		return status.Error(codes.InvalidArgument, "missing request")
	}
	if err := request.Validate(); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// ValidateUnaryInterceptor validates requests before dispatch unless the
// service validates them in its handlers for both direct and gRPC calls.
func ValidateUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		// A service recovering authoritative state may be unable to process any request.
		if info != nil {
			if service, ok := info.Server.(interface{ BeforeRequestValidation() error }); ok {
				if err := service.BeforeRequestValidation(); err != nil {
					return nil, err
				}
			}
			if service, ok := info.Server.(interface{ ValidatesUnaryRequests() bool }); ok && service.ValidatesUnaryRequests() {
				return handler(ctx, req)
			}
		}
		if err := validate(req); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// ValidateStreamInterceptor validates every message a handler receives and
// returns InvalidArgument from the receive call for an invalid one.
//
// The client sees that status once the handler returns the receive error.
func ValidateStreamInterceptor() grpc.StreamServerInterceptor {
	return func(
		srv any,
		stream grpc.ServerStream,
		info *grpc.StreamServerInfo,
		handler grpc.StreamHandler,
	) error {
		return handler(srv, &validatingServerStream{ServerStream: stream})
	}
}

// validatingServerStream wraps a grpc.ServerStream so a handler's RecvMsg
// call validates the decoded message before the handler sees it.
type validatingServerStream struct {
	grpc.ServerStream
}

func (m *validatingServerStream) RecvMsg(msg any) error {
	if err := m.ServerStream.RecvMsg(msg); err != nil {
		return err
	}
	return validate(msg)
}
