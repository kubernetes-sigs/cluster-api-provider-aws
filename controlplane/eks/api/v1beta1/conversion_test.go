/*
Copyright 2021 The Kubernetes Authors.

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

package v1beta1

import (
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/apitesting/fuzzer"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	runtimeserializer "k8s.io/apimachinery/pkg/runtime/serializer"
	"sigs.k8s.io/randfill"

	"sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/eks/api/v1beta2"
	utilconversion "sigs.k8s.io/cluster-api/util/conversion"
)

func fuzzFuncs(_ runtimeserializer.CodecFactory) []interface{} {
	return []interface{}{
		AWSManagedControlPlaneFuzzer,
	}
}

func AWSManagedControlPlaneFuzzer(obj *AWSManagedControlPlane, c randfill.Continue) {
	c.FillNoCustom(obj)
	obj.Spec.DisableVPCCNI = false
}

func TestFuzzyConversion(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(AddToScheme(scheme)).To(Succeed())
	g.Expect(v1beta2.AddToScheme(scheme)).To(Succeed())

	t.Run("for AWSManagedControlPlane", utilconversion.FuzzTestFunc(utilconversion.FuzzTestFuncInput{
		Scheme:      scheme,
		Hub:         &v1beta2.AWSManagedControlPlane{},
		Spoke:       &AWSManagedControlPlane{},
		FuzzerFuncs: []fuzzer.FuzzerFuncs{fuzzFuncs},
	}))
}

func TestAWSManagedControlPlaneOIDCIdentityProviderConfigsRoundTrip(t *testing.T) {
	g := NewWithT(t)
	hub := &v1beta2.AWSManagedControlPlane{
		Spec: v1beta2.AWSManagedControlPlaneSpec{
			OIDCIdentityProviderConfigs: []v1beta2.OIDCIdentityProviderConfig{
				{IdentityProviderConfigName: "a", ClientID: "client-a", IssuerURL: "https://a.example"},
				{IdentityProviderConfigName: "b", ClientID: "client-b", IssuerURL: "https://b.example"},
			},
		},
		Status: v1beta2.AWSManagedControlPlaneStatus{
			IdentityProviderStatuses: []v1beta2.IdentityProviderStatus{
				{IdentityProviderConfigName: "a", ARN: "arn:a", Status: "ACTIVE"},
				{IdentityProviderConfigName: "b", ARN: "arn:b", Status: "ACTIVE"},
			},
		},
	}

	spoke := &AWSManagedControlPlane{}
	g.Expect(spoke.ConvertFrom(hub)).To(Succeed())
	restored := &v1beta2.AWSManagedControlPlane{}
	g.Expect(spoke.ConvertTo(restored)).To(Succeed())
	g.Expect(restored.Spec.OIDCIdentityProviderConfigs).To(Equal(hub.Spec.OIDCIdentityProviderConfigs))
	g.Expect(restored.Status.IdentityProviderStatuses).To(Equal(hub.Status.IdentityProviderStatuses))

	spoke = &AWSManagedControlPlane{}
	g.Expect(spoke.ConvertFrom(hub)).To(Succeed())
	spoke.Spec.OIDCIdentityProviderConfig = &OIDCIdentityProviderConfig{IdentityProviderConfigName: "c", ClientID: "client-c", IssuerURL: "https://c.example"}
	restored = &v1beta2.AWSManagedControlPlane{}
	g.Expect(spoke.ConvertTo(restored)).To(Succeed())
	g.Expect(restored.Spec.OIDCIdentityProviderConfigs).To(BeEmpty())
	g.Expect(restored.Spec.SingularOIDCIdentityProviderConfig().IdentityProviderConfigName).To(Equal("c"))
}

func TestAWSManagedControlPlaneV1Beta2ConditionsRoundTrip(t *testing.T) {
	g := NewWithT(t)
	hub := &v1beta2.AWSManagedControlPlane{}
	hub.SetV1Beta2Conditions([]metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available"}})

	spoke := &AWSManagedControlPlane{}
	g.Expect(spoke.ConvertFrom(hub)).To(Succeed())
	restored := &v1beta2.AWSManagedControlPlane{}
	g.Expect(spoke.ConvertTo(restored)).To(Succeed())
	g.Expect(restored.GetV1Beta2Conditions()).To(Equal(hub.GetV1Beta2Conditions()))
}
