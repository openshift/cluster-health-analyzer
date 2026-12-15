package common

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTLSCurvePreferences(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    []tls.CurveID
		wantErr string
	}{
		{name: "unset"},
		{
			name: "configured",
			args: []string{
				"--tls-curves=X25519,secp256r1,secp384r1,secp521r1," +
					"X25519MLKEM768,SecP256r1MLKEM768,SecP384r1MLKEM1024",
			},
			want: []tls.CurveID{
				tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521,
				tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024,
			},
		},
		{
			name:    "unknown group",
			args:    []string{"--tls-curves=secp256r1,unknown"},
			wantErr: `unsupported TLS group "unknown"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts Options
			require.NoError(t, opts.Flags().Parse(tt.args))

			got, err := TLSCurvePreferences(opts.TLSGroups)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
		})
	}
}
