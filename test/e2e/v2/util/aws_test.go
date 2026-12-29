//go:build e2ev2

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package util

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

type describeGroupsFunc func(context.Context, *ec2.DescribeSecurityGroupsInput, ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error)

func (f describeGroupsFunc) DescribeSecurityGroups(ctx context.Context, in *ec2.DescribeSecurityGroupsInput, opts ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	return f(ctx, in, opts...)
}

func TestWaitForOwnedSecurityGroup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		visible bool
	}{
		{"When an owned group becomes visible after the first lookup, it should return its ID", true},
		{"When no owned group is visible, it should report an error after a bounded wait", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				lookup := describeGroupsFunc(func(ctx context.Context, in *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
					if _, ok := ctx.Deadline(); !ok {
						t.Fatal("lookup has no deadline")
					}
					filters := map[string][]string{}
					for _, f := range in.Filters {
						filters[aws.ToString(f.Name)] = f.Values
					}
					if want := map[string][]string{"group-name": {"run-name"}, "vpc-id": {"vpc-123"}, "tag:owner": {"cluster"}}; !reflect.DeepEqual(filters, want) {
						t.Fatalf("wrong ownership filters: %v", filters)
					}
					// Advance virtual time for the request itself, including the waiter's final attempt.
					time.Sleep(time.Millisecond)
					calls++
					out := &ec2.DescribeSecurityGroupsOutput{}
					if tc.visible && calls > 1 {
						out.SecurityGroups = []ec2types.SecurityGroup{{GroupId: aws.String("sg-123")}}
					}
					return out, nil
				})
				id, err := WaitForOwnedSecurityGroup(t.Context(), lookup, "run-name", "vpc-123", "owner", "cluster")
				if calls < 2 || (tc.visible && (err != nil || id != "sg-123")) || (!tc.visible && (err == nil || id != "")) {
					t.Fatalf("ID %q, err %v after %d calls", id, err, calls)
				}
			})
		})
	}
}

