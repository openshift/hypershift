package config

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	configv1 "github.com/openshift/api/config/v1"
	libgocrypto "github.com/openshift/library-go/pkg/crypto"
)

func TestTLSArgs(t *testing.T) {
	// Helper to build expected args from TLS profile
	buildExpectedArgs := func(profileType configv1.TLSProfileType) []string {
		profile := configv1.TLSProfiles[profileType]
		args := []string{
			fmt.Sprintf("--tls-min-version=%s", profile.MinTLSVersion),
		}
		ciphers := OpenSSLToIANACipherSuites(profile.Ciphers)
		if len(ciphers) > 0 {
			args = append(args, fmt.Sprintf("--tls-cipher-suites=%s", strings.Join(ciphers, ",")))
		}
		return args
	}

	tests := []struct {
		name              string
		profile           *configv1.TLSSecurityProfile
		expectedArgs      []string
		expectError       bool
		expectedErrSubstr string
	}{
		{
			name:         "When profile is nil it should return intermediate defaults",
			profile:      nil,
			expectedArgs: buildExpectedArgs(configv1.TLSProfileIntermediateType),
		},
		{
			name: "When using Modern profile it should return only min-version",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileModernType,
			},
			expectedArgs: buildExpectedArgs(configv1.TLSProfileModernType),
		},
		{
			name: "When using Intermediate profile it should return min-version and cipher-suites",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			},
			expectedArgs: buildExpectedArgs(configv1.TLSProfileIntermediateType),
		},
		{
			name: "When using Custom profile with specific ciphers it should return custom TLS args",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Ciphers: []string{
							"ECDHE-ECDSA-AES128-GCM-SHA256",
							"ECDHE-RSA-AES128-GCM-SHA256",
						},
					},
				},
			},
			expectedArgs: []string{
				"--tls-min-version=VersionTLS12",
				fmt.Sprintf("--tls-cipher-suites=%s", strings.Join(OpenSSLToIANACipherSuites([]string{
					"ECDHE-ECDSA-AES128-GCM-SHA256",
					"ECDHE-RSA-AES128-GCM-SHA256",
				}), ",")),
			},
		},
		{
			name: "When Custom profile contains groups, it should omit curve preferences from shared TLS args",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Groups:        []configv1.TLSGroup{configv1.TLSGroupX25519, configv1.TLSGroupSecP256r1},
					},
				},
			},
			expectedArgs: []string{"--tls-min-version=VersionTLS12"},
		},
		{
			name: "When Custom profile contains an unknown group, it should leave group validation to the caller",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{
					TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Groups:        []configv1.TLSGroup{"unknown"},
					},
				},
			},
			expectedArgs: []string{"--tls-min-version=VersionTLS12"},
		},
		{
			name: "When TLS profile is Custom with nil Custom field, it should return error",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
			},
			expectError:       true,
			expectedErrSubstr: "Custom but Custom field is nil",
		},
		{
			name: "When using Old profile it should return min-version and cipher-suites",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileOldType,
			},
			expectedArgs: buildExpectedArgs(configv1.TLSProfileOldType),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := NewWithT(t)

			result, err := TLSArgs(test.profile)
			if test.expectError {
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring(test.expectedErrSubstr))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result).To(Equal(test.expectedArgs))
		})
	}
}

func TestTLSCurveArgs(t *testing.T) {
	t.Parallel()

	defaultArgs := []string{"--tls-curve-preferences=4588,29,23,24"}
	if libgocrypto.IsFIPSEnabled() {
		defaultArgs = []string{"--tls-curve-preferences=23,24"}
	}

	type testCase struct {
		name            string
		profile         *configv1.TLSSecurityProfile
		allowedCurveIDs []tls.CurveID
		expectedArgs    []string
		expectedError   string
	}
	tests := []testCase{
		{
			name:         "When the TLS profile is nil, it should return default profile curve arguments",
			expectedArgs: defaultArgs,
		},
		{
			name: "When custom groups are configured, it should return comma-separated numeric curve IDs in profile order",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					Groups: []configv1.TLSGroup{configv1.TLSGroupSecP384r1, configv1.TLSGroupSecP256r1},
				}},
			},
			expectedArgs: []string{"--tls-curve-preferences=24,23"},
		},
		{
			name: "When the operand supports some resolved curves, it should keep them in profile order",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					Groups: []configv1.TLSGroup{configv1.TLSGroupSecP384r1, configv1.TLSGroupSecP521r1, configv1.TLSGroupSecP256r1},
				}},
			},
			allowedCurveIDs: []tls.CurveID{tls.CurveP256, tls.CurveP384},
			expectedArgs:    []string{"--tls-curve-preferences=24,23"},
		},
		{
			name: "When the operand supports none of the resolved curves, it should omit the curve argument",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					Groups: []configv1.TLSGroup{configv1.TLSGroupSecP521r1},
				}},
			},
			allowedCurveIDs: []tls.CurveID{tls.CurveP256},
		},
		{
			name:            "When the operand allowlist is empty, it should omit the curve argument",
			allowedCurveIDs: []tls.CurveID{},
		},
		{
			name: "When a custom profile omits groups, it should omit the curve argument",
			profile: &configv1.TLSSecurityProfile{
				Type:   configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{},
			},
		},
		{
			name: "When custom groups mix unknown and supported groups, it should include only supported curve IDs",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					Groups: []configv1.TLSGroup{"unknown", configv1.TLSGroupSecP256r1},
				}},
			},
			expectedArgs: []string{"--tls-curve-preferences=23"},
		},
		{
			name: "When custom groups are all unknown, it should omit the curve argument",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
				Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
					Groups: []configv1.TLSGroup{"unknown"},
				}},
			},
		},
		{
			name: "When a Custom profile has a nil Custom field, it should return an error without arguments",
			profile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileCustomType,
			},
			expectedError: "Custom but Custom field is nil",
		},
	}
	for _, profileType := range []configv1.TLSProfileType{configv1.TLSProfileOldType, configv1.TLSProfileIntermediateType, configv1.TLSProfileModernType} {
		tests = append(tests, testCase{
			name:         fmt.Sprintf("When the TLS profile is %s, it should return its predefined curve arguments", profileType),
			profile:      &configv1.TLSSecurityProfile{Type: profileType},
			expectedArgs: defaultArgs,
		})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := NewWithT(t)
			args, err := TLSCurveArgs(context.Background(), tc.profile, tc.allowedCurveIDs)
			if tc.expectedError != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.expectedError)))
				g.Expect(args).To(BeNil())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(args).To(Equal(tc.expectedArgs))
		})
	}
}
