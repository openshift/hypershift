package util

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// setHermeticAWSEnv isolates the AWS SDK from the host's region, profile, endpoint, and credential
// configuration. sharedConfig is written to the shared config file the SDK reads.
func setHermeticAWSEnv(t *testing.T, sharedConfig string) {
	t.Helper()
	for _, env := range []string{
		"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_DEFAULT_PROFILE",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_STS",
		"AWS_CA_BUNDLE", "AWS_MAX_ATTEMPTS", "AWS_RETRY_MODE", "AWS_USE_FIPS_ENDPOINT", "AWS_USE_DUALSTACK_ENDPOINT",
	} {
		t.Setenv(env, "")
	}
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config")
	credentialsFile := filepath.Join(dir, "credentials")
	if err := os.WriteFile(configFile, []byte(sharedConfig), 0600); err != nil {
		t.Fatalf("Failed to write shared config file: %v", err)
	}
	if err := os.WriteFile(credentialsFile, nil, 0600); err != nil {
		t.Fatalf("Failed to write shared credentials file: %v", err)
	}
	t.Setenv("AWS_CONFIG_FILE", configFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentialsFile)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

type assumeRoleCall struct {
	region          string
	roleSessionName string
	roleArn         string
}

var stubAssumedCreds = aws.Credentials{
	AccessKeyID:     "assumed-key",
	SecretAccessKey: "assumed-secret",
	SessionToken:    "assumed-token",
}

// assumeRoleRecorder records the calls made through a stubbed assumeRoleFn.
type assumeRoleRecorder struct {
	calls []assumeRoleCall
}

// stubAssumeRole replaces the package-level assumeRoleFn for the duration of the test so no STS
// request is sent. It must not be used from parallel tests; callers also use t.Setenv, which
// prevents t.Parallel. Every call is recorded and returns stubAssumedCreds, or err when err is non-nil.
func stubAssumeRole(t *testing.T, err error) *assumeRoleRecorder {
	t.Helper()
	original := assumeRoleFn
	t.Cleanup(func() { assumeRoleFn = original })
	recorder := &assumeRoleRecorder{}
	assumeRoleFn = func(_ context.Context, cfg aws.Config, roleSessionName, roleArn string) (*aws.Credentials, error) {
		recorder.calls = append(recorder.calls, assumeRoleCall{region: cfg.Region, roleSessionName: roleSessionName, roleArn: roleArn})
		if err != nil {
			return nil, err
		}
		creds := stubAssumedCreds
		return &creds, nil
	}
	return recorder
}

// assertAssumeRoleRegion checks that AssumeRole was called exactly once with a config for wantRegion,
// or not at all when wantRegion is empty.
func assertAssumeRoleRegion(t *testing.T, recorder *assumeRoleRecorder, wantRegion string) {
	t.Helper()
	if wantRegion == "" {
		if len(recorder.calls) != 0 {
			t.Errorf("Expected AssumeRole not to be called, got %d calls", len(recorder.calls))
		}
		return
	}
	if len(recorder.calls) != 1 {
		t.Fatalf("Expected AssumeRole to be called once, got %d calls", len(recorder.calls))
	}
	if recorder.calls[0].region != wantRegion {
		t.Errorf("Expected AssumeRole config region %q, got %q", wantRegion, recorder.calls[0].region)
	}
}

func TestNewSTSSession_Validation(t *testing.T) {
	ctx := context.Background()
	errAssumeRole := errors.New("assume role failed")

	testCases := []struct {
		name             string
		agent            string
		roleArn          string
		region           string
		envRegion        string
		envDefaultRegion string
		sharedConfig     string
		assumeRoleCreds  *aws.Credentials
		assumeRoleErr    error
		expectError      bool
		errorContains    string
		expectErrorIs    error
		// expectNotRetryable asserts that IsErrorRetryable rejects the returned error.
		expectNotRetryable bool
		// expectAssumeRoleRegion is the region AssumeRole must be called with, and the region of the
		// returned config; empty means AssumeRole must not be called.
		expectAssumeRoleRegion string
	}{
		{
			name:            "When credentials are nil, it should return error",
			agent:           "test-agent",
			roleArn:         "arn:aws:iam::123456789012:role/TestRole",
			region:          "us-east-1",
			assumeRoleCreds: nil,
			expectError:     true,
			errorContains:   "assumeRoleCreds cannot be nil",
		},
		{
			name:    "When roleArn is empty, it should return error",
			agent:   "test-agent",
			roleArn: "",
			region:  "us-east-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectError:   true,
			errorContains: "roleArn cannot be empty",
		},
		{
			name:    "When agent is empty, it should return error",
			agent:   "",
			roleArn: "arn:aws:iam::123456789012:role/TestRole",
			region:  "us-east-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectError:   true,
			errorContains: "agent cannot be empty",
		},
		{
			name:    "When AssumeRole fails, it should return the AssumeRole error and no config",
			agent:   "test-agent",
			roleArn: "arn:aws:iam::123456789012:role/TestRole",
			region:  "us-east-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
				SessionToken:    "test-token",
			},
			assumeRoleErr:          errAssumeRole,
			expectError:            true,
			expectErrorIs:          errAssumeRole,
			expectAssumeRoleRegion: "us-east-1",
		},
		{
			name:    "When region is set and AWS_REGION and AWS_DEFAULT_REGION are unset, it should pass the region to AssumeRole",
			agent:   "test-agent",
			roleArn: "arn:aws:iam::123456789012:role/TestRole",
			region:  "us-east-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
				SessionToken:    "test-token",
			},
			expectAssumeRoleRegion: "us-east-1",
		},
		{
			name:      "When region is set and AWS_REGION differs, it should prefer the explicit region",
			agent:     "test-agent",
			roleArn:   "arn:aws:iam::123456789012:role/TestRole",
			region:    "us-east-1",
			envRegion: "eu-west-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectAssumeRoleRegion: "us-east-1",
		},
		{
			name:      "When region is empty and AWS_REGION is set, it should fall back to AWS_REGION",
			agent:     "test-agent",
			roleArn:   "arn:aws:iam::123456789012:role/TestRole",
			envRegion: "eu-west-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectAssumeRoleRegion: "eu-west-1",
		},
		{
			name:             "When region is empty and AWS_DEFAULT_REGION is set, it should fall back to AWS_DEFAULT_REGION",
			agent:            "test-agent",
			roleArn:          "arn:aws:iam::123456789012:role/TestRole",
			envDefaultRegion: "ap-south-1",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectAssumeRoleRegion: "ap-south-1",
		},
		{
			name:         "When region is empty and the shared config sets a region, it should fall back to the shared config region",
			agent:        "test-agent",
			roleArn:      "arn:aws:iam::123456789012:role/TestRole",
			sharedConfig: "[default]\nregion = ca-central-1\n",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectAssumeRoleRegion: "ca-central-1",
		},
		{
			name:    "When no region is set or configured, it should return a region required error without calling AssumeRole",
			agent:   "test-agent",
			roleArn: "arn:aws:iam::123456789012:role/TestRole",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			expectError:        true,
			expectErrorIs:      errRegionRequired,
			expectNotRetryable: true,
			errorContains:      "AWS_REGION, AWS_DEFAULT_REGION, or the shared AWS config",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			setHermeticAWSEnv(t, tc.sharedConfig)
			if tc.envRegion != "" {
				t.Setenv("AWS_REGION", tc.envRegion)
			}
			if tc.envDefaultRegion != "" {
				t.Setenv("AWS_DEFAULT_REGION", tc.envDefaultRegion)
			}
			recorder := stubAssumeRole(t, tc.assumeRoleErr)

			cfg, err := NewSTSSession(ctx, tc.agent, tc.roleArn, tc.region, tc.assumeRoleCreds)

			assertAssumeRoleRegion(t, recorder, tc.expectAssumeRoleRegion)
			if tc.expectAssumeRoleRegion != "" {
				call := recorder.calls[0]
				if call.roleArn != tc.roleArn || call.roleSessionName != tc.agent {
					t.Errorf("Expected AssumeRole for role %q with session %q, got role %q with session %q", tc.roleArn, tc.agent, call.roleArn, call.roleSessionName)
				}
			}

			if tc.expectError {
				if err == nil {
					t.Error("Expected error but got nil")
					return
				}
				if tc.errorContains != "" && !strings.Contains(err.Error(), tc.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tc.errorContains, err.Error())
				}
				if tc.expectErrorIs != nil && !errors.Is(err, tc.expectErrorIs) {
					t.Errorf("Expected error to wrap %q, got %q", tc.expectErrorIs, err.Error())
				}
				if tc.expectNotRetryable && IsErrorRetryable(err) {
					t.Errorf("Expected error %q not to be retryable", err.Error())
				}
				if cfg != nil {
					t.Error("Expected nil config on error")
				}
			} else {
				if err != nil {
					t.Fatalf("Unexpected error: %v", err)
				}
				if cfg == nil {
					t.Fatal("Expected non-nil config")
				}
				if cfg.Region != tc.expectAssumeRoleRegion {
					t.Errorf("Expected config region %q, got %q", tc.expectAssumeRoleRegion, cfg.Region)
				}
				creds, err := cfg.Credentials.Retrieve(ctx)
				if err != nil {
					t.Fatalf("Failed to retrieve credentials: %v", err)
				}
				if creds.AccessKeyID != stubAssumedCreds.AccessKeyID {
					t.Errorf("Expected assumed AccessKeyID %q, got %q", stubAssumedCreds.AccessKeyID, creds.AccessKeyID)
				}
			}
		})
	}
}