func TestIsSecurityGroupCreateRejected(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   string
		status int
		want   bool
	}{
		{"When EC2 reports a duplicate, it should not clean up the existing group", "InvalidGroup.Duplicate", 400, true},
		{"When EC2 denies the request, it should not look up a group", "UnauthorizedOperation", 403, true},
		{"When EC2 reports a timeout, it should allow ownership lookup", "RequestTimeout", 400, false},
		{"When EC2 reports a server error, it should allow ownership lookup", "InternalError", 500, false},
		{"When the response is lost, it should allow ownership lookup", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := errors.New("connection reset")
			if tc.status != 0 {
				err = &smithyhttp.ResponseError{Response: &smithyhttp.Response{Response: &http.Response{StatusCode: tc.status}}, Err: &smithy.GenericAPIError{Code: tc.code}}
			}
			if got := IsSecurityGroupCreateRejected(fmt.Errorf("create: %w", err)); got != tc.want {
				t.Fatalf("rejected = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLoadAWSInfraConfig(t *testing.T) {
	// Never consult the workstation's credentials or instance metadata.
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	profile := filepath.Join(t.TempDir(), "infra")
	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, profile, containerEndpoint string
	}{
		{"When an infra file only sets a region, it should reject implicit instance credentials", "[default]\nregion=us-east-1\n", ""},
		{"When container credentials are available, it should reject an infra file with no credential source", "[default]\nregion=us-east-1\n", "http://127.0.0.1:1/credentials"},
		{"When a role lacks a declared source, it should reject implicit instance credentials beneath the role", "[default]\nrole_arn=arn:aws:iam::123456789012:role/infra\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "")
			t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", tc.containerEndpoint)
			write(t, profile, tc.profile)
			if _, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1"); err == nil {
				t.Fatal("accepted an explicit profile with no credential source")
			}
		})
	}
	t.Run("When a role uses a static source profile, it should keep the refreshable assume role provider", func(t *testing.T) {
		write(t, profile, "[default]\nrole_arn=arn:aws:iam::123456789012:role/infra\nsource_profile=seed\n[seed]\naws_access_key_id=seed\naws_secret_access_key=seed-secret\n")
		cfg, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1")
		if err != nil || !aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.AssumeRoleProvider)(nil)) {
			t.Fatal("expected an assume role provider backed by the named profile")
		}
	})
	t.Run("When a role explicitly requests instance credentials, it should keep the refreshable assume role provider", func(t *testing.T) {
		write(t, profile, "[default]\nrole_arn=arn:aws:iam::123456789012:role/infra\ncredential_source=Ec2InstanceMetadata\n")
		cfg, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1")
		if err != nil || !aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.AssumeRoleProvider)(nil)) {
			t.Fatal("expected an assume role provider with the declared credential source")
		}
	})
	t.Run("When the explicit profile is invalid, it should return the configuration error", func(t *testing.T) {
		const sensitiveValue = "misplaced-secret"
		write(t, profile, "[default]\nrole_arn=arn:aws:iam::123456789012:role/infra\nsource_profile="+sensitiveValue+"\n")
		if _, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1"); err == nil {
			t.Fatal("expected missing source profile error")
		} else if strings.Contains(err.Error(), sensitiveValue) {
			t.Fatal("configuration error disclosed an infra file value")
		}
	})
	t.Run("When CI supplies a static profile, it should prefer it over ambient credentials", func(t *testing.T) {
		write(t, profile, "[default]\naws_access_key_id=explicit\naws_secret_access_key=explicit-secret\naws_session_token=explicit-token\n")
		cfg, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		creds, err := cfg.Credentials.Retrieve(t.Context())
		if err != nil || creds.AccessKeyID != "explicit" || creds.SessionToken != "explicit-token" || cfg.Region != "us-east-1" {
			t.Fatalf("wrong credentials or region (err=%v)", err)
		}
	})
	t.Run("When no file is supplied, it should use the SDK credential chain", func(t *testing.T) {
		cfg, err := LoadAWSInfraConfig(t.Context(), "", "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		creds, err := cfg.Credentials.Retrieve(t.Context())
		if err != nil || creds.AccessKeyID != "ambient" {
			t.Fatalf("expected ambient credentials (err=%v)", err)
		}
	})
	t.Run("When the infra file specifies web identity, it should keep the refreshable role provider", func(t *testing.T) {
		write(t, profile, "[default]\nrole_arn=arn:aws:iam::123456789012:role/infra\nweb_identity_token_file=/run/secrets/infra/token\n")
		cfg, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		if !aws.IsCredentialsProvider(cfg.Credentials, (*stscreds.WebIdentityRoleProvider)(nil)) {
			t.Fatal("expected refreshable web identity provider")
		}
	})
	t.Run("When process credentials expire, it should refresh them for cleanup using the same config", func(t *testing.T) {
		result := filepath.Join(t.TempDir(), "result.json")
		write(t, profile, fmt.Sprintf("[default]\ncredential_process=cat %q\n", result))
		cfg, err := LoadAWSInfraConfig(t.Context(), profile, "us-east-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"setup", "cleanup"} {
			expires := time.Now().Add(-time.Second)
			if id == "cleanup" {
				expires = time.Now().Add(time.Hour)
			}
			write(t, result, fmt.Sprintf(`{"Version":1,"AccessKeyId":%q,"SecretAccessKey":"secret","SessionToken":"token","Expiration":%q}`, id, expires.UTC().Format(time.RFC3339)))
			creds, err := cfg.Credentials.Retrieve(t.Context())
			if err != nil || creds.AccessKeyID != id || !creds.CanExpire || (id == "cleanup" && creds.Expired()) {
				t.Fatalf("expected %s process credentials (err=%v)", id, err)
			}
		}
	})
}
