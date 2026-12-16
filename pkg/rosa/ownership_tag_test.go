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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	. "github.com/onsi/gomega"
)

// fakeRoleTagger records the AddRoleTag calls made against it.
type fakeRoleTagger struct {
	calls []string
	err   error
}

func (f *fakeRoleTagger) AddRoleTag(roleName string, key string, value string) error {
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, fmt.Sprintf("%s:%s=%s", roleName, key, value))
	return nil
}

func tag(key, value string) iamtypes.Tag {
	return iamtypes.Tag{Key: aws.String(key), Value: aws.String(value)}
}

func TestOwnershipTagValue(t *testing.T) {
	g := NewWithT(t)
	g.Expect(OwnershipTagValue("my-ns", "my-config")).To(Equal("my-ns/my-config"))

	// Cluster-scoped CRs have no namespace to qualify the name with.
	g.Expect(OwnershipTagValue("", "my-config")).To(Equal("my-config"))
}

// nameOfTotalLength returns a resource name that makes "<namespace>/<name>" exactly total
// characters long, for a namespace of the maximum 63 characters.
func nameOfTotalLength(total int) (namespace, name string) {
	namespace = strings.Repeat("n", 63)
	return namespace, strings.Repeat("x", total-len(namespace)-1)
}

func TestOwnershipTagValueLengthLimit(t *testing.T) {
	t.Run("values at or under the IAM limit are used verbatim", func(t *testing.T) {
		for _, total := range []int{255, maxIAMTagValueLength} {
			g := NewWithT(t)
			namespace, name := nameOfTotalLength(total)

			value := OwnershipTagValue(namespace, name)
			g.Expect(value).To(Equal(namespace+"/"+name), "total %d must not be hashed", total)
			g.Expect(value).To(HaveLen(total))
		}
	})

	t.Run("values over the IAM limit are hashed", func(t *testing.T) {
		g := NewWithT(t)
		namespace, name := nameOfTotalLength(maxIAMTagValueLength + 1)

		value := OwnershipTagValue(namespace, name)
		g.Expect(value).To(HavePrefix(hashedOwnerPrefix))
		g.Expect(len(value)).To(BeNumerically("<=", maxIAMTagValueLength))

		// A hashed value can never be mistaken for a "<namespace>/<name>" one.
		g.Expect(value).ToNot(ContainSubstring("/"))
	})

	t.Run("the longest possible identity still fits", func(t *testing.T) {
		g := NewWithT(t)

		// 63-character namespace plus a 253-character name, the Kubernetes maximums.
		value := OwnershipTagValue(strings.Repeat("n", 63), strings.Repeat("x", 253))
		g.Expect(len(value)).To(BeNumerically("<=", maxIAMTagValueLength))
	})

	t.Run("is deterministic", func(t *testing.T) {
		g := NewWithT(t)
		namespace, name := nameOfTotalLength(maxIAMTagValueLength + 50)

		g.Expect(OwnershipTagValue(namespace, name)).To(Equal(OwnershipTagValue(namespace, name)))
	})

	t.Run("identities sharing a long prefix stay distinct", func(t *testing.T) {
		g := NewWithT(t)

		// Both names are identical well past the IAM limit and differ only in the final
		// character. Truncating would give them the same owner value and let either CR adopt the
		// other's roles.
		namespace := strings.Repeat("n", 63)
		first := OwnershipTagValue(namespace, strings.Repeat("x", 252)+"a")
		second := OwnershipTagValue(namespace, strings.Repeat("x", 252)+"b")

		g.Expect(first).ToNot(Equal(second))
	})

	t.Run("a cluster-scoped name is never hashed", func(t *testing.T) {
		g := NewWithT(t)

		// A name alone maxes out at 253 characters, which already fits.
		name := strings.Repeat("x", 253)
		g.Expect(OwnershipTagValue("", name)).To(Equal(name))
	})
}

func TestOwnershipEnsureRoleTagWithOversizedIdentity(t *testing.T) {
	g := NewWithT(t)
	client := &fakeRoleTagger{}

	namespace, name := nameOfTotalLength(maxIAMTagValueLength + 10)
	ownership := NewROSARoleConfigOwnership(namespace, name)

	// The oversized identity must still produce a usable tag rather than an IAM rejection.
	g.Expect(ownership.EnsureRoleTag(client, "my-role", nil)).To(Succeed())
	g.Expect(client.calls).To(HaveLen(1))
	g.Expect(client.calls[0]).To(HavePrefix("my-role:rosa-role-config=" + hashedOwnerPrefix))

	// The role now carries that tag, so re-reading it is a no-op rather than a conflict.
	tags := []iamtypes.Tag{tag(ROSARoleConfigTagKey, ownership.Owner)}
	g.Expect(ownership.EnsureRoleTag(client, "my-role", tags)).To(Succeed())
	g.Expect(ownership.HasForeignTag(tags)).To(BeFalse())
	g.Expect(client.calls).To(HaveLen(1))
}

