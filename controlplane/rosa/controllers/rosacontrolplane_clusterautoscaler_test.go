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

package controllers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	. "github.com/onsi/gomega"
	v1 "github.com/openshift-online/ocm-sdk-go/clustersmgmt/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rosacontrolplanev1 "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/rosa/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/logger"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/rosa"
	"sigs.k8s.io/cluster-api-provider-aws/v2/test/mocks"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

const testAutoscalerClusterID = "cluster-123"

func newAutoscalerTestScope(spec *rosacontrolplanev1.ClusterAutoscaler) *scope.ROSAControlPlaneScope {
	return &scope.ROSAControlPlaneScope{
		ControlPlane: &rosacontrolplanev1.ROSAControlPlane{
			Spec: rosacontrolplanev1.RosaControlPlaneSpec{ClusterAutoscaler: spec},
		},
		Logger: *logger.FromContext(context.TODO()),
	}
}

func newTestOCMAutoscaler(g *WithT, maxNodesTotal int) *v1.ClusterAutoscaler {
	autoscaler, err := v1.NewClusterAutoscaler().
		ResourceLimits(v1.NewAutoscalerResourceLimits().MaxNodesTotal(maxNodesTotal)).
		MaxPodGracePeriod(600).
		MaxNodeProvisionTime("15m").
		PodPriorityThreshold(-10).
		Build()
	g.Expect(err).ToNot(HaveOccurred())
	return autoscaler
}

func newTestCluster(g *WithT) *v1.Cluster {
	cluster, err := v1.NewCluster().ID(testAutoscalerClusterID).Build()
	g.Expect(err).ToNot(HaveOccurred())
	return cluster
}

