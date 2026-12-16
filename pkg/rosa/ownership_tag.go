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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	ROSARoleConfigOwnershipConflictMessage = "The IAM roles already exist owned by another ROSARoleConfig. Cannot create or retrieve its info"

	// ROSAOCMRoleConfigOwnershipConflictMessage is reported on the ROSAOCMRoleConfig ready
	// condition when the IAM role it would create or adopt is already owned by a different
	// ROSAOCMRoleConfig.
	ROSAOCMRoleConfigOwnershipConflictMessage = "The IAM roles already exist owned by another ROSAOCMRoleConfig. Cannot create or retrieve its info"
)

// OwnershipTagValue returns the ownership tag value identifying a CR. Cluster-scoped CRs pass an
// empty namespace and are identified by name alone.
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

// findTag returns the value of the ownership tag in tags and whether it was present. It is
// unexported on purpose: the tag value may name a CR the caller has no access to and must not
// escape this package. Callers use HasForeignTag instead.
func (o Ownership) findTag(tags []iamtypes.Tag) (string, bool) {
	for _, tag := range tags {
		if aws.ToString(tag.Key) == o.TagKey {
			return aws.ToString(tag.Value), true
		}
	}
	return "", false
}

// HasForeignTag reports whether tags carry an ownership tag naming a CR other than o.Owner. The
// conflicting value is never returned.
func (o Ownership) HasForeignTag(tags []iamtypes.Tag) bool {
	value, found := o.findTag(tags)
	return found && value != o.Owner
}

// CheckTag compares the ownership tag already present on an IAM role against o.Owner. It returns
// whether the tag is missing (and therefore has to be added), and an *OwnershipConflictError when
// the tag names a different CR.
func (o Ownership) CheckTag(resource string, tags []iamtypes.Tag) (missing bool, err error) {
	value, found := o.findTag(tags)
	if !found {
		return true, nil
	}
	if value != o.Owner {
		return false, &OwnershipConflictError{Resource: resource, Ownership: o}
	}
	return false, nil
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