func TestOwnershipConstructors(t *testing.T) {
	g := NewWithT(t)

	roleConfig := NewROSARoleConfigOwnership("my-ns", "my-config")
	g.Expect(roleConfig.TagKey).To(Equal("rosa-role-config"))
	g.Expect(roleConfig.Owner).To(Equal("my-ns/my-config"))
	g.Expect(roleConfig.ConflictMessage).To(Equal(ROSARoleConfigOwnershipConflictMessage))

	ocmRoleConfig := NewROSAOCMRoleConfigOwnership("my-ocm-config")
	g.Expect(ocmRoleConfig.TagKey).To(Equal("rosa-ocm-role-config"))
	g.Expect(ocmRoleConfig.Owner).To(Equal("my-ocm-config"))
	g.Expect(ocmRoleConfig.ConflictMessage).To(Equal(ROSAOCMRoleConfigOwnershipConflictMessage))
}

func TestOwnershipHasForeignTag(t *testing.T) {
	ownership := NewROSARoleConfigOwnership("ns", "name")

	tests := []struct {
		name string
		tags []iamtypes.Tag
		want bool
	}{
		{
			name: "no tags",
			tags: nil,
		},
		{
			name: "unrelated tags only",
			tags: []iamtypes.Tag{tag("red-hat-managed", "true")},
		},
		{
			name: "another kind's ownership tag is ignored",
			tags: []iamtypes.Tag{tag(ROSAOCMRoleConfigTagKey, "someone-else")},
		},
		{
			name: "ownership tag matches",
			tags: []iamtypes.Tag{tag("red-hat-managed", "true"), tag(ROSARoleConfigTagKey, "ns/name")},
		},
		{
			name: "ownership tag names another config",
			tags: []iamtypes.Tag{tag(ROSARoleConfigTagKey, "other-ns/other")},
			want: true,
		},
		{
			// IAM resolves tag keys on roles without regard to case, so a differently cased key
			// still names the owner and must be honoured.
			name: "ownership tag with a different key casing names another config",
			tags: []iamtypes.Tag{tag("Rosa-Role-Config", "other-ns/other")},
			want: true,
		},
		{
			name: "ownership tag with a different key casing matches this config",
			tags: []iamtypes.Tag{tag("ROSA-ROLE-CONFIG", "ns/name")},
		},
		{
			// The value comparison stays exact: owners differing only in case are different CRs,
			// because Kubernetes names are case sensitive.
			name: "owner value differing only in case is a different config",
			tags: []iamtypes.Tag{tag(ROSARoleConfigTagKey, "NS/Name")},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(ownership.HasForeignTag(tc.tags)).To(Equal(tc.want))
		})
	}
}

func TestOwnershipCheckTag(t *testing.T) {
	ownership := NewROSARoleConfigOwnership("ns", "name")

	t.Run("missing tag is reported as missing", func(t *testing.T) {
		g := NewWithT(t)
		missing, err := ownership.CheckTag("role", nil)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(missing).To(BeTrue())
	})

	t.Run("matching tag is a no-op", func(t *testing.T) {
		g := NewWithT(t)
		missing, err := ownership.CheckTag("role", []iamtypes.Tag{tag(ROSARoleConfigTagKey, "ns/name")})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(missing).To(BeFalse())
	})

	t.Run("foreign tag is an ownership conflict", func(t *testing.T) {
		g := NewWithT(t)
		missing, err := ownership.CheckTag("role", []iamtypes.Tag{tag(ROSARoleConfigTagKey, "other-ns/other")})
		g.Expect(missing).To(BeFalse())
		g.Expect(err).To(HaveOccurred())
		g.Expect(IsOwnershipConflict(err)).To(BeTrue())
		g.Expect(err.Error()).To(ContainSubstring(ROSARoleConfigOwnershipConflictMessage))

		// The conflicting tag's value must never leak into the error.
		g.Expect(err.Error()).ToNot(ContainSubstring("other-ns/other"))

		var conflict *OwnershipConflictError
		g.Expect(errors.As(err, &conflict)).To(BeTrue())
		g.Expect(conflict.Resource).To(Equal("role"))
		g.Expect(conflict.Ownership).To(Equal(ownership))
	})

	t.Run("reports the OCM role config message for an OCM ownership", func(t *testing.T) {
		g := NewWithT(t)
		ocmOwnership := NewROSAOCMRoleConfigOwnership("my-config")

		_, err := ocmOwnership.CheckTag("role", []iamtypes.Tag{tag(ROSAOCMRoleConfigTagKey, "other-config")})
		g.Expect(IsOwnershipConflict(err)).To(BeTrue())
		g.Expect(err.Error()).To(ContainSubstring(ROSAOCMRoleConfigOwnershipConflictMessage))
		g.Expect(err.Error()).ToNot(ContainSubstring("other-config"))
	})
}

