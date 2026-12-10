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

package eks

import (
	"testing"

	. "github.com/onsi/gomega"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	ekscontrolplanev1 "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/eks/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/eks/identityprovider"
)

func TestIdentityProviderTags(t *testing.T) {
	g := NewWithT(t)
	clusterName := "test-cluster"
	additionalTags := infrav1.Tags{"team": "platform", "env": "dev"}
	providerTags := infrav1.Tags{"env": "prod"}

	tags := identityProviderTags(clusterName, additionalTags, providerTags)

	g.Expect(tags).To(Equal(infrav1.Tags{
		"team":                             "platform",
		"env":                              "prod",
		infrav1.ClusterTagKey(clusterName): string(infrav1.ResourceLifecycleOwned),
	}))
	g.Expect(additionalTags).To(Equal(infrav1.Tags{"team": "platform", "env": "dev"}))
	g.Expect(identityProviderTags(clusterName, nil, nil)).To(Equal(infrav1.Tags{
		infrav1.ClusterTagKey(clusterName): string(infrav1.ResourceLifecycleOwned),
	}))
}

func TestFilterManagedIdentityProviders(t *testing.T) {
	clusterName := "test-cluster"
	nameToCurrent := map[string]*identityprovider.OidcIdentityProviderConfig{
		"declared": {IdentityProviderConfigName: "declared"},
		"owned": {
			IdentityProviderConfigName: "owned",
			Tags:                       infrav1.Tags{infrav1.ClusterTagKey(clusterName): string(infrav1.ResourceLifecycleOwned)},
		},
		"other-cluster": {
			IdentityProviderConfigName: "other-cluster",
			Tags:                       infrav1.Tags{infrav1.ClusterTagKey("other"): string(infrav1.ResourceLifecycleOwned)},
		},
		"manual": {IdentityProviderConfigName: "manual"},
	}

	testCases := []struct {
		name           string
		desiredConfigs []ekscontrolplanev1.OIDCIdentityProviderConfig
		expectNames    []string
	}{
		{
			name:        "nothing declared",
			expectNames: []string{"owned"},
		},
		{
			name:           "declared without tag",
			desiredConfigs: []ekscontrolplanev1.OIDCIdentityProviderConfig{{IdentityProviderConfigName: "declared"}},
			expectNames:    []string{"declared", "owned"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			g := NewWithT(t)

			ret := filterManagedIdentityProviders(nameToCurrent, testCase.desiredConfigs, clusterName)

			names := []string{}
			for name := range ret {
				names = append(names, name)
			}
			g.Expect(names).To(ConsistOf(testCase.expectNames))
		})
	}
}
