package util

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	supportawsutil "github.com/openshift/hypershift/support/awsutil"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/middleware"
)

// defaultSTSRegion is the region used for the AssumeRole request when no region is passed and
// none is configured in the environment or shared config.
const defaultSTSRegion = "us-east-1"

// NewSTSSession assumes roleArn with assumeRoleCreds and returns a config that uses the assumed
// role credentials and the HyperShift user agent for agent.
//
// The AssumeRole request is sent to region when it is set, else to the region configured in the
// environment or shared config, else to defaultSTSRegion. The returned config uses region when it
// is set, else the region configured in the environment or shared config, which may be empty.
func NewSTSSession(ctx context.Context, agent, roleArn, region string, assumeRoleCreds *aws.Credentials) (*aws.Config, error) {
	if assumeRoleCreds == nil {
		return nil, fmt.Errorf("assumeRoleCreds cannot be nil")
	}
	if roleArn == "" {
		return nil, fmt.Errorf("roleArn cannot be empty")
	}
	if agent == "" {
		return nil, fmt.Errorf("agent cannot be empty")
	}

	// The STS client cannot resolve an endpoint without a region.
	assumeRoleOptions := []func(*config.LoadOptions) error{
		config.WithCredentialsProvider(credentials.StaticCredentialsProvider{
			Value: *assumeRoleCreds,
		}),
		config.WithDefaultRegion(defaultSTSRegion),
	}
	if region != "" {
		assumeRoleOptions = append(assumeRoleOptions, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, assumeRoleOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	assumedCreds, err := supportawsutil.AssumeRole(ctx, cfg, agent, roleArn)
	if err != nil {
		return nil, fmt.Errorf("STS region %s: %w", cfg.Region, err)
	}

	var loadOptions []func(*config.LoadOptions) error
	loadOptions = append(loadOptions, config.WithCredentialsProvider(
		credentials.StaticCredentialsProvider{
			Value: *assumedCreds,
		},
	))
	if region != "" {
		loadOptions = append(loadOptions, config.WithRegion(region))
	}
	loadOptions = append(loadOptions, config.WithAPIOptions([]func(*middleware.Stack) error{
		awsmiddleware.AddUserAgentKeyValue("openshift.io hypershift", agent),
	}))
	finalCfg, err := config.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return nil, fmt.Errorf("failed to load final config: %w", err)
	}

	return &finalCfg, nil
}

type STSCreds struct {
	Credentials Credentials `json:"Credentials"`
}

// ParseSTSCredentialsFile parses an STS credentials file and returns credentials.
func ParseSTSCredentialsFile(credentialsFile string) (*aws.Credentials, error) {
	var stsCreds STSCreds

	rawSTSCreds, err := os.ReadFile(credentialsFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read sts credentials file: %w", err)
	}
	err = json.Unmarshal(rawSTSCreds, &stsCreds)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal sts credentials: %w", err)
	}

	creds := aws.Credentials{
		AccessKeyID:     stsCreds.Credentials.AccessKeyId,
		SecretAccessKey: stsCreds.Credentials.SecretAccessKey,
		SessionToken:    stsCreds.Credentials.SessionToken,
	}
	return &creds, nil
}

type Credentials struct {
	AccessKeyId     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	SessionToken    string `json:"SessionToken"`
	Expiration      string `json:"Expiration"`
}
