package serve

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/client-go/util/cert"

	"github.com/openshift/cluster-health-analyzer/pkg/common"
)

func TestSecureServingTLSCurves(t *testing.T) {
	certPEM, keyPEM, err := cert.GenerateSelfSignedCertKey("127.0.0.1", nil, nil)
	require.NoError(t, err)
	certProvider, err := dynamiccertificates.NewStaticCertKeyContent("test", certPEM, keyPEM)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(certPEM))

	configured := []string{"secp256r1", "secp384r1"}
	tests := []struct {
		name         string
		groups       []string
		clientCurve  tls.CurveID
		wantRejected bool
	}{
		{name: "shared configured curve", groups: configured, clientCurve: tls.CurveP384},
		{name: "no shared configured curve", groups: configured, clientCurve: tls.CurveP521, wantRejected: true},
		{name: "default curves", clientCurve: tls.CurveP521},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var listenConfig net.ListenConfig
			listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() {
				if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					t.Errorf("close TLS test listener: %v", err)
				}
			})

			secureServing := &genericapiserver.SecureServingInfo{
				Listener:     listener,
				Cert:         certProvider,
				DisableHTTP2: true,
			}
			require.NoError(t, applyTLSOptions(secureServing, common.Options{TLSGroups: tt.groups}))

			stop := make(chan struct{})
			stopped, listenerStopped, err := secureServing.Serve(http.NotFoundHandler(), time.Second, stop)
			t.Cleanup(func() {
				close(stop)
				if stopped != nil {
					<-stopped
					<-listenerStopped
				}
			})
			require.NoError(t, err)

			dialer := tls.Dialer{
				NetDialer: &net.Dialer{Timeout: 5 * time.Second},
				Config: &tls.Config{
					RootCAs:          roots,
					MinVersion:       tls.VersionTLS13,
					CurvePreferences: []tls.CurveID{tt.clientCurve},
				},
			}
			conn, err := dialer.DialContext(t.Context(), "tcp", listener.Addr().String())
			if tt.wantRejected {
				require.ErrorContains(t, err, "handshake failure")
				return
			}
			require.NoError(t, err)
			require.NoError(t, conn.Close())
		})
	}
}
