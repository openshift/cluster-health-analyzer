package common

import (
	"crypto/tls"
	"fmt"
)

// TLSCurvePreferences converts OpenShift TLS group names to Go TLS curve IDs.
// An empty list leaves the TLS defaults in place.
func TLSCurvePreferences(names []string) ([]tls.CurveID, error) {
	groups := map[string]tls.CurveID{
		"X25519":             tls.X25519,
		"secp256r1":          tls.CurveP256,
		"secp384r1":          tls.CurveP384,
		"secp521r1":          tls.CurveP521,
		"X25519MLKEM768":     tls.X25519MLKEM768,
		"SecP256r1MLKEM768":  tls.SecP256r1MLKEM768,
		"SecP384r1MLKEM1024": tls.SecP384r1MLKEM1024,
	}

	var curves []tls.CurveID
	for _, name := range names {
		curve, ok := groups[name]
		if !ok {
			return nil, fmt.Errorf("unsupported TLS group %q", name)
		}
		curves = append(curves, curve)
	}
	return curves, nil
}
