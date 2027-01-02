package main

import (
	"context"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Test helper, read only by this example: GGSCALE_EXAMPLE_DROP_CONNECTION=1
// clears the connection field of each request before the plugin reads it.
// The example then acts as a plugin built from a proto without that field:
// it serves each call from its own default and its answers name no
// connection. The host must refuse those answers.

// dropConnection clears the field "connection" of a request message.
func dropConnection(m any) {
	msg, ok := m.(proto.Message)
	if !ok {
		return
	}
	r := msg.ProtoReflect()
	if fd := r.Descriptor().Fields().ByName("connection"); fd != nil {
		r.Clear(fd)
	}
}

// droppingStream clears the connection of each message that a stream call
// receives.
type droppingStream struct {
	grpc.ServerStream
}

func (s droppingStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	dropConnection(m)
	return nil
}

// droppingServer is the gRPC server of the drop mode.
func droppingServer(opts []grpc.ServerOption) *grpc.Server {
	unary := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		dropConnection(req)
		return handler(ctx, req)
	}
	stream := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, droppingStream{ss})
	}
	return goplugin.DefaultGRPCServer(append(opts, grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream)))
}
