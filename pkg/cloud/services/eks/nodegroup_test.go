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
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/go-logr/logr"
	"github.com/golang/mock/gomock"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	ekscontrolplanev1 "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/eks/api/v1beta2"
	expinfrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/services/eks/mock_eksiface"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/logger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func TestReconcileNodegroupWaitFailureWithExternalAutoscaler(t *testing.T) {
	for _, status := range []ekstypes.NodegroupStatus{ekstypes.NodegroupStatusCreating, ekstypes.NodegroupStatusUpdating} {
		t.Run(string(status), func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
			g.Expect(expinfrav1.AddToScheme(scheme)).To(Succeed())

			meta := metav1.ObjectMeta{Name: "workers", Namespace: "default"}
			pool := &clusterv1.MachinePool{ObjectMeta: meta}
			pool.Annotations = map[string]string{clusterv1.ReplicasManagedByAnnotation: "true"}
			pool.Spec.Replicas = aws.Int32(2)
			managedPool := &expinfrav1.AWSManagedMachinePool{ObjectMeta: meta}
			managedPool.Spec.EKSNodegroupName = "workers"
			controlPlane := &ekscontrolplanev1.AWSManagedControlPlane{}
			controlPlane.Spec.EKSClusterName = "test-cluster"
			client := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(managedPool).WithObjects(managedPool, pool).Build()
			sc, err := scope.NewManagedMachinePoolScope(scope.ManagedMachinePoolScopeParams{
				Client:             client,
				Cluster:            &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
				ControlPlane:       controlPlane,
				MachinePool:        pool,
				ManagedMachinePool: managedPool,
			})
			g.Expect(err).NotTo(HaveOccurred())

			eksClient := mock_eksiface.NewMockEKSAPI(gomock.NewController(t))
			eksClient.EXPECT().DescribeNodegroup(gomock.Any(), gomock.Any()).Return(&eks.DescribeNodegroupOutput{
				Nodegroup: &ekstypes.Nodegroup{
					Status:        status,
					Tags:          map[string]string{infrav1.ClusterAWSCloudProviderTagKey(sc.ClusterName()): "owned"},
					ScalingConfig: &ekstypes.NodegroupScalingConfig{DesiredSize: aws.Int32(3)},
				},
			}, nil)
			eksClient.EXPECT().WaitUntilNodegroupActive(gomock.Any(), gomock.Any(), gomock.Any()).Return(context.DeadlineExceeded)
			svc := &NodegroupService{scope: sc, EKSClient: eksClient}

			g.Expect(svc.reconcileNodegroup(t.Context())).To(MatchError(context.DeadlineExceeded))
			g.Expect(*pool.Spec.Replicas).To(Equal(int32(2)))
		})
	}
}

func TestWaitForNodegroupActiveNotFoundAfterWait(t *testing.T) {
	g := NewWithT(t)
	sc := &scope.ManagedMachinePoolScope{
		Logger:             *logger.NewLogger(logr.Discard()),
		ControlPlane:       &ekscontrolplanev1.AWSManagedControlPlane{},
		ManagedMachinePool: &expinfrav1.AWSManagedMachinePool{},
	}
	sc.ControlPlane.Spec.EKSClusterName = "test-cluster"
	sc.ManagedMachinePool.Spec.EKSNodegroupName = "workers"

	eksClient := mock_eksiface.NewMockEKSAPI(gomock.NewController(t))
	gomock.InOrder(
		eksClient.EXPECT().WaitUntilNodegroupActive(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil),
		eksClient.EXPECT().DescribeNodegroup(gomock.Any(), gomock.Any()).Return(nil, &ekstypes.ResourceNotFoundException{}),
	)
	svc := &NodegroupService{scope: sc, EKSClient: eksClient}

	ng, err := svc.waitForNodegroupActive(t.Context())
	g.Expect(err).To(MatchError(`EKS nodegroup "workers" not found after wait`))
	g.Expect(ng).To(BeNil())
}
