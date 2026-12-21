package heimdall

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	ctypes "github.com/cometbft/cometbft/rpc/core/types"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/require"
)

func TestNewHeimdallClientFetchStatusOverQUIC(t *testing.T) {
	t.Parallel()

	tlsConf, rootCAs, err := newTestQUICServerTLSConfig()
	require.NoError(t, err)

	udpAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	require.NoError(t, err)
	udpConn, err := net.ListenUDP("udp", udpAddr)
	require.NoError(t, err)
	port := udpConn.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, udpConn.Close())

	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(ctypes.SyncInfo{}))
	})

	server := &http3.Server{
		Addr:      net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		TLSConfig: tlsConf,
		Handler:   mux,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		select {
		case err := <-errCh:
			require.ErrorIs(t, err, http.ErrServerClosed)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for QUIC server shutdown")
		}
	})

	time.Sleep(150 * time.Millisecond)

	client, err := newHeimdallClientWithRootCAs("h3://127.0.0.1:"+strconv.Itoa(port), 5*time.Second, rootCAs)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	status, err := client.FetchStatus(t.Context())
	require.NoError(t, err)
	require.NotNil(t, status)
}

func TestHeimdallHTTP3Redirect(t *testing.T) {
	tlsConf, roots, err := newTestQUICServerTLSConfig()
	require.NoError(t, err)
	conn, err := new(net.ListenConfig).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	server := &http3.Server{
		TLSConfig: tlsConf,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/status" {
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "https://"+r.URL.Path[1:]+"/status", http.StatusFound)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(conn) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	client, err := newHeimdallClientWithRootCAs("h3://"+conn.LocalAddr().String(), 5*time.Second, roots)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	// Route both names to the test listener, preserving the transport's TLS identity.
	client.client.Transport.(*http3.Transport).Dial = func(ctx context.Context, _ string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
		return quic.DialAddr(ctx, conn.LocalAddr().String(), tlsCfg, cfg)
	}
	for _, host := range []string{"backend.test", "other.test"} {
		t.Run(host, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, client.urlString+"/"+host, nil)
			require.NoError(t, err)
			res, err := client.client.Do(req)
			if err == nil {
				require.NoError(t, res.Body.Close())
			}
			if host == "backend.test" {
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, res.StatusCode)
				require.Equal(t, host, res.Request.URL.Host)
			} else {
				var mismatch x509.HostnameError
				require.ErrorAs(t, err, &mismatch)
				require.Equal(t, host, mismatch.Host)
			}
		})
	}
}

func TestNewHeimdallClientRejectsInvalidQUICEndpoint(t *testing.T) {
	t.Parallel()

	for _, endpoint := range []string{"h3:///status-only", "h3://:1317", "h3://[]:1317", "h3://user@:1317", "h3://"} {
		t.Run(endpoint, func(t *testing.T) {
			client, err := NewHeimdallClientWithError(endpoint, 5*time.Second)
			require.Nil(t, client)
			require.Error(t, err)
		})
	}
}

func TestNewHeimdallClientQUICEndpointHostnames(t *testing.T) {
	for _, host := range []string{"localhost:1317", "127.0.0.1:1317", "[::1]:1317", "heimdall.example"} {
		t.Run(host, func(t *testing.T) {
			client, err := NewHeimdallClientWithError("h3://"+host+"/api", time.Second)
			require.NoError(t, err)
			defer client.Close()
			require.Equal(t, "https://"+host+"/api", client.urlString)
			require.IsType(t, &http3.Transport{}, client.client.Transport)
		})
	}
}

func TestExternalHeimdallFetchStatusOverQUIC(t *testing.T) {
	endpoint := os.Getenv("BOR_HEIMDALL_H3_URL")
	if endpoint == "" {
		t.Skip("set BOR_HEIMDALL_H3_URL to run against a live Heimdall QUIC sidecar")
	}

	client, err := NewHeimdallClientWithError(endpoint, 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	status, err := client.FetchStatus(t.Context())
	require.NoError(t, err)
	require.NotNil(t, status)
}

func TestExternalHeimdallEndpointSuiteOverQUIC(t *testing.T) {
	endpoint := os.Getenv("BOR_HEIMDALL_H3_URL")
	if endpoint == "" {
		t.Skip("set BOR_HEIMDALL_H3_URL to run against a live Heimdall QUIC sidecar")
	}

	client, err := NewHeimdallClientWithError(endpoint, 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	status, err := client.FetchStatus(t.Context())
	require.NoError(t, err)
	require.NotNil(t, status)
	require.False(t, status.CatchingUp)

	latestSpan, err := client.GetLatestSpan(t.Context())
	require.NoError(t, err)
	require.NotNil(t, latestSpan)
	require.GreaterOrEqual(t, latestSpan.Id, uint64(0))
	require.GreaterOrEqual(t, latestSpan.EndBlock, latestSpan.StartBlock)

	spanByID, err := client.GetSpan(t.Context(), latestSpan.Id)
	require.NoError(t, err)
	require.NotNil(t, spanByID)
	require.Equal(t, latestSpan.Id, spanByID.Id)
	require.Equal(t, latestSpan.StartBlock, spanByID.StartBlock)
	require.Equal(t, latestSpan.EndBlock, spanByID.EndBlock)

	checkpointCount, err := client.FetchCheckpointCount(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, checkpointCount, int64(0))

	milestoneCount, err := client.FetchMilestoneCount(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, milestoneCount, int64(0))

	events, err := client.StateSyncEvents(t.Context(), 1, time.Now().Add(24*time.Hour).Unix())
	require.NoError(t, err)
	require.NotNil(t, events)

	if os.Getenv("BOR_HEIMDALL_EXPECT_RICH_STATE") != "" {
		require.Greater(t, checkpointCount, int64(0))
		require.Greater(t, milestoneCount, int64(0))
		require.NotEmpty(t, events)

		checkpoint, err := client.FetchCheckpoint(t.Context(), -1)
		require.NoError(t, err)
		require.NotNil(t, checkpoint)
		require.GreaterOrEqual(t, checkpoint.EndBlock, checkpoint.StartBlock)

		milestone, err := client.FetchMilestone(t.Context())
		require.NoError(t, err)
		require.NotNil(t, milestone)
		require.GreaterOrEqual(t, milestone.EndBlock, milestone.StartBlock)
	}
}

func newTestQUICServerTLSConfig() (*tls.Config, *x509.CertPool, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}

	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: "localhost",
		},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"backend.test"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	rootCAs := x509.NewCertPool()
	rootCAs.AddCert(cert)

	return &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
		MinVersion: tls.VersionTLS13,
		NextProtos: []string{http3.NextProtoH3},
	}, rootCAs, nil
}
