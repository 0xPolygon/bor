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
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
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
	authority := conn.LocalAddr().String()
	redirects := map[string]string{
		"/relative": "/status",
		"/absolute": "https://" + authority + "/status",
		"/host":     "https://" + net.JoinHostPort("backend.test", strconv.Itoa(conn.LocalAddr().(*net.UDPAddr).Port)) + "/status",
		"/port":     "https://127.0.0.1:1/status",
		"/scheme":   "http://" + authority + "/status",
		"/loop":     "/loop",
	}
	var loopCalls atomic.Int32
	server := &http3.Server{
		TLSConfig: tlsConf,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/status" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Path == "/loop" {
				loopCalls.Add(1)
			}
			http.Redirect(w, r, redirects[r.URL.Path], http.StatusFound)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(conn) }()
	t.Cleanup(func() {
		require.NoError(t, server.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	})
	client, err := newHeimdallClientWithRootCAs("h3://"+authority, 5*time.Second, roots)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	var otherDials atomic.Int32
	// Keep all test connections on loopback while observing their intended destination.
	dial := func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
		if addr != authority {
			otherDials.Add(1)
		}
		return quic.DialAddr(ctx, authority, tlsCfg, cfg)
	}
	client.client.Transport.(*http3.Transport).Dial = dial
	for _, tc := range []struct {
		path    string
		wantErr string
	}{
		{"/relative", ""},
		{"/absolute", ""},
		{"/host", "outside the configured Heimdall origin"},
		{"/port", "outside the configured Heimdall origin"},
		{"/scheme", "outside the configured Heimdall origin"},
		{"/loop", "stopped after 10 Heimdall redirects"},
	} {
		t.Run(tc.path[1:], func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, client.urlString+tc.path, nil)
			require.NoError(t, err)
			res, err := client.client.Do(req)
			if err == nil {
				require.NoError(t, res.Body.Close())
			}
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, res.StatusCode)
			require.Equal(t, "/status", res.Request.URL.Path)
		})
	}
	require.Zero(t, otherDials.Load(), "out-of-origin redirects must stop before dialing")
	require.EqualValues(t, 10, loopCalls.Load())

	badHost, err := newHeimdallClientWithRootCAs("h3://other.test", 5*time.Second, roots)
	require.NoError(t, err)
	t.Cleanup(badHost.Close)
	badHost.client.Transport.(*http3.Transport).Dial = dial
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, badHost.urlString+"/status", nil)
	require.NoError(t, err)
	_, err = badHost.client.Do(req)
	var mismatch x509.HostnameError
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, "other.test", mismatch.Host)
}

func TestHeimdallHTTP3RedirectDefaultPort(t *testing.T) {
	for _, origin := range []string{"https://az.test", "https://az.test:443"} {
		t.Run(origin, func(t *testing.T) {
			endpoint, err := url.Parse(origin)
			require.NoError(t, err)
			policy := heimdallHTTP3RedirectPolicy(endpoint)
			for _, target := range []string{"https://AZ.test/status", "https://az.test:443/status"} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
				require.NoError(t, err)
				require.NoError(t, policy(req, nil))
			}
		})
	}
}

func TestHeimdallHTTP3RedirectHostIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin string
		target string
	}{
		{"Unicode case fold", "https://k.test", "https://K.test/status"},
		{"IPv6 zone", "https://[fe80::1%25eth0]:1317", "https://[fe80::1%25ETH0]:1317/status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, err := url.Parse(tc.origin)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tc.target, nil)
			require.NoError(t, err)
			require.ErrorContains(t, heimdallHTTP3RedirectPolicy(endpoint)(req, nil), "outside the configured Heimdall origin")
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
