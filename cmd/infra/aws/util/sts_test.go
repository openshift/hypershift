package util

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	stubAssumedAccessKeyID     = "test-assumed-key"
	stubAssumedSecretAccessKey = "test-assumed-secret"
	stubAssumedSessionToken    = "test-assumed-token"

	stubAssumeRoleResponse = `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>` + stubAssumedAccessKeyID + `</AccessKeyId>
      <SecretAccessKey>` + stubAssumedSecretAccessKey + `</SecretAccessKey>
      <SessionToken>` + stubAssumedSessionToken + `</SessionToken>
      <Expiration>2030-01-01T00:00:00Z</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <Arn>arn:aws:sts::123456789012:assumed-role/TestRole/test-agent</Arn>
      <AssumedRoleId>AROATESTROLEID:test-agent</AssumedRoleId>
    </AssumedRoleUser>
  </AssumeRoleResult>
  <ResponseMetadata><RequestId>test-request-id</RequestId></ResponseMetadata>
</AssumeRoleResponse>`

	stubGetCallerIdentityResponse = `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <GetCallerIdentityResult>
    <Arn>arn:aws:sts::123456789012:assumed-role/TestRole/test-agent</Arn>
    <UserId>AROATESTROLEID:test-agent</UserId>
    <Account>123456789012</Account>
  </GetCallerIdentityResult>
  <ResponseMetadata><RequestId>test-request-id</RequestId></ResponseMetadata>
</GetCallerIdentityResponse>`

	stubInvalidClientTokenIDResponse = `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <Error>
    <Type>Sender</Type>
    <Code>InvalidClientTokenId</Code>
    <Message>The security token included in the request is invalid.</Message>
  </Error>
  <RequestId>test-request-id</RequestId>
</ErrorResponse>`
)

// sigV4CredentialScope captures the access key ID and region from the credential scope of a
// SigV4 Authorization header for STS.
var sigV4CredentialScope = regexp.MustCompile(`Credential=([^/]+)/\d{8}/([^/]*)/sts/aws4_request`)

// stsRequest is what the loopback STS endpoint observed for one request.
type stsRequest struct {
	action          string
	signingKeyID    string
	signingRegion   string
	roleArn         string
	roleSessionName string
	userAgent       string
}

// isolateAWSEnv clears the environment settings the AWS SDK reads for region, profile and
// endpoints, points the shared config files at an empty temporary directory and disables
// IMDS. It returns the path of the shared config file.
func isolateAWSEnv(t *testing.T) string {
	t.Helper()
	for _, key := range []string{
		"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_DEFAULT_PROFILE",
		"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_STS", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS",
		"AWS_USE_FIPS_ENDPOINT", "AWS_USE_DUALSTACK_ENDPOINT",
	} {
		t.Setenv(key, "")
	}
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config")
	t.Setenv("AWS_CONFIG_FILE", configFile)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return configFile
}

// newSTSStub starts a loopback STS endpoint and points AWS_ENDPOINT_URL_STS at it, so no
// request leaves the host. AssumeRole returns the stub credentials, or an InvalidClientTokenId
// error when rejectAssumeRole is set, and GetCallerIdentity succeeds. The returned function
// reports the requests received so far.
//
// A custom STS endpoint bypasses the region requirement of the SDK's endpoint rules, so tests
// assert the SigV4 signing region of the requests rather than an endpoint resolution error.
func newSTSStub(t *testing.T, rejectAssumeRole bool) func() []stsRequest {
	t.Helper()
	var mu sync.Mutex
	var requests []stsRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		request := stsRequest{
			action:          r.PostForm.Get("Action"),
			roleArn:         r.PostForm.Get("RoleArn"),
			roleSessionName: r.PostForm.Get("RoleSessionName"),
			userAgent:       r.Header.Get("User-Agent"),
		}
		if scope := sigV4CredentialScope.FindStringSubmatch(r.Header.Get("Authorization")); scope != nil {
			request.signingKeyID, request.signingRegion = scope[1], scope[2]
		}
		mu.Lock()
		requests = append(requests, request)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/xml")
		switch {
		case request.action == "GetCallerIdentity":
			_, _ = w.Write([]byte(stubGetCallerIdentityResponse))
		case rejectAssumeRole:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(stubInvalidClientTokenIDResponse))
		default:
			_, _ = w.Write([]byte(stubAssumeRoleResponse))
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
	return func() []stsRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
}

