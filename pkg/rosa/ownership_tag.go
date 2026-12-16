/*
Copyright 2026 The Kubernetes Authors.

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

package rosa

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

// maxIAMTagValueLength is the maximum length AWS accepts for an IAM tag value. The AWS SDK does
// not export this limit, and the rest of the project hardcodes it as well (see Tags.Validate in
// api/v1beta2/tags.go).
const maxIAMTagValueLength = 256

// hashedOwnerPrefix marks an ownership tag value that holds a digest of the owner identity rather
// than the identity itself. A "<namespace>/<name>" value always contains a "/" and a Kubernetes
// namespace never does, so the two forms can never be confused.
const hashedOwnerPrefix = "sha256-"

const (
	// ROSARoleConfigTagKey is the AWS tag key written on every IAM role a ROSARoleConfig creates.
	// Its value is the owning ROSARoleConfig's "<namespace>/<name>".
	ROSARoleConfigTagKey = "rosa-role-config"

	// ROSAOCMRoleConfigTagKey is the AWS tag key written on the IAM role a ROSAOCMRoleConfig
	// creates. Its value is the owning ROSAOCMRoleConfig's name; ROSAOCMRoleConfig is
	// cluster-scoped, so it has no namespace to qualify the name with.
	ROSAOCMRoleConfigTagKey = "rosa-ocm-role-config"

	// ROSARoleConfigOwnershipConflictMessage is reported on the ROSARoleConfig ready condition
	// when an IAM role it would create or adopt is already owned by a different ROSARoleConfig.
	ROSARoleConfigOwnershipConflictMessage = "The IAM roles already exist owned by another ROSARoleConfig."

	// ROSAOCMRoleConfigOwnershipConflictMessage is reported on the ROSAOCMRoleConfig ready
	// condition when the IAM role it would create or adopt is already owned by a different
	// ROSAOCMRoleConfig.
	ROSAOCMRoleConfigOwnershipConflictMessage = "The IAM roles already exist owned by another ROSAOCMRoleConfig."
)

// OwnershipTagValue returns the ownership tag value identifying a CR. Cluster-scoped CRs pass an
// empty namespace and are identified by name alone.
//
// The value carries no management cluster identity, so it tells apart CRs within one management
// cluster only. Two management clusters applying the same manifest to the same AWS account
// compute the same value and will each treat the other's roles as their own; see the "Creating a
// ROSA HCP cluster" guide, which documents that an AWS account and role prefix must not be shared
// between management clusters.
//
// A Kubernetes namespace (up to 63 characters) and a resource name (up to 253) can together
// exceed what IAM accepts for a tag value, which would make every tag write fail and leave the CR
// unable to claim its roles. Identities that do not fit are replaced by a digest of the whole
// identity rather than truncated: truncation could collapse two distinct CRs onto a single owner
// value and let either one adopt the other's roles.
func OwnershipTagValue(namespace, name string) string {
	value := name
	if namespace != "" {
		value = fmt.Sprintf("%s/%s", namespace, name)
	}
	if len(value) <= maxIAMTagValueLength {
		return value
	}

	sum := sha256.Sum256([]byte(value))

	return hashedOwnerPrefix + hex.EncodeToString(sum[:])
}

// Ownership binds an AWS tag key to the CR that owns the IAM roles carrying that tag, together
// with the message reported when a role turns out to belong to a different CR of the same kind.
type Ownership struct {
	// TagKey is the AWS tag key holding the owner.
	TagKey string

	// Owner identifies the CR that is reconciling, as produced by OwnershipTagValue.
	Owner string

	// ConflictMessage is surfaced on the CR's ready condition when a role is owned by another CR.
	ConflictMessage string
}

// NewROSARoleConfigOwnership returns the Ownership of the IAM roles managed by the namespaced
// ROSARoleConfig identified by namespace and name.
func NewROSARoleConfigOwnership(namespace, name string) Ownership {
	return Ownership{
		TagKey:          ROSARoleConfigTagKey,
		Owner:           OwnershipTagValue(namespace, name),
		ConflictMessage: ROSARoleConfigOwnershipConflictMessage,
	}
}

// NewROSAOCMRoleConfigOwnership returns the Ownership of the IAM role managed by the
// cluster-scoped ROSAOCMRoleConfig identified by name.
func NewROSAOCMRoleConfigOwnership(name string) Ownership {
	return Ownership{
		TagKey:          ROSAOCMRoleConfigTagKey,
		Owner:           OwnershipTagValue("", name),
		ConflictMessage: ROSAOCMRoleConfigOwnershipConflictMessage,
	}
}

// OwnershipConflictError reports that an IAM role carries an ownership tag whose value names a
// different CR than the one currently reconciling.
//
// The conflicting tag value is deliberately not recorded: it names a CR the reader of this error
// may have no access to, so surfacing it through the error, the logs or the ready condition would
// disclose the existence and location of another tenant's resources.
type OwnershipConflictError struct {
	// Resource is the name of the IAM role that is already owned.
	Resource string

	// Ownership is the ownership that was expected on the role.
	Ownership Ownership
}

// Error implements the error interface. It never includes the conflicting tag's value.
func (e *OwnershipConflictError) Error() string {
	return fmt.Sprintf("%s: %q carries a %s tag owned by another resource, expected %q",
		e.Ownership.ConflictMessage, e.Resource, e.Ownership.TagKey, e.Ownership.Owner)
}

// IsOwnershipConflict reports whether err is, or wraps, an *OwnershipConflictError.
func IsOwnershipConflict(err error) bool {
	var conflict *OwnershipConflictError
	return errors.As(err, &conflict)
}

// RoleTagger is the subset of the ROSA AWS client needed to write IAM role tags.
type RoleTagger interface {
	AddRoleTag(roleName string, key string, value string) error
}

// OIDCProviderTagger is the subset of the IAM API needed to read and write the ownership tag on an
// OIDC identity provider. The ROSA AWS client exposes no call for OIDC provider tags, so this goes
// to the IAM API directly; *iam.Client satisfies it.
type OIDCProviderTagger interface {
	GetOpenIDConnectProvider(ctx context.Context, params *iam.GetOpenIDConnectProviderInput, optFns ...func(*iam.Options)) (*iam.GetOpenIDConnectProviderOutput, error)
	TagOpenIDConnectProvider(ctx context.Context, params *iam.TagOpenIDConnectProviderInput, optFns ...func(*iam.Options)) (*iam.TagOpenIDConnectProviderOutput, error)
}

// roleTagKey reports whether key is the ownership tag key of an IAM role.
//
// Tag keys on IAM roles are not case sensitive, and IAM preserves whatever casing was written, so
// the key is matched with EqualFold. Matching exactly would miss an owner tag stored as, say,
// "Rosa-Role-Config": the role would look untagged, deletion would treat it as deletable, and
// AddRoleTag would overwrite the foreign owner because IAM resolves both spellings to one key. A
// role can never carry two keys differing only in case, so the looser match cannot pick the wrong
// tag. The owner value itself is still compared exactly.
func (o Ownership) roleTagKey(key string) bool {
	return strings.EqualFold(key, o.TagKey)
}

// oidcProviderTagKey reports whether key is the ownership tag key of an OIDC identity provider.
//
// Unlike role tag keys, provider tag keys are case sensitive: two keys differing only in case are
// two distinct tags, so only an exact match identifies ours.
func (o Ownership) oidcProviderTagKey(key string) bool {
	return key == o.TagKey
}

// findTag returns the value of the ownership tag in tags and whether it was present, comparing tag
// keys with matchesKey. It is unexported on purpose: the tag value may name a CR the caller has no
// access to and must not escape this package. Callers use HasForeignTag instead.
func (o Ownership) findTag(tags []iamtypes.Tag, matchesKey func(key string) bool) (string, bool) {
	for _, tag := range tags {
		if matchesKey(aws.ToString(tag.Key)) {
			return aws.ToString(tag.Value), true
		}
	}
	return "", false
}

// checkTag compares the ownership tag already present on an AWS resource against o.Owner. It
// returns whether the tag is missing (and therefore has to be added), and an
// *OwnershipConflictError when the tag names a different CR.
func (o Ownership) checkTag(resource string, tags []iamtypes.Tag, matchesKey func(key string) bool) (missing bool, err error) {
	value, found := o.findTag(tags, matchesKey)
	if !found {
		return true, nil
	}
	if value != o.Owner {
		return false, &OwnershipConflictError{Resource: resource, Ownership: o}
	}
	return false, nil
}

// HasForeignTag reports whether an IAM role's tags carry an ownership tag naming a CR other than
// o.Owner. The conflicting value is never returned.
func (o Ownership) HasForeignTag(tags []iamtypes.Tag) bool {
	value, found := o.findTag(tags, o.roleTagKey)
	return found && value != o.Owner
}

// HasForeignOIDCProviderTag reports whether an OIDC identity provider's tags carry an ownership tag
// naming a CR other than o.Owner. The conflicting value is never returned.
func (o Ownership) HasForeignOIDCProviderTag(tags []iamtypes.Tag) bool {
	value, found := o.findTag(tags, o.oidcProviderTagKey)
	return found && value != o.Owner
}

// CheckTag compares the ownership tag already present on an IAM role against o.Owner. It returns
// whether the tag is missing (and therefore has to be added), and an *OwnershipConflictError when
// the tag names a different CR.
func (o Ownership) CheckTag(resource string, tags []iamtypes.Tag) (missing bool, err error) {
	return o.checkTag(resource, tags, o.roleTagKey)
}

// CheckOIDCProviderTag compares the ownership tag already present on an OIDC identity provider
// against o.Owner, the same way CheckTag does for an IAM role.
func (o Ownership) CheckOIDCProviderTag(providerARN string, tags []iamtypes.Tag) (missing bool, err error) {
	return o.checkTag(providerARN, tags, o.oidcProviderTagKey)
}

// EnsureRoleTag verifies the ownership tag on an IAM role that already exists in AWS. The tag is
// added when absent; an *OwnershipConflictError is returned when it names a different CR.
func (o Ownership) EnsureRoleTag(client RoleTagger, roleName string, tags []iamtypes.Tag) error {
	missing, err := o.CheckTag(roleName, tags)
	if err != nil {
		return err
	}
	if !missing {
		return nil
	}
	if err := client.AddRoleTag(roleName, o.TagKey, o.Owner); err != nil {
		return fmt.Errorf("failed to tag role %q with %s=%q: %w", roleName, o.TagKey, o.Owner, err)
	}
	return nil
}

// OIDCProviderTags returns the tags attached to the OIDC identity provider with the given ARN.
func OIDCProviderTags(ctx context.Context, client OIDCProviderTagger, providerARN string) ([]iamtypes.Tag, error) {
	out, err := client.GetOpenIDConnectProvider(ctx, &iam.GetOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: aws.String(providerARN),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get OIDC provider %q: %w", providerARN, err)
	}

	return out.Tags, nil
}

// EnsureOIDCProviderTag verifies the ownership tag on an OIDC identity provider that already
// exists in AWS, given the tags it currently carries. The tag is added when absent; an
// *OwnershipConflictError is returned when it names a different CR.
//
// A provider that was just created carries no ownership tag yet, so callers may pass nil tags.
func (o Ownership) EnsureOIDCProviderTag(ctx context.Context, client OIDCProviderTagger, providerARN string, tags []iamtypes.Tag) error {
	missing, err := o.CheckOIDCProviderTag(providerARN, tags)
	if err != nil {
		return err
	}
	if !missing {
		return nil
	}
	if _, err := client.TagOpenIDConnectProvider(ctx, &iam.TagOpenIDConnectProviderInput{
		OpenIDConnectProviderArn: aws.String(providerARN),
		Tags: []iamtypes.Tag{{
			Key:   aws.String(o.TagKey),
			Value: aws.String(o.Owner),
		}},
	}); err != nil {
		return fmt.Errorf("failed to tag OIDC provider %q with %s=%q: %w", providerARN, o.TagKey, o.Owner, err)
	}

	return nil
}
