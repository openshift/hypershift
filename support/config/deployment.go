package config

import (
	"context"
	"crypto/tls"
	"fmt"
	"slices"
	"strconv"
	"strings"

	configv1 "github.com/openshift/api/config/v1"

	ctrl "sigs.k8s.io/controller-runtime"
)

// TLSArgs returns TLS-related command-line arguments for a given TLS security profile.
// It returns a slice of strings containing --tls-min-version and --tls-cipher-suites flags
// based on the provided profile. The caller is responsible for appending these to their
// argument list using the spread operator (...).
func TLSArgs(profile *configv1.TLSSecurityProfile) ([]string, error) {
	var tlsArgs []string
	tlsMinVersion, err := MinTLSVersion(profile)
	if err != nil {
		return nil, fmt.Errorf("failed to get min TLS version: %w", err)
	}

	cipherSuites, err := CipherSuites(profile)
	if err != nil {
		return nil, fmt.Errorf("failed to get cipher suites: %w", err)
	}

	if tlsMinVersion != "" {
		tlsArgs = append(tlsArgs, fmt.Sprintf("--tls-min-version=%s", tlsMinVersion))
	}
	if len(cipherSuites) != 0 {
		tlsArgs = append(tlsArgs, fmt.Sprintf("--tls-cipher-suites=%s", strings.Join(cipherSuites, ",")))
	}
	return tlsArgs, nil
}

// TLSCurveArgs returns the --tls-curve-preferences argument for a TLS security profile.
// Not all TLSArgs consumers support curve preferences, so they are handled
// separately. Callers must ensure their operand supports this flag. If no
// supported groups remain, it returns no arguments so the operand uses its
// default curves.
// A non-nil allowedCurveIDs limits the curves passed to the operand.
// The caller is responsible for appending these to their argument list using
// the spread operator (...).
func TLSCurveArgs(ctx context.Context, profile *configv1.TLSSecurityProfile, allowedCurveIDs []tls.CurveID) ([]string, error) {
	curveIDs, err := CurvePreferences(ctx, profile)
	if err != nil {
		return nil, err
	}

	curvePreferences := make([]string, 0, len(curveIDs))
	var skipped []string
	for _, curveID := range curveIDs {
		if allowedCurveIDs != nil && !slices.Contains(allowedCurveIDs, curveID) {
			skipped = append(skipped, curveID.String())
			continue
		}
		curvePreferences = append(curvePreferences, strconv.Itoa(int(curveID)))
	}
	if len(skipped) > 0 {
		ctrl.LoggerFrom(ctx).Info("Skipping TLS curves unsupported by the operand", "curves", skipped)
	}
	if len(curvePreferences) == 0 {
		return nil, nil
	}
	return []string{fmt.Sprintf("--tls-curve-preferences=%s", strings.Join(curvePreferences, ","))}, nil
}
