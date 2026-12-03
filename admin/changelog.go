package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// changeMethods are the admin methods that change aperture's state.
var changeMethods = map[string]struct{}{
	"/adminrpc.Admin/CreateService": {},
	"/adminrpc.Admin/UpdateService": {},
	"/adminrpc.Admin/DeleteService": {},
	"/adminrpc.Admin/RevokeToken":   {},
}

// ChangeLogInterceptor returns a gRPC unary server interceptor that logs each
// call to a method that changes state, with the caller's address and the
// fields the request set, so that a change shows up in the logs. It belongs
// after MacaroonInterceptor, so that only authenticated calls are logged.
func ChangeLogInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{},
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler) (interface{}, error) {

		if _, ok := changeMethods[info.FullMethod]; !ok {
			return handler(ctx, req)
		}

		resp, err := handler(ctx, req)

		method := strings.TrimPrefix(info.FullMethod, "/adminrpc.Admin/")
		if err != nil {
			// The error can repeat input, so it is quoted to keep
			// it on one line.
			log.Warnf("Admin %s from %s failed: %q, request: %s",
				method, callerAddr(ctx), err.Error(),
				requestFields(req))

			return resp, err
		}

		log.Infof("Admin %s from %s: %s", method, callerAddr(ctx),
			requestFields(req))

		return resp, nil
	}
}

// callerAddr returns the address of the caller. The REST gateway calls the
// gRPC server over loopback and passes the REST client's address on in
// X-Forwarded-For, which the client can set too, so it is shown separately.
func callerAddr(ctx context.Context) string {
	addr := "unknown"
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		addr = p.Addr.String()
	}

	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return addr
	}
	if fwd := md.Get("x-forwarded-for"); len(fwd) > 0 {
		addr += fmt.Sprintf(" (forwarded for %q)",
			strings.Join(fwd, ", "))
	}

	return addr
}

// maxLoggedRequest is the most of a request that is logged. A gRPC request
// can be megabytes long.
const maxLoggedRequest = 4096

// requestFields returns the fields the request set, as compact JSON. protojson
// adds spaces that change from build to build, so they are removed to keep the
// log lines the same.
func requestFields(req interface{}) string {
	msg, ok := req.(proto.Message)
	if !ok {
		return truncate(fmt.Sprintf("%v", req))
	}

	fields, err := protojson.Marshal(msg)
	if err != nil {
		return truncate(fmt.Sprintf("%v", req))
	}

	var compact bytes.Buffer
	if err := json.Compact(&compact, fields); err != nil {
		return truncate(string(fields))
	}

	return truncate(compact.String())
}

// truncate shortens s to maxLoggedRequest bytes and says how much was left
// out.
func truncate(s string) string {
	if len(s) <= maxLoggedRequest {
		return s
	}

	return fmt.Sprintf("%s... (%d more bytes)", s[:maxLoggedRequest],
		len(s)-maxLoggedRequest)
}