func TestNewSTSSession_Validation(t *testing.T) {
	ctx := context.Background()

	testCases := []struct {
		name            string
		agent           string
		roleArn         string
		region          string
		assumeRoleCreds *aws.Credentials
		setup           func(t *testing.T)
		expectError     bool
		errorContains   string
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
			name:    "When AssumeRole is rejected, it should return an error naming the STS region",
			agent:   "test-agent",
			roleArn: "arn:aws:iam::123456789012:role/TestRole",
			region:  "us-east-2",
			assumeRoleCreds: &aws.Credentials{
				AccessKeyID:     "test-key",
				SecretAccessKey: "test-secret",
			},
			setup: func(t *testing.T) {
				isolateAWSEnv(t)
				newSTSStub(t, true)
			},
			expectError:   true,
			errorContains: "STS region us-east-2: failed to assume role",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup(t)
			}
			cfg, err := NewSTSSession(ctx, tc.agent, tc.roleArn, tc.region, tc.assumeRoleCreds)

			if tc.expectError {
				if err == nil {
					t.Error("Expected error but got nil")
					return
				}
				if tc.errorContains != "" && !strings.Contains(err.Error(), tc.errorContains) {
					t.Errorf("Expected error to contain %q, got %q", tc.errorContains, err.Error())
				}
				if cfg != nil {
					t.Error("Expected nil config on error")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if cfg == nil {
					t.Error("Expected non-nil config")
				}
			}
		})
	}

	// The AssumeRole request must be signed for the region argument when it is set, and
	// otherwise for the region resolved from the environment or shared config, falling back
	// to us-east-1. The returned config keeps the region argument or the resolved region.
	// These cases live here so that NewSTSSession keeps a single top-level test (TESTING.md).
	const (
		testAgent   = "test-agent"
		testRoleArn = "arn:aws:iam::123456789012:role/TestRole"
	)
	bootstrapCreds := &aws.Credentials{
		AccessKeyID:     "test-bootstrap-key",
		SecretAccessKey: "test-bootstrap-secret",
		SessionToken:    "test-bootstrap-token",
	}
	regionTestCases := []struct {
		name                 string
		region               string
		env                  map[string]string
		profileRegion        string
		expectedSTSRegion    string
		expectedConfigRegion string
	}{
		{
			name:                 "When region is set and no region is configured in the environment or shared config, it should sign AssumeRole for the region argument",
			region:               "us-east-2",
			expectedSTSRegion:    "us-east-2",
			expectedConfigRegion: "us-east-2",
		},
		{
			name:                 "When region is set and the environment and shared config name other regions, it should sign AssumeRole for the region argument",
			region:               "us-west-2",
			env:                  map[string]string{"AWS_REGION": "eu-west-1", "AWS_DEFAULT_REGION": "ap-south-1"},
			profileRegion:        "ap-southeast-2",
			expectedSTSRegion:    "us-west-2",
			expectedConfigRegion: "us-west-2",
		},
		{
			name:                 "When region is empty and AWS_REGION is set, it should sign AssumeRole for AWS_REGION ahead of AWS_DEFAULT_REGION and the profile region",
			env:                  map[string]string{"AWS_REGION": "eu-west-1", "AWS_DEFAULT_REGION": "ap-south-1"},
			profileRegion:        "ap-southeast-2",
			expectedSTSRegion:    "eu-west-1",
			expectedConfigRegion: "eu-west-1",
		},
		{
			name:                 "When region is empty and AWS_DEFAULT_REGION is set, it should sign AssumeRole for AWS_DEFAULT_REGION ahead of the profile region",
			env:                  map[string]string{"AWS_DEFAULT_REGION": "ap-south-1"},
			profileRegion:        "ap-southeast-2",
			expectedSTSRegion:    "ap-south-1",
			expectedConfigRegion: "ap-south-1",
		},
		{
			name:                 "When region is empty and only the shared config profile sets a region, it should sign AssumeRole for the profile region",
			profileRegion:        "ap-southeast-2",
			expectedSTSRegion:    "ap-southeast-2",
			expectedConfigRegion: "ap-southeast-2",
		},
		{
			name:                 "When region is empty and no region is configured, it should sign AssumeRole for us-east-1 and return a config without a region",
			expectedSTSRegion:    "us-east-1",
			expectedConfigRegion: "",
		},
	}

	for _, tc := range regionTestCases {
		t.Run(tc.name, func(t *testing.T) {
			configFile := isolateAWSEnv(t)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			if tc.profileRegion != "" {
				if err := os.WriteFile(configFile, []byte("[default]\nregion = "+tc.profileRegion+"\n"), 0o600); err != nil {
					t.Fatalf("Failed to write shared config file: %v", err)
				}
			}
			stsRequests := newSTSStub(t, false)

			cfg, err := NewSTSSession(t.Context(), testAgent, testRoleArn, tc.region, bootstrapCreds)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}

			requests := stsRequests()
			if len(requests) != 1 {
				t.Fatalf("Expected 1 STS request, got %d: %+v", len(requests), requests)
			}
			assumeRole := requests[0]
			if assumeRole.action != "AssumeRole" || assumeRole.roleArn != testRoleArn || assumeRole.roleSessionName != testAgent {
				t.Errorf("Expected AssumeRole for %s with session name %s, got %+v", testRoleArn, testAgent, assumeRole)
			}
			if assumeRole.signingKeyID != bootstrapCreds.AccessKeyID {
				t.Errorf("Expected AssumeRole to be signed with the bootstrap credentials, got access key %q", assumeRole.signingKeyID)
			}
			if assumeRole.signingRegion != tc.expectedSTSRegion {
				t.Errorf("Expected AssumeRole to be signed for region %q, got %q", tc.expectedSTSRegion, assumeRole.signingRegion)
			}

			assertAssumedRoleConfig(t, cfg, stsRequests, testAgent, tc.expectedConfigRegion)
		})
	}
}