func TestReconcileClusterAutoscaler(t *testing.T) {
	t.Run("never managed: reports the OCM values in status and never patches", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 50), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		rosaScope := newAutoscalerTestScope(nil)

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.ResourceLimits.MaxNodesTotal).To(HaveValue(Equal(int32(50))))
		g.Expect(v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeNil())
	})

	t.Run("never managed: a read failure is not returned and keeps the previous status", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(nil, &rosa.OCMAPIError{Status: http.StatusServiceUnavailable})

		rosaScope := newAutoscalerTestScope(nil)
		previous := &rosacontrolplanev1.ClusterAutoscalerStatus{MaxPodGracePeriod: ptr.To[int32](600)}
		rosaScope.ControlPlane.Status.ClusterAutoscaler = previous

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler).To(BeIdenticalTo(previous))
		g.Expect(v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeNil())
	})

	t.Run("removed: resets OCM to the defaults and stops managing", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 50), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), testAutoscalerClusterID, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, patch *v1.ClusterAutoscaler) (*v1.ClusterAutoscaler, error) {
				g.Expect(rosa.ClusterAutoscalerPatchFields(patch)).To(Equal([]string{"resourceLimits.maxNodesTotal"}))
				g.Expect(patch.ResourceLimits().MaxNodesTotal()).To(Equal(0))
				return newTestOCMAutoscaler(g, 0), nil
			})

		// The condition marks an autoscaler that was managed before spec.clusterAutoscaler was removed.
		rosaScope := newAutoscalerTestScope(nil)
		v1beta1conditions.MarkTrue(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.ResourceLimits).To(BeNil())
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.MaxPodGracePeriod).To(HaveValue(Equal(int32(600))))
		g.Expect(v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeNil())
	})

	t.Run("removed: no PATCH when OCM already has the defaults", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 0), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		rosaScope := newAutoscalerTestScope(nil)
		v1beta1conditions.MarkTrue(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)
		rosaScope.ControlPlane.Status.ClusterAutoscaler = &rosacontrolplanev1.ClusterAutoscalerStatus{MaxPodGracePeriod: ptr.To[int32](900)}

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.MaxPodGracePeriod).To(HaveValue(Equal(int32(600))))
		g.Expect(v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeNil())
	})

	t.Run("removed: a failed reset keeps the condition so it is retried", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 50), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), testAutoscalerClusterID, gomock.Any()).
			Return(nil, &rosa.OCMAPIError{Status: http.StatusServiceUnavailable})

		rosaScope := newAutoscalerTestScope(nil)
		v1beta1conditions.MarkTrue(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).To(HaveOccurred())
		g.Expect(v1beta1conditions.GetReason(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(Equal(rosacontrolplanev1.ReconciliationFailedReason))
	})

	t.Run("managed: no PATCH when OCM already matches", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 50), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		rosaScope := newAutoscalerTestScope(&rosacontrolplanev1.ClusterAutoscaler{
			ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{MaxNodesTotal: ptr.To[int32](50)},
		})

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.IsTrue(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeTrue())
	})

	t.Run("managed: PATCHes only the differing field and reports the updated values", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 0), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), testAutoscalerClusterID, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ string, patch *v1.ClusterAutoscaler) (*v1.ClusterAutoscaler, error) {
				g.Expect(rosa.ClusterAutoscalerPatchFields(patch)).To(Equal([]string{"resourceLimits.maxNodesTotal"}))
				g.Expect(patch.ResourceLimits().MaxNodesTotal()).To(Equal(50))
				return newTestOCMAutoscaler(g, 50), nil
			})

		rosaScope := newAutoscalerTestScope(&rosacontrolplanev1.ClusterAutoscaler{
			ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{MaxNodesTotal: ptr.To[int32](50)},
		})

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.IsTrue(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeTrue())
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.ResourceLimits.MaxNodesTotal).To(HaveValue(Equal(int32(50))))
	})

	t.Run("managed: a 400 from OCM is reported in the condition and not retried", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 0), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), testAutoscalerClusterID, gomock.Any()).
			Return(nil, &rosa.OCMAPIError{Status: http.StatusBadRequest, Reason: "cluster size exceeds the limit", OperationID: "op-1"})

		rosaScope := newAutoscalerTestScope(&rosacontrolplanev1.ClusterAutoscaler{
			ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{MaxNodesTotal: ptr.To[int32](1000)},
		})

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		condition := v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)
		g.Expect(condition).ToNot(BeNil())
		g.Expect(condition.Status).To(BeEquivalentTo("False"))
		g.Expect(condition.Reason).To(Equal(rosacontrolplanev1.ClusterAutoscalerValidationFailedReason))
		g.Expect(condition.Severity).To(Equal(clusterv1beta1.ConditionSeverityError))
		g.Expect(condition.Message).To(ContainSubstring("cluster size exceeds the limit"))
		g.Expect(condition.Message).To(ContainSubstring("op-1"))
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.MaxPodGracePeriod).To(HaveValue(Equal(int32(600))))
		g.Expect(rosaScope.ControlPlane.Status.ClusterAutoscaler.ResourceLimits).To(BeNil())
	})

	t.Run("managed: a 404 from OCM is reported as not available and not retried", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).
			Return(nil, &rosa.OCMAPIError{Status: http.StatusNotFound, Reason: "Autoscaler for cluster ID 'cluster-123' is not found"})

		rosaScope := newAutoscalerTestScope(&rosacontrolplanev1.ClusterAutoscaler{})

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.GetReason(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(Equal(rosacontrolplanev1.ClusterAutoscalerNotAvailableReason))
	})

	t.Run("managed: a 5xx from OCM is returned to be retried", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), testAutoscalerClusterID).Return(newTestOCMAutoscaler(g, 0), nil)
		ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), testAutoscalerClusterID, gomock.Any()).
			Return(nil, &rosa.OCMAPIError{Status: http.StatusServiceUnavailable})

		rosaScope := newAutoscalerTestScope(&rosacontrolplanev1.ClusterAutoscaler{
			ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{MaxNodesTotal: ptr.To[int32](50)},
		})

		err := (&ROSAControlPlaneReconciler{}).reconcileClusterAutoscaler(context.TODO(), rosaScope, ocmMock, newTestCluster(g))
		g.Expect(err).To(HaveOccurred())
		g.Expect(v1beta1conditions.GetReason(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(Equal(rosacontrolplanev1.ReconciliationFailedReason))
	})
}