func TestNewSTSSession_ValidationOrder(t *testing.T) {
	ctx := context.Background()

	// Test that validation happens in the correct order
	// and returns the first validation error

	// Should return assumeRoleCreds error first
	_, err := NewSTSSession(ctx, "", "", "us-east-1", nil)
	if err == nil {
		t.Fatal("Expected error but got nil")
	}
	if !strings.Contains(err.Error(), "assumeRoleCreds cannot be nil") {
		t.Errorf("Expected assumeRoleCreds validation error first, got: %v", err)
	}

	// Should return roleArn error when credentials are valid
	_, err = NewSTSSession(ctx, "", "", "us-east-1", &aws.Credentials{
		AccessKeyID:     "test",
		SecretAccessKey: "test",
	})
	if err == nil {
		t.Fatal("Expected error but got nil")
	}
	if !strings.Contains(err.Error(), "roleArn cannot be empty") {
		t.Errorf("Expected roleArn validation error, got: %v", err)
	}

	// Should return agent error when credentials and roleArn are valid
	_, err = NewSTSSession(ctx, "", "arn:aws:iam::123456789012:role/TestRole", "us-east-1", &aws.Credentials{
		AccessKeyID:     "test",
		SecretAccessKey: "test",
	})
	if err == nil {
		t.Fatal("Expected error but got nil")
	}
	if !strings.Contains(err.Error(), "agent cannot be empty") {
		t.Errorf("Expected agent validation error, got: %v", err)
	}
}

