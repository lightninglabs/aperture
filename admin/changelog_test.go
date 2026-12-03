package admin

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightninglabs/aperture/adminrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/proto"
)

// TestChangeLogInterceptor checks that calls that change state are logged
// with the caller's address and the fields they set, failed ones too, and
// that other calls are not logged.
func TestChangeLogInterceptor(t *testing.T) {
	var buf bytes.Buffer
	oldLog := log
	UseLogger(btclog.NewSLogger(btclog.NewDefaultHandler(&buf)))
	t.Cleanup(func() { UseLogger(oldLog) })

	ctx := peer.NewContext(context.Background(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5555},
	})
	ctx = metadata.NewIncomingContext(
		ctx, metadata.Pairs("x-forwarded-for", "198.51.100.1"),
	)

	interceptor := ChangeLogInterceptor()
	call := func(method string, req interface{}, err error) {
		_, gotErr := interceptor(ctx, req, &grpc.UnaryServerInfo{
			FullMethod: "/adminrpc.Admin/" + method,
		}, func(context.Context, interface{}) (interface{}, error) {
			return nil, err
		})
		require.Equal(t, err, gotErr)
	}

	call("UpdateService", &adminrpc.UpdateServiceRequest{
		Name:  "loop",
		Price: proto.Int64(1),
	}, nil)
	require.Contains(t, buf.String(), "[INF]: Admin UpdateService "+
		"from 127.0.0.1:5555 (forwarded for \"198.51.100.1\"): "+
		`{"name":"loop","price":"1"}`)

	// A failed call is logged too, on one line even when the error
	// repeats input with a newline.
	buf.Reset()
	call("DeleteService", &adminrpc.DeleteServiceRequest{Name: "loop"},
		errors.New("not\nfound"))
	require.Contains(t, buf.String(), "[WRN]: Admin DeleteService "+
		"from 127.0.0.1:5555 (forwarded for \"198.51.100.1\") failed: "+
		`"not\nfound", request: {"name":"loop"}`)
	require.Equal(t, 1, strings.Count(buf.String(), "\n"))

	buf.Reset()
	call("ListServices", &adminrpc.ListServicesRequest{}, nil)
	require.Empty(t, buf.String())
}

// TestChangeMethodsComplete checks that every admin method that is not a
// read is in changeMethods, so that a new method that changes state is not
// left out of the log.
func TestChangeMethodsComplete(t *testing.T) {
	reads := map[string]struct{}{
		"GetInfo": {}, "GetHealth": {}, "GetStats": {},
		"ListServices": {}, "ListTransactions": {}, "ListTokens": {},
	}

	require.Empty(t, adminrpc.Admin_ServiceDesc.Streams)
	for _, m := range adminrpc.Admin_ServiceDesc.Methods {
		if _, ok := reads[m.MethodName]; ok {
			continue
		}
		require.Contains(
			t, changeMethods, "/adminrpc.Admin/"+m.MethodName,
		)
	}
}
