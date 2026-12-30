/*
 Copyright The Kubernetes Authors.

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

package scope

import (
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	expinfrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/exp/api/v1beta2"
)

func TestManagedMachinePoolScopeIsAMIManagedByEKS(t *testing.T) {
	tests := []struct {
		name              string
		amiType           *expinfrav1.ManagedMachineAMIType
		awsLaunchTemplate *expinfrav1.AWSLaunchTemplate
		want              bool
	}{
		{
			name:    "amiType set, no launch template",
			amiType: ptr.To(expinfrav1.Al2023x86_64),
			want:    true,
		},
		{
			name:              "amiType set, launch template without AMI",
			amiType:           ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{},
			want:              true,
		},
		{
			name:    "amiType set, launch template with AMI ID",
			amiType: ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{
				AMI: infrav1.AMIReference{ID: ptr.To("ami-123")},
			},
			want: false,
		},
		{
			name:    "amiType set, launch template with AMI filters",
			amiType: ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{
				AMI: infrav1.AMIReference{Filters: []infrav1.Filter{{Name: "name", Values: []string{"my-ami-*"}}}},
			},
			want: false,
		},
		{
			name:    "amiType set, launch template with EKS lookup type",
			amiType: ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{
				AMI: infrav1.AMIReference{EKSOptimizedLookupType: ptr.To(infrav1.AmazonLinux2023)},
			},
			want: false,
		},
		{
			name:              "amiType set, launch template with image lookup format",
			amiType:           ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{ImageLookupFormat: "capa-ami-{{.BaseOS}}-?{{.K8sVersion}}-*"},
			want:              false,
		},
		{
			name:              "amiType set, launch template with image lookup org",
			amiType:           ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{ImageLookupOrg: "123456789012"},
			want:              false,
		},
		{
			name:              "amiType set, launch template with image lookup base OS",
			amiType:           ptr.To(expinfrav1.Al2023x86_64),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{ImageLookupBaseOS: "ubuntu-24.04"},
			want:              false,
		},
		{
			name:              "amiType CUSTOM",
			amiType:           ptr.To(expinfrav1.Custom),
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{},
			want:              false,
		},
		{
			name:              "amiType not set",
			awsLaunchTemplate: &expinfrav1.AWSLaunchTemplate{},
			want:              false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			s := &ManagedMachinePoolScope{
				ManagedMachinePool: &expinfrav1.AWSManagedMachinePool{
					Spec: expinfrav1.AWSManagedMachinePoolSpec{
						AMIType:           tt.amiType,
						AWSLaunchTemplate: tt.awsLaunchTemplate,
					},
				},
			}
			g.Expect(s.IsAMIManagedByEKS()).To(Equal(tt.want))
		})
	}
}