func TestIsOwnershipConflict(t *testing.T) {
	g := NewWithT(t)
	g.Expect(IsOwnershipConflict(nil)).To(BeFalse())
	g.Expect(IsOwnershipConflict(errors.New("boom"))).To(BeFalse())
	g.Expect(IsOwnershipConflict(fmt.Errorf("wrapped: %w", &OwnershipConflictError{}))).To(BeTrue())
}

func TestOwnershipEnsureRoleTag(t *testing.T) {
	ownership := NewROSARoleConfigOwnership("ns", "name")

	t.Run("adds the tag when absent", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{}

		g.Expect(ownership.EnsureRoleTag(client, "my-role", nil)).To(Succeed())
		g.Expect(client.calls).To(Equal([]string{"my-role:rosa-role-config=ns/name"}))
	})

	t.Run("adds the OCM role config tag for an OCM ownership", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{}

		g.Expect(NewROSAOCMRoleConfigOwnership("my-config").EnsureRoleTag(client, "my-role", nil)).To(Succeed())
		g.Expect(client.calls).To(Equal([]string{"my-role:rosa-ocm-role-config=my-config"}))
	})

	t.Run("does not re-tag when the tag already matches", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{}

		tags := []iamtypes.Tag{tag(ROSARoleConfigTagKey, "ns/name")}
		g.Expect(ownership.EnsureRoleTag(client, "my-role", tags)).To(Succeed())
		g.Expect(client.calls).To(BeEmpty())
	})

	t.Run("returns an ownership conflict and does not tag", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{}

		tags := []iamtypes.Tag{tag(ROSARoleConfigTagKey, "other-ns/other")}
		err := ownership.EnsureRoleTag(client, "my-role", tags)
		g.Expect(IsOwnershipConflict(err)).To(BeTrue())
		g.Expect(err.Error()).ToNot(ContainSubstring("other-ns/other"))
		g.Expect(client.calls).To(BeEmpty())
	})

	t.Run("does not overwrite a foreign tag written with a different key casing", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{}

		// IAM would treat an AddRoleTag("rosa-role-config", ...) here as a write to the very same
		// key, silently replacing the other owner, so the conflict has to be caught first.
		tags := []iamtypes.Tag{tag("Rosa-Role-Config", "other-ns/other")}
		err := ownership.EnsureRoleTag(client, "my-role", tags)
		g.Expect(IsOwnershipConflict(err)).To(BeTrue())
		g.Expect(err.Error()).ToNot(ContainSubstring("other-ns/other"))
		g.Expect(client.calls).To(BeEmpty())
	})

	t.Run("does not re-tag when a differently cased key already names this config", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{}

		tags := []iamtypes.Tag{tag("Rosa-Role-Config", "ns/name")}
		g.Expect(ownership.EnsureRoleTag(client, "my-role", tags)).To(Succeed())
		g.Expect(client.calls).To(BeEmpty())
	})

	t.Run("wraps tagging failures", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeRoleTagger{err: errors.New("access denied")}

		err := ownership.EnsureRoleTag(client, "my-role", nil)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("access denied"))
		g.Expect(IsOwnershipConflict(err)).To(BeFalse())
	})
}

const testProviderARN = "arn:aws:iam::123456789012:oidc-provider/test.oidc.url"

// fakeOIDCProviderTagger serves canned tags and records the tags written back.
type fakeOIDCProviderTagger struct {
	tags    []iamtypes.Tag
	written []string
	getErr  error
	tagErr  error
}

func (f *fakeOIDCProviderTagger) GetOpenIDConnectProvider(_ context.Context, _ *iam.GetOpenIDConnectProviderInput, _ ...func(*iam.Options)) (*iam.GetOpenIDConnectProviderOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	return &iam.GetOpenIDConnectProviderOutput{Tags: f.tags}, nil
}