func TestParseSTSCredentialsFile(t *testing.T) {
	testCases := []struct {
		name          string
		fileContent   string
		setupFunc     func(t *testing.T) string
		expectError   bool
		errorContains string
		validateCreds func(t *testing.T, creds *aws.Credentials)
	}{
		{
			name: "When given valid STS credentials file, it should parse successfully",
			fileContent: `{
  "Credentials": {
    "AccessKeyId": "ASIA1234567890EXAMPLE",
    "SecretAccessKey": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
    "SessionToken": "FwoGZXIvYXdzEBYaDH...",
    "Expiration": "2025-01-30T10:00:00Z"
  }
}`,
			expectError: false,
			validateCreds: func(t *testing.T, creds *aws.Credentials) {
				if creds.AccessKeyID != "ASIA1234567890EXAMPLE" {
					t.Errorf("Expected AccessKeyID ASIA1234567890EXAMPLE, got %s", creds.AccessKeyID)
				}
				if creds.SecretAccessKey != "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" {
					t.Errorf("Expected correct SecretAccessKey, got %s", creds.SecretAccessKey)
				}
				if creds.SessionToken != "FwoGZXIvYXdzEBYaDH..." {
					t.Errorf("Expected correct SessionToken, got %s", creds.SessionToken)
				}
			},
		},
		{
			name: "When credentials have empty expiration, it should parse successfully",
			fileContent: `{
  "Credentials": {
    "AccessKeyId": "TESTKEY123",
    "SecretAccessKey": "TESTSECRET456",
    "SessionToken": "TESTTOKEN789",
    "Expiration": ""
  }
}`,
			expectError: false,
			validateCreds: func(t *testing.T, creds *aws.Credentials) {
				if creds.AccessKeyID != "TESTKEY123" {
					t.Errorf("Expected AccessKeyID TESTKEY123, got %s", creds.AccessKeyID)
				}
			},
		},
		{
			name: "When file does not exist, it should return error",
			setupFunc: func(t *testing.T) string {
				return "/nonexistent/path/to/credentials.json"
			},
			expectError:   true,
			errorContains: "failed to read sts credentials file",
		},
		{
			name:          "When JSON format is invalid, it should return error",
			fileContent:   `{"Credentials": invalid json}`,
			expectError:   true,
			errorContains: "failed to unmarshal sts credentials",
		},
		{
			name:          "When file is empty, it should return error",
			fileContent:   ``,
			expectError:   true,
			errorContains: "failed to unmarshal sts credentials",
		},
		{
			name: "When Credentials field is missing, it should return empty credentials",
			fileContent: `{
  "SomeOtherField": "value"
}`,
			expectError: false,
			validateCreds: func(t *testing.T, creds *aws.Credentials) {
				// When Credentials field is missing, all fields will be empty strings
				if creds.AccessKeyID != "" {
					t.Errorf("Expected empty AccessKeyID, got %s", creds.AccessKeyID)
				}
				if creds.SecretAccessKey != "" {
					t.Errorf("Expected empty SecretAccessKey, got %s", creds.SecretAccessKey)
				}
			},
		},
		{
			name: "When credentials are partial, it should parse available fields",
			fileContent: `{
  "Credentials": {
    "AccessKeyId": "PARTIALKEY",
    "SecretAccessKey": ""
  }
}`,
			expectError: false,
			validateCreds: func(t *testing.T, creds *aws.Credentials) {
				if creds.AccessKeyID != "PARTIALKEY" {
					t.Errorf("Expected AccessKeyID PARTIALKEY, got %s", creds.AccessKeyID)
				}
				if creds.SecretAccessKey != "" {
					t.Errorf("Expected empty SecretAccessKey, got %s", creds.SecretAccessKey)
				}
				if creds.SessionToken != "" {
					t.Errorf("Expected empty SessionToken, got %s", creds.SessionToken)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var filePath string

			if tc.setupFunc != nil {
				filePath = tc.setupFunc(t)
			} else {
				// Create temporary file with test content
				tmpFile, err := os.CreateTemp(t.TempDir(), "sts-creds-*.json")
				if err != nil {
					t.Fatalf("Failed to create temp file: %v", err)
				}
				filePath = tmpFile.Name()

				if tc.fileContent != "" {
					if _, err := tmpFile.WriteString(tc.fileContent); err != nil {
						t.Fatalf("Failed to write to temp file: %v", err)
					}
				}
				tmpFile.Close()
			}

			creds, err := ParseSTSCredentialsFile(filePath)

			if tc.expectError {
				if err == nil {
					t.Error("Expected error but got nil")
					return
				}
				if tc.errorContains != "" && !strings.Contains(err.Error(), tc.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tc.errorContains, err.Error())
				}
				if creds != nil {
					t.Error("Expected nil credentials on error")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
					return
				}
				if creds == nil {
					t.Error("Expected non-nil credentials")
					return
				}
				if tc.validateCreds != nil {
					tc.validateCreds(t, creds)
				}
			}
		})
	}
}