// assertAssumedRoleConfig checks that cfg uses the assumed role credentials, the expected
// region and the HyperShift user agent, by inspecting cfg and a GetCallerIdentity request
// sent with it to the loopback STS endpoint.
func assertAssumedRoleConfig(t *testing.T, cfg *aws.Config, stsRequests func() []stsRequest, agent, expectedRegion string) {
	t.Helper()
	if cfg.Region != expectedRegion {
		t.Errorf("Expected config region %q, got %q", expectedRegion, cfg.Region)
	}
	creds, err := cfg.Credentials.Retrieve(t.Context())
	if err != nil {
		t.Fatalf("Failed to retrieve credentials from config: %v", err)
	}
	if creds.AccessKeyID != stubAssumedAccessKeyID || creds.SecretAccessKey != stubAssumedSecretAccessKey || creds.SessionToken != stubAssumedSessionToken {
		t.Errorf("Expected the assumed role credentials, got access key %q", creds.AccessKeyID)
	}

	if _, err := sts.NewFromConfig(*cfg).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{}); err != nil {
		t.Fatalf("GetCallerIdentity with the returned config failed: %v", err)
	}
	requests := stsRequests()
	request := requests[len(requests)-1]
	if request.action != "GetCallerIdentity" || request.signingKeyID != stubAssumedAccessKeyID {
		t.Errorf("Expected GetCallerIdentity signed with the assumed role credentials, got %+v", request)
	}
	if expectedRegion != "" && request.signingRegion != expectedRegion {
		t.Errorf("Expected GetCallerIdentity to be signed for region %q, got %q", expectedRegion, request.signingRegion)
	}
	if userAgent := "openshift.io-hypershift/" + agent; !strings.Contains(request.userAgent, userAgent) {
		t.Errorf("Expected user agent to contain %s, got %q", userAgent, request.userAgent)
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
