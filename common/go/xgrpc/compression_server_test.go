package xgrpc_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// checkCall makes one call of path over plain HTTP/2 with exactly the given
// coding headers, and returns the content coding the response names.
func checkCall(t *testing.T, address, path string, header http.Header) string {
	t.Helper()

	protocols := &http.Protocols{}
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols}

	// Frame one uncompressed request with the five-byte gRPC prefix.
	encoded, err := encoding.GetCodecV2(xgrpc.FlatBuffersName).Marshal(probeRequest("edge"))
	require.NoError(t, err)
	defer encoded.Free()
	frame := make([]byte, 5+encoded.Len())
	binary.BigEndian.PutUint32(frame[1:5], uint32(encoded.Len()))
	encoded.CopyTo(frame[5:])
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+address+path, bytes.NewReader(frame))
	require.NoError(t, err)
	request.Header = header.Clone()
	request.Header.Set("Content-Type", "application/grpc+flatbuffers")
	request.Header.Set("TE", "trailers")

	response, err := transport.RoundTrip(request)
	require.NoError(t, err)
	defer response.Body.Close()
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.Equal(t, "0", response.Trailer.Get("Grpc-Status"))

	return response.Header.Get("Grpc-Encoding")
}

// Test_ResponseCompression_FollowsAdvertisedCodings verifies that a server
// answers in zstd, else gzip, else uncompressed, according to what the client
// advertises, and as the request header names when it advertises nothing.
func Test_ResponseCompression_FollowsAdvertisedCodings(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(xgrpc.ResponseCompressionUnaryInterceptor()),
		grpc.ChainStreamInterceptor(xgrpc.ResponseCompressionStreamInterceptor()),
	)
	messages.RegisterProbeServer(server, &probeServer{})

	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	cases := []struct {
		name   string
		header http.Header
		want   string
	}{
		{"zstd and gzip, spaced", http.Header{"Grpc-Accept-Encoding": {"zstd, gzip"}}, "zstd"},
		{"gzip before zstd", http.Header{"Grpc-Accept-Encoding": {"gzip,zstd"}}, "zstd"},
		{"gzip only", http.Header{"Grpc-Accept-Encoding": {"gzip"}}, "gzip"},
		{"identity only, gzip request", http.Header{"Grpc-Accept-Encoding": {"identity"}, "Grpc-Encoding": {"gzip"}}, "identity"},
		{"nothing, gzip request", http.Header{"Grpc-Encoding": {"gzip"}}, "gzip"},
	}

	// The unary path and the stream path each have an interceptor of their own.
	for _, path := range []string{messages.Probe_Lookup_FullMethodName, messages.Probe_Watch_FullMethodName} {
		for _, tc := range cases {
			t.Run(tc.name+path, func(t *testing.T) {
				require.Equal(t, tc.want, checkCall(t, listener.Addr().String(), path, tc.header))
			})
		}
	}
}
