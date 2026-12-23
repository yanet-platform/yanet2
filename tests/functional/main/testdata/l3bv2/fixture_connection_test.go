package guest_test

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
)

func fixtureConnection(t *testing.T, identity string) *grpc.ClientConn {
	t.Helper()
	certificate, err := tls.LoadX509KeyPair("/mnt/config/"+identity+".pem", "/mnt/config/"+identity+".key")
	require.NoError(t, err)
	ca, err := os.ReadFile("/mnt/config/ca.pem")
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(ca))
	connection, err := grpc.NewClient("127.0.0.1:8443", grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}})))
	require.NoError(t, err)
	t.Cleanup(func() {
		if connection.GetState() != connectivity.Shutdown {
			require.NoError(t, connection.Close())
		}
	})
	return connection
}