func TestMarkClusterAutoscalerWaitingForCluster(t *testing.T) {
	t.Run("sets the condition when the autoscaler is managed", func(t *testing.T) {
		g := NewWithT(t)
		rosaScope := newAutoscalerTestScope(&rosacontrolplanev1.ClusterAutoscaler{})

		markClusterAutoscalerWaitingForCluster(rosaScope, v1.ClusterStateInstalling)
		condition := v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)
		g.Expect(condition).ToNot(BeNil())
		g.Expect(condition.Reason).To(Equal(rosacontrolplanev1.ClusterAutoscalerWaitingForClusterReason))
		g.Expect(condition.Severity).To(Equal(clusterv1beta1.ConditionSeverityInfo))
		g.Expect(condition.Message).To(ContainSubstring("installing"))
	})

	t.Run("does nothing when the autoscaler is not managed", func(t *testing.T) {
		g := NewWithT(t)
		rosaScope := newAutoscalerTestScope(nil)

		markClusterAutoscalerWaitingForCluster(rosaScope, v1.ClusterStateInstalling)
		g.Expect(v1beta1conditions.Get(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeNil())
	})
}

// TestClusterAutoscalerCRDValidation checks the CEL and OpenAPI validation of spec.clusterAutoscaler
// against the generated CRD loaded in envtest.
func TestClusterAutoscalerCRDValidation(t *testing.T) {
	g := NewWithT(t)
	ns, err := testEnv.CreateNamespace(ctx, "test-autoscaler-validation")
	g.Expect(err).ToNot(HaveOccurred())

	newControlPlane := func(autoscaler *rosacontrolplanev1.ClusterAutoscaler) *rosacontrolplanev1.ROSAControlPlane {
		return &rosacontrolplanev1.ROSAControlPlane{
			ObjectMeta: metav1.ObjectMeta{Name: "rosa-autoscaler-validation", Namespace: ns.Name},
			Spec: rosacontrolplanev1.RosaControlPlaneSpec{
				RosaClusterName:   "rosa-autoscaler-validation",
				Subnets:           []string{"subnet-0ac99a6230b408813", "subnet-1ac99a6230b408811"},
				AvailabilityZones: []string{"az-1", "az-2"},
				Region:            "us-east-1",
				Version:           "4.19.10",
				ChannelGroup:      "stable",
				RolesRef: rosacontrolplanev1.AWSRolesRef{
					IngressARN:              "op-arn1",
					ImageRegistryARN:        "op-arn2",
					StorageARN:              "op-arn3",
					NetworkARN:              "op-arn4",
					KubeCloudControllerARN:  "op-arn5",
					NodePoolManagementARN:   "op-arn6",
					ControlPlaneOperatorARN: "op-arn7",
					KMSProviderARN:          "op-arn8",
				},
				OIDCID:            "oidcid1",
				InstallerRoleARN:  "arn:aws:iam::123456789012:role/installer",
				WorkerRoleARN:     "arn:aws:iam::123456789012:role/worker",
				SupportRoleARN:    "arn:aws:iam::123456789012:role/support",
				VersionGate:       "Acknowledge",
				ClusterAutoscaler: autoscaler,
			},
		}
	}
	minutes := func(m int) *metav1.Duration { return &metav1.Duration{Duration: time.Duration(m) * time.Minute} }
	maxNodesTotal := func(n int32) *rosacontrolplanev1.ClusterAutoscaler {
		return &rosacontrolplanev1.ClusterAutoscaler{
			ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{MaxNodesTotal: ptr.To(n)},
		}
	}

	tests := []struct {
		name       string
		autoscaler *rosacontrolplanev1.ClusterAutoscaler
		wantErr    string
	}{
		{name: "unset", autoscaler: nil},
		{name: "empty object", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{}},
		{name: "maxNodesTotal omitted (no limit)", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{}}},
		{name: "maxNodesTotal 2", autoscaler: maxNodesTotal(2)},
		{name: "maxNodesTotal 0", autoscaler: maxNodesTotal(0), wantErr: "should be greater than or equal to 2"},
		{name: "maxNodesTotal 1", autoscaler: maxNodesTotal(1), wantErr: "should be greater than or equal to 2"},
		{name: "maxNodesTotal negative", autoscaler: maxNodesTotal(-1), wantErr: "should be greater than or equal to 2"},
		{name: "maxPodGracePeriod 0", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxPodGracePeriod: ptr.To[int32](0)}},
		{name: "maxPodGracePeriod 600", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxPodGracePeriod: ptr.To[int32](600)}},
		{name: "maxPodGracePeriod 300", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxPodGracePeriod: ptr.To[int32](300)}, wantErr: "maxPodGracePeriod must be 0 or at least 600"},
		{name: "maxNodeProvisionTime 15m", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxNodeProvisionTime: minutes(15)}},
		{name: "maxNodeProvisionTime 60m", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxNodeProvisionTime: minutes(60)}},
		{name: "maxNodeProvisionTime 10m", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxNodeProvisionTime: minutes(10)}, wantErr: "maxNodeProvisionTime must be between 15m and 60m"},
		{name: "maxNodeProvisionTime 61m", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{MaxNodeProvisionTime: minutes(61)}, wantErr: "maxNodeProvisionTime must be between 15m and 60m"},
		{name: "podPriorityThreshold -10", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{PodPriorityThreshold: ptr.To[int32](-10)}},
		{name: "podPriorityThreshold max", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{PodPriorityThreshold: ptr.To[int32](1000000000)}},
		{name: "podPriorityThreshold above max", autoscaler: &rosacontrolplanev1.ClusterAutoscaler{PodPriorityThreshold: ptr.To[int32](1000000001)}, wantErr: "should be less than or equal to 1000000000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			err := testEnv.Create(ctx, newControlPlane(tt.autoscaler), client.DryRunAll)
			if tt.wantErr == "" {
				g.Expect(err).ToNot(HaveOccurred())
				return
			}
			g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
		})
	}
}

