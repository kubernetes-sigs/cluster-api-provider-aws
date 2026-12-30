/*
Copyright 2025 The Kubernetes Authors.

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

// Package identity provides the AWSPrincipalTypeProvider interface and its implementations.
package identity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	corev1 "k8s.io/api/core/v1"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	awsmetrics "sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/metrics"
	stsservice "sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services/sts"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/logger"
)

// AWSPrincipalTypeProvider defines the interface for AWS Principal Type Provider.
type AWSPrincipalTypeProvider interface {
	aws.CredentialsProvider
	// Hash returns a unique hash of the data forming the V2 credentials
	// for this Principal
	Hash() (string, error)
	Name() string
}

// NewAWSStaticPrincipalTypeProvider will create a new AWSStaticPrincipalTypeProvider from a given AWSClusterStaticIdentity.
func NewAWSStaticPrincipalTypeProvider(identity *infrav1.AWSClusterStaticIdentity, secret *corev1.Secret) *AWSStaticPrincipalTypeProvider {
	accessKeyID := string(secret.Data["AccessKeyID"])
	secretAccessKey := string(secret.Data["SecretAccessKey"])
	sessionToken := string(secret.Data["SessionToken"])

	credProvider := credentials.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, sessionToken)
	credCache := aws.NewCredentialsCache(credProvider)
	return &AWSStaticPrincipalTypeProvider{
		Principal:       identity,
		credentials:     credCache,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
	}
}

// defaultAssumeRoleExpiryWindow refreshes assumed-role credentials well ahead of
// expiration so downstream tokens (such as 15-minute EKS bearer tokens) are not
// minted from credentials that expire before the token itself.
const defaultAssumeRoleExpiryWindow = 20 * time.Minute

// A 15-minute EKS token must be signed by credentials that outlive the token.
// A 30-minute session with a 20-minute cache window leaves at least 20 minutes
// on the underlying STS credentials whenever the cache supplies them.
const minimumAssumeRoleDuration = 30 * time.Minute

func assumeRoleDuration(durationSeconds int32) time.Duration {
	duration := time.Duration(durationSeconds) * time.Second
	if duration < minimumAssumeRoleDuration {
		return minimumAssumeRoleDuration
	}
	return duration
}

// GetAssumeRoleCredentialsCache will return the CredentialsCache of a given AWSRolePrincipalTypeProvider.
func GetAssumeRoleCredentialsCache(ctx context.Context, roleIdentityProvider *AWSRolePrincipalTypeProvider, optFns []func(*config.LoadOptions) error) (*aws.CredentialsCache, error) {
	cfg, err := config.LoadDefaultConfig(ctx, optFns...)
	if err != nil {
		return nil, err
	}

	stsOpts := sts.WithAPIOptions(
		awsmetrics.WithMiddlewares("identity provider", roleIdentityProvider.Principal),
		awsmetrics.WithCAPAUserAgentMiddleware())
	stsClient := sts.NewFromConfig(cfg, stsOpts)
	credsProvider := stscreds.NewAssumeRoleProvider(stsClient, roleIdentityProvider.Principal.Spec.RoleArn, func(o *stscreds.AssumeRoleOptions) {
		if roleIdentityProvider.Principal.Spec.ExternalID != "" {
			o.ExternalID = aws.String(roleIdentityProvider.Principal.Spec.ExternalID)
		}
		o.RoleSessionName = roleIdentityProvider.Principal.Spec.SessionName
		if roleIdentityProvider.Principal.Spec.InlinePolicy != "" {
			o.Policy = aws.String(roleIdentityProvider.Principal.Spec.InlinePolicy)
		}
		o.Duration = assumeRoleDuration(roleIdentityProvider.Principal.Spec.DurationSeconds)
		// For testing
		if roleIdentityProvider.stsClient != nil {
			o.Client = roleIdentityProvider.stsClient
		}
	})

	return aws.NewCredentialsCache(credsProvider, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = defaultAssumeRoleExpiryWindow
	}), nil
}

// NewAWSRolePrincipalTypeProvider will create a new AWSRolePrincipalTypeProvider from an AWSClusterRoleIdentity.
func NewAWSRolePrincipalTypeProvider(identity *infrav1.AWSClusterRoleIdentity, sourceProvider AWSPrincipalTypeProvider, region string, log logger.Wrapper) *AWSRolePrincipalTypeProvider {
	return &AWSRolePrincipalTypeProvider{
		credentials:    nil,
		stsClient:      nil,
		region:         region,
		Principal:      identity,
		sourceProvider: sourceProvider,
		log:            log.WithName("AWSRolePrincipalTypeProvider"),
	}
}

// AWSStaticPrincipalTypeProvider defines the specs for a static AWSPrincipalTypeProvider.
type AWSStaticPrincipalTypeProvider struct {
	Principal   *infrav1.AWSClusterStaticIdentity
	credentials *aws.CredentialsCache
	// these are for tests :/
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// Hash returns a SHA-256 digest of the AWSStaticPrincipalTypeProvider.
func (p *AWSStaticPrincipalTypeProvider) Hash() (string, error) {
	var roleIdentityValue bytes.Buffer
	err := gob.NewEncoder(&roleIdentityValue).Encode(p)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(roleIdentityValue.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// Retrieve returns the credential values for the AWSStaticPrincipalTypeProvider.
func (p *AWSStaticPrincipalTypeProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	return p.credentials.Retrieve(ctx)
}

// Name returns the name of the AWSStaticPrincipalTypeProvider.
func (p *AWSStaticPrincipalTypeProvider) Name() string {
	return p.Principal.Name
}

// AWSRolePrincipalTypeProvider defines the specs for a AWSPrincipalTypeProvider with a role.
type AWSRolePrincipalTypeProvider struct {
	Principal      *infrav1.AWSClusterRoleIdentity
	credentials    *aws.CredentialsCache
	region         string
	sourceProvider AWSPrincipalTypeProvider
	log            logger.Wrapper
	stsClient      stsservice.STSClient
}

// Hash returns a SHA-256 digest of the AWSRolePrincipalTypeProvider.
func (p *AWSRolePrincipalTypeProvider) Hash() (string, error) {
	var roleIdentityValue bytes.Buffer
	err := gob.NewEncoder(&roleIdentityValue).Encode(p)
	if err != nil {
		return "", err
	}
	// gob only encodes exported fields, so neither the region nor the source provider
	// holding the credentials used to assume this role is covered by the encoding above.
	// Without the region, two clusters in different regions sharing one
	// AWSClusterRoleIdentity collide on a single cached provider and the second one
	// assumes the role against the first one's regional STS endpoint. Without the source
	// provider, rotating those credentials leaves the hash unchanged and a cached
	// provider built from the previous credentials is reused.
	roleIdentityValue.WriteString(p.region)
	if p.sourceProvider != nil {
		sourceHash, err := p.sourceProvider.Hash()
		if err != nil {
			return "", err
		}
		roleIdentityValue.WriteString(sourceHash)
	}
	sum := sha256.Sum256(roleIdentityValue.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// Name returns the name of the AWSRolePrincipalTypeProvider.
func (p *AWSRolePrincipalTypeProvider) Name() string {
	return p.Principal.Name
}

// Retrieve returns the credential values for the AWSRolePrincipalTypeProvider.
func (p *AWSRolePrincipalTypeProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	if p.credentials == nil {
		optFns := []func(*config.LoadOptions) error{config.WithRegion(p.region)}
		if p.sourceProvider != nil {
			sourceCreds, err := p.sourceProvider.Retrieve(ctx)
			if err != nil {
				return aws.Credentials{}, err
			}
			optFns = append(optFns, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(sourceCreds.AccessKeyID, sourceCreds.SecretAccessKey, sourceCreds.SessionToken)))
		}

		creds, err := GetAssumeRoleCredentialsCache(ctx, p, optFns)
		if err != nil {
			return aws.Credentials{}, err
		}
		// Update credentials
		p.credentials = creds
	}
	return p.credentials.Retrieve(ctx)
}