func (f *fakeOIDCProviderTagger) TagOpenIDConnectProvider(_ context.Context, params *iam.TagOpenIDConnectProviderInput, _ ...func(*iam.Options)) (*iam.TagOpenIDConnectProviderOutput, error) {
	if f.tagErr != nil {
		return nil, f.tagErr
	}
	for _, t := range params.Tags {
		f.written = append(f.written, fmt.Sprintf("%s:%s=%s",
			aws.ToString(params.OpenIDConnectProviderArn), aws.ToString(t.Key), aws.ToString(t.Value)))
	}

	return &iam.TagOpenIDConnectProviderOutput{}, nil
}

func TestOIDCProviderTags(t *testing.T) {
	t.Run("returns the provider tags", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{tags: []iamtypes.Tag{tag(ROSARoleConfigTagKey, "ns/name")}}

		tags, err := OIDCProviderTags(context.Background(), client, testProviderARN)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(tags).To(Equal([]iamtypes.Tag{tag(ROSARoleConfigTagKey, "ns/name")}))
	})

	t.Run("wraps read failures with the provider ARN", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{getErr: errors.New("access denied")}

		_, err := OIDCProviderTags(context.Background(), client, testProviderARN)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring(testProviderARN))
		g.Expect(err.Error()).To(ContainSubstring("access denied"))
	})
}

func TestOwnershipEnsureOIDCProviderTag(t *testing.T) {
	ownership := NewROSARoleConfigOwnership("ns", "name")

	t.Run("adds the tag when absent", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{}

		g.Expect(ownership.EnsureOIDCProviderTag(context.Background(), client, testProviderARN, nil)).To(Succeed())
		g.Expect(client.written).To(Equal([]string{testProviderARN + ":rosa-role-config=ns/name"}))
	})

	t.Run("does not re-tag when the tag already matches", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{}

		tags := []iamtypes.Tag{tag(ROSARoleConfigTagKey, "ns/name")}
		g.Expect(ownership.EnsureOIDCProviderTag(context.Background(), client, testProviderARN, tags)).To(Succeed())
		g.Expect(client.written).To(BeEmpty())
	})

	t.Run("returns an ownership conflict and does not tag", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{}

		tags := []iamtypes.Tag{tag(ROSARoleConfigTagKey, "other-ns/other")}
		err := ownership.EnsureOIDCProviderTag(context.Background(), client, testProviderARN, tags)
		g.Expect(IsOwnershipConflict(err)).To(BeTrue())
		g.Expect(err.Error()).ToNot(ContainSubstring("other-ns/other"))
		g.Expect(client.written).To(BeEmpty())
	})

	t.Run("treats a differently cased key as a different tag", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{}

		// Unlike role tag keys, OIDC provider tag keys are case sensitive, so "Rosa-Role-Config"
		// is somebody else's tag and writing ours alongside it does not overwrite anything.
		tags := []iamtypes.Tag{tag("Rosa-Role-Config", "other-ns/other")}
		g.Expect(ownership.EnsureOIDCProviderTag(context.Background(), client, testProviderARN, tags)).To(Succeed())
		g.Expect(client.written).To(Equal([]string{testProviderARN + ":rosa-role-config=ns/name"}))
		g.Expect(ownership.HasForeignOIDCProviderTag(tags)).To(BeFalse())
	})

	t.Run("reports a foreign provider tag", func(t *testing.T) {
		g := NewWithT(t)

		g.Expect(ownership.HasForeignOIDCProviderTag([]iamtypes.Tag{tag(ROSARoleConfigTagKey, "other-ns/other")})).To(BeTrue())
		g.Expect(ownership.HasForeignOIDCProviderTag([]iamtypes.Tag{tag(ROSARoleConfigTagKey, "ns/name")})).To(BeFalse())
		g.Expect(ownership.HasForeignOIDCProviderTag(nil)).To(BeFalse())
	})

	t.Run("wraps tagging failures", func(t *testing.T) {
		g := NewWithT(t)
		client := &fakeOIDCProviderTagger{tagErr: errors.New("access denied")}

		err := ownership.EnsureOIDCProviderTag(context.Background(), client, testProviderARN, nil)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring(testProviderARN))
		g.Expect(err.Error()).To(ContainSubstring("access denied"))
		g.Expect(IsOwnershipConflict(err)).To(BeFalse())
	})
}