// TestReconcileManagedClusterAutoscaler runs a full Reconcile with spec.clusterAutoscaler set and checks what is
// stored on the ROSAControlPlane. The OCM mock in reconcileTestControlPlane expects every call of the ready branch,
// so these tests also prove that a cluster autoscaler failure doesn't stop the kubeconfig reconciliation.
func TestReconcileManagedClusterAutoscaler(t *testing.T) {
	managedSpec := &rosacontrolplanev1.ClusterAutoscaler{
		ResourceLimits: &rosacontrolplanev1.ClusterAutoscalerResourceLimits{MaxNodesTotal: ptr.To[int32](50)},
	}

	t.Run("PATCHes OCM and stores the condition and status", func(t *testing.T) {
		g := NewWithT(t)
		cp, err := reconcileTestControlPlane(t, controlPlaneReconcileOptions{
			clusterAutoscaler: managedSpec,
			clusterState:      v1.ClusterStateReady,
			autoscalerExpectations: func(ocmMock *mocks.MockOCMClient) {
				ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), "cluster-1").Return(newTestOCMAutoscaler(g, 0), nil)
				ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), "cluster-1", gomock.Any()).
					DoAndReturn(func(_ context.Context, _ string, patch *v1.ClusterAutoscaler) (*v1.ClusterAutoscaler, error) {
						g.Expect(rosa.ClusterAutoscalerPatchFields(patch)).To(Equal([]string{"resourceLimits.maxNodesTotal"}))
						return newTestOCMAutoscaler(g, 50), nil
					})
			},
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.IsTrue(cp, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeTrue())
		g.Expect(cp.Status.ClusterAutoscaler.ResourceLimits.MaxNodesTotal).To(HaveValue(Equal(int32(50))))
	})

	t.Run("a 400 is stored in the condition and doesn't fail the reconcile", func(t *testing.T) {
		g := NewWithT(t)
		cp, err := reconcileTestControlPlane(t, controlPlaneReconcileOptions{
			clusterAutoscaler: managedSpec,
			clusterState:      v1.ClusterStateReady,
			autoscalerExpectations: func(ocmMock *mocks.MockOCMClient) {
				ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), "cluster-1").Return(newTestOCMAutoscaler(g, 0), nil)
				ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), "cluster-1", gomock.Any()).
					Return(nil, &rosa.OCMAPIError{Status: http.StatusBadRequest, Reason: "cluster size exceeds the limit"})
			},
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.GetReason(cp, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(Equal(rosacontrolplanev1.ClusterAutoscalerValidationFailedReason))
		g.Expect(v1beta1conditions.GetMessage(cp, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(ContainSubstring("cluster size exceeds the limit"))
		g.Expect(cp.Status.Ready).To(BeTrue())
	})

	t.Run("a 503 is returned for a retry, after the kubeconfig is reconciled", func(t *testing.T) {
		g := NewWithT(t)
		cp, err := reconcileTestControlPlane(t, controlPlaneReconcileOptions{
			clusterAutoscaler: managedSpec,
			clusterState:      v1.ClusterStateReady,
			autoscalerExpectations: func(ocmMock *mocks.MockOCMClient) {
				ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), "cluster-1").Return(newTestOCMAutoscaler(g, 0), nil)
				ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), "cluster-1", gomock.Any()).
					Return(nil, &rosa.OCMAPIError{Status: http.StatusServiceUnavailable})
			},
		})
		g.Expect(err).To(MatchError(ContainSubstring("failed to reconcile cluster autoscaler")))
		g.Expect(v1beta1conditions.GetReason(cp, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(Equal(rosacontrolplanev1.ReconciliationFailedReason))
		g.Expect(cp.Status.Ready).To(BeTrue())
	})

	t.Run("removing it resets OCM to the defaults and clears the condition", func(t *testing.T) {
		g := NewWithT(t)
		cp, err := reconcileTestControlPlane(t, controlPlaneReconcileOptions{
			clusterState:             v1.ClusterStateReady,
			clusterAutoscalerManaged: true,
			autoscalerExpectations: func(ocmMock *mocks.MockOCMClient) {
				ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), "cluster-1").Return(newTestOCMAutoscaler(g, 50), nil)
				ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), "cluster-1", gomock.Any()).
					DoAndReturn(func(_ context.Context, _ string, patch *v1.ClusterAutoscaler) (*v1.ClusterAutoscaler, error) {
						g.Expect(rosa.ClusterAutoscalerPatchFields(patch)).To(Equal([]string{"resourceLimits.maxNodesTotal"}))
						g.Expect(patch.ResourceLimits().MaxNodesTotal()).To(Equal(0))
						return newTestOCMAutoscaler(g, 0), nil
					})
			},
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.Get(cp, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).To(BeNil())
		// Status keeps reporting OCM, now at the defaults: no node limit.
		g.Expect(cp.Status.ClusterAutoscaler).ToNot(BeNil())
		g.Expect(cp.Status.ClusterAutoscaler.ResourceLimits).To(BeNil())
		g.Expect(cp.Status.Ready).To(BeTrue())
	})

	t.Run("waits while the cluster is installing", func(t *testing.T) {
		g := NewWithT(t)
		cp, err := reconcileTestControlPlane(t, controlPlaneReconcileOptions{
			clusterAutoscaler: managedSpec,
			clusterState:      v1.ClusterStateInstalling,
			autoscalerExpectations: func(ocmMock *mocks.MockOCMClient) {
				ocmMock.EXPECT().GetClusterAutoscaler(gomock.Any(), gomock.Any()).Times(0)
				ocmMock.EXPECT().UpdateClusterAutoscaler(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			},
		})
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(v1beta1conditions.GetReason(cp, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)).
			To(Equal(rosacontrolplanev1.ClusterAutoscalerWaitingForClusterReason))
		g.Expect(cp.Status.ClusterAutoscaler).To(BeNil())
	})
}