func TestParseSTSCredentialsFile_RealWorldFormat(t *testing.T) {
	realWorldJSON := `{
  "Credentials": {
    "AccessKeyId": "ASIAIOSFODNN7EXAMPLE",
    "SecretAccessKey": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYzEXAMPLEKEY",
    "SessionToken": "FwoGZXIvYXdzEBYaDHExampleToken1234567890ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=",
    "Expiration": "2025-01-30T12:00:00Z"
  }
}`

	tmpFile, err := os.CreateTemp(t.TempDir(), "real-world-sts-*.json")
	if err != nil {
		t.Fatalf("Failed to create temp file: %v", err)
	}
	defer tmpFile.Close()

	if _, err := tmpFile.WriteString(realWorldJSON); err != nil {
		t.Fatalf("Failed to write to temp file: %v", err)
	}

	creds, err := ParseSTSCredentialsFile(tmpFile.Name())
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
		return
	}

	if creds == nil {
		t.Fatal("Expected non-nil credentials")
		return
	}

	expectedAccessKey := "ASIAIOSFODNN7EXAMPLE"
	if creds.AccessKeyID != expectedAccessKey {
		t.Errorf("Expected AccessKeyID %s, got %s", expectedAccessKey, creds.AccessKeyID)
	}

	if creds.SecretAccessKey == "" {
		t.Error("Expected non-empty SecretAccessKey")
	}

	if creds.SessionToken == "" {
		t.Error("Expected non-empty SessionToken")
	}
}
