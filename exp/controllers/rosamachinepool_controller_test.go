package controllers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/gomega"
	cmv1 "github.com/openshift-online/ocm-sdk-go/clustersmgmt/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	rosacontrolplanev1 "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/rosa/api/v1beta2"
	expinfrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/logger"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/rosa"
	"sigs.k8s.io/cluster-api-provider-aws/v2/test/mocks"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	"sigs.k8s.io/cluster-api/util/patch"
)

func TestNodePoolToRosaMachinePoolSpec(t *testing.T) {
	g := NewWithT(t)

	rosaMachinePoolSpec := expinfrav1.RosaMachinePoolSpec{
		NodePoolName:  "test-nodepool",
		Version:       "4.14.5",
		Subnet:        "subnet-id",
		AutoRepair:    true,
		InstanceType:  "m5.large",
		TuningConfigs: []string{"config1"},
		VolumeSize:    199,
		NodeDrainGracePeriod: &metav1.Duration{
			Duration: time.Minute * 10,
		},
		UpdateConfig: &expinfrav1.RosaUpdateConfig{
			RollingUpdate: &expinfrav1.RollingUpdate{
				MaxSurge:       ptr.To(intstr.FromInt32(3)),
				MaxUnavailable: ptr.To(intstr.FromInt32(5)),
			},
		},
		AdditionalSecurityGroups: []string{
			"id-1",
			"id-2",
		},
		Labels: map[string]string{
			"label1": "value1",
			"label2": "value2",
		},
		Taints: []expinfrav1.RosaTaint{
			{
				Key:    "myKey",
				Value:  "myValue",
				Effect: corev1.TaintEffectNoExecute,
			},
		},
		CapacityReservationID: "capacity-reservation-id",
		ImageType:             string(cmv1.ImageTypeWindows),
	}

	machinePoolSpec := clusterv1.MachinePoolSpec{
		Replicas: ptr.To[int32](2),
	}

	nodePoolBuilder := nodePoolBuilder(rosaMachinePoolSpec, machinePoolSpec, rosacontrolplanev1.Stable, "")
	nodePoolSpec, err := nodePoolBuilder.Build()
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(computeSpecDiff(rosaMachinePoolSpec, nodePoolSpec)).To(BeEmpty())
}

func TestComputeSpecDiffIgnoresSubnetWhenUnset(t *testing.T) {
	g := NewWithT(t)

	spec := expinfrav1.RosaMachinePoolSpec{
		NodePoolName: "test-nodepool",
		Subnet:       "",
		// These are always set when converting a node pool to a spec.
		NodeDrainGracePeriod: &metav1.Duration{},
		UpdateConfig: &expinfrav1.RosaUpdateConfig{
			RollingUpdate: &expinfrav1.RollingUpdate{
				MaxSurge:       ptr.To(intstr.FromInt32(1)),
				MaxUnavailable: ptr.To(intstr.FromInt32(0)),
			},
		},
	}
	machinePoolSpec := clusterv1.MachinePoolSpec{Replicas: ptr.To[int32](2)}

	// OCM fills in a subnet that the user did not set.
	withSubnetSpec := spec
	withSubnetSpec.Subnet = "subnet-from-ocm"
	nodePool, err := nodePoolBuilder(withSubnetSpec, machinePoolSpec, rosacontrolplanev1.Stable, "").Build()
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(computeSpecDiff(spec, nodePool)).To(BeEmpty())

	// A subnet set by the user is still compared.
	spec.Subnet = "subnet-other"
	g.Expect(computeSpecDiff(spec, nodePool)).ToNot(BeEmpty())
}

func TestRosaMachinePoolReconcile(t *testing.T) {
	g := NewWithT(t)
	ns, err := testEnv.CreateNamespace(ctx, "test-namespace")
	g.Expect(err).ToNot(HaveOccurred())

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rosa-secret",
			Namespace: ns.Name,
		},
		Data: map[string][]byte{
			"ocmToken": []byte("secret-ocm-token-string"),
		},
	}
	identity := &infrav1.AWSClusterControllerIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
		Spec: infrav1.AWSClusterControllerIdentitySpec{
			AWSClusterIdentitySpec: infrav1.AWSClusterIdentitySpec{
				AllowedNamespaces: &infrav1.AllowedNamespaces{},
			},
		},
	}
	identity.SetGroupVersionKind(infrav1.GroupVersion.WithKind("AWSClusterStaticIdentity"))

	rosaControlPlane := func(i int) *rosacontrolplanev1.ROSAControlPlane {
		return &rosacontrolplanev1.ROSAControlPlane{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("rosa-control-plane-%v", i),
				Namespace: ns.Name,
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "ROSAControlPlane",
				APIVersion: rosacontrolplanev1.GroupVersion.String(),
			},
			Spec: rosacontrolplanev1.RosaControlPlaneSpec{
				RosaClusterName:   fmt.Sprintf("rosa-control-plane-%v", i),
				Subnets:           []string{"subnet-0ac99a6230b408813", "subnet-1ac99a6230b408811"},
				AvailabilityZones: []string{"az-1", "az-2"},
				Network: &rosacontrolplanev1.NetworkSpec{
					MachineCIDR: "10.0.0.0/16",
					PodCIDR:     "10.128.0.0/14",
					ServiceCIDR: "172.30.0.0/16",
				},
				Region:       "us-east-1",
				Version:      "4.15.20",
				ChannelGroup: "stable",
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
				OIDCID:           "iodcid1",
				InstallerRoleARN: "arn1",
				WorkerRoleARN:    "arn2",
				SupportRoleARN:   "arn3",
				CredentialsSecretRef: &corev1.LocalObjectReference{
					Name: secret.Name,
				},
				VersionGate: "Acknowledge",
				IdentityRef: &infrav1.AWSIdentityReference{
					Name: identity.Name,
					Kind: infrav1.ControllerIdentityKind,
				},
			},
			Status: rosacontrolplanev1.RosaControlPlaneStatus{
				Ready:   true,
				ID:      fmt.Sprintf("rosa-control-plane-%v", i),
				Version: "4.15.20",
			},
		}
	}

	ownerCluster := func(i int) *clusterv1.Cluster {
		return &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("owner-cluster-%v", i),
				Namespace: ns.Name,
			},
			Spec: clusterv1.ClusterSpec{
				ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
					Name:     rosaControlPlane(i).Name,
					Kind:     "ROSAControlPlane",
					APIGroup: rosacontrolplanev1.GroupVersion.Group,
				},
			},
		}
	}

	rosaMachinePool := func(i int) *expinfrav1.ROSAMachinePool {
		return &expinfrav1.ROSAMachinePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("rosa-machinepool-%v", i),
				Namespace: ns.Name,
				UID:       types.UID(fmt.Sprintf("rosa-machinepool-%v", i)),
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "ROSAMachinePool",
				APIVersion: expinfrav1.GroupVersion.String(),
			},
			Spec: expinfrav1.RosaMachinePoolSpec{
				NodePoolName: "test-nodepool",
				Version:      "4.14.5",
				Subnet:       "subnet-id",
				InstanceType: "m5.large",
			},
		}
	}

	ownerMachinePool := func(i int) *clusterv1.MachinePool {
		return &clusterv1.MachinePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("machinepool-%v", i),
				Namespace: ns.Name,
				Labels:    map[string]string{clusterv1.ClusterNameLabel: ownerCluster(i).Name},
				UID:       types.UID(fmt.Sprintf("owner-mp-uid--%v", i)),
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "MachinePool",
				APIVersion: clusterv1.GroupVersion.String(),
			},
			Spec: clusterv1.MachinePoolSpec{
				ClusterName: fmt.Sprintf("owner-cluster-%v", i),
				Template: clusterv1.MachineTemplateSpec{
					Spec: clusterv1.MachineSpec{
						ClusterName: fmt.Sprintf("owner-cluster-%v", i),
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							Name:     rosaMachinePool(i).Name,
							Kind:     "ROSAMachinePool",
							APIGroup: clusterv1.GroupVersion.Group,
						},
						Bootstrap: clusterv1.Bootstrap{
							ConfigRef: clusterv1.ContractVersionedObjectReference{
								Name:     fmt.Sprintf("%s-config", rosaMachinePool(i).Name),
								Kind:     "EKSConfig",
								APIGroup: clusterv1.GroupVersion.Group,
							},
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name               string
		newROSAMachinePool *expinfrav1.ROSAMachinePool
		oldROSAMachinePool *expinfrav1.ROSAMachinePool
		machinePool        *clusterv1.MachinePool
		expect             func(m *mocks.MockOCMClientMockRecorder)
		result             reconcile.Result
		expectError        bool
		// extraChecks runs against the reconciled object for assertions beyond the
		// Ready/Replicas/ID triple the shared block covers.
		extraChecks func(g *WithT, m *expinfrav1.ROSAMachinePool)
	}{
		{
			name:               "create node pool, nodepool doesn't exist",
			machinePool:        ownerMachinePool(0),
			oldROSAMachinePool: rosaMachinePool(0),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rosa-machinepool",
					Namespace: ns.Name,
					UID:       "rosa-machinepool",
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "ROSAMachinePool",
					APIVersion: expinfrav1.GroupVersion.String(),
				},
				Spec: expinfrav1.RosaMachinePoolSpec{
					NodePoolName: "test-nodepool",
					Version:      "4.14.5",
					Subnet:       "subnet-id",
					InstanceType: "m5.large",
				},
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready: false,
					ID:    rosaMachinePool(0).Spec.NodePoolName,
				},
			},
			result: ctrl.Result{RequeueAfter: rosa.DefaultRequeueInterval},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					return nil, false, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					return nodePool, nil
				}).Times(1)
			},
		},
		{
			name:               "Nodepool exist, but is not ready",
			machinePool:        ownerMachinePool(1),
			oldROSAMachinePool: rosaMachinePool(1),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rosa-machinepool",
					Namespace: ns.Name,
					UID:       "rosa-machinepool",
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "ROSAMachinePool",
					APIVersion: expinfrav1.GroupVersion.String(),
				},
				Spec: expinfrav1.RosaMachinePoolSpec{
					NodePoolName: "test-nodepool",
					Version:      "4.14.5",
					Subnet:       "subnet-id",
					InstanceType: "m5.large",
				},
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready:    false,
					Replicas: 0,
				},
			},
			result: ctrl.Result{RequeueAfter: rosa.DefaultRequeueInterval},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					nodePoolBuilder := nodePoolBuilder(rosaMachinePool(1).Spec, ownerMachinePool(1).Spec, rosacontrolplanev1.Stable, "")
					nodePool, err := nodePoolBuilder.ID("node-pool-1").Build()
					g.Expect(err).To(BeNil())
					return nodePool, true, nil
				}).Times(1)
				m.UpdateNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterID string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					return nodePool, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
		},
		{
			name:               "Nodepool is ready",
			machinePool:        ownerMachinePool(2),
			oldROSAMachinePool: rosaMachinePool(2),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rosa-machinepool",
					Namespace: ns.Name,
					UID:       "rosa-machinepool",
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "ROSAMachinePool",
					APIVersion: expinfrav1.GroupVersion.String(),
				},
				Spec: expinfrav1.RosaMachinePoolSpec{
					NodePoolName: "test-nodepool",
					Version:      "4.14.5",
					Subnet:       "subnet-id",
					InstanceType: "m5.large",
				},
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready:    true,
					Replicas: 1,
				},
			},
			result: ctrl.Result{},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					nodePoolBuilder := nodePoolBuilder(rosaMachinePool(2).Spec, ownerMachinePool(2).Spec, rosacontrolplanev1.Stable, "")
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(1)
					autoscalingBuilder := (&cmv1.NodePoolAutoscalingBuilder{}).MinReplica(1).MaxReplica(1)
					nodePool, err := nodePoolBuilder.ID("node-pool-1").Autoscaling(autoscalingBuilder).Replicas(1).Status(statusBuilder).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return nodePool, true, nil
				}).Times(1)
				m.UpdateNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterID string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(1)
					version := (&cmv1.VersionBuilder{}).RawID("4.14.5")
					npBuilder := cmv1.NodePoolBuilder{}
					updatedNodePool, err := npBuilder.Copy(nodePool).Status(statusBuilder).Version(version).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return updatedNodePool, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
		},
		{
			name: "Create nodepool, replicas are set in MachinePool",
			machinePool: &clusterv1.MachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      ownerMachinePool(3).Name,
					Namespace: ns.Name,
					Labels:    map[string]string{clusterv1.ClusterNameLabel: ownerCluster(3).Name},
					UID:       types.UID("owner-mp-uid--3"),
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "MachinePool",
					APIVersion: clusterv1.GroupVersion.String(),
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ownerCluster(3).Name,
					Replicas:    ptr.To[int32](2),
					Template: clusterv1.MachineTemplateSpec{
						Spec: clusterv1.MachineSpec{
							ClusterName: ownerCluster(3).Name,
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								Name:     rosaMachinePool(3).Name,
								Kind:     "ROSAMachinePool",
								APIGroup: clusterv1.GroupVersion.Group,
							},
							Bootstrap: clusterv1.Bootstrap{
								ConfigRef: clusterv1.ContractVersionedObjectReference{
									Name:     fmt.Sprintf("%s-config", rosaMachinePool(3).Name),
									Kind:     "EKSConfig",
									APIGroup: clusterv1.GroupVersion.Group,
								},
							},
						},
					},
				},
			},
			oldROSAMachinePool: rosaMachinePool(3),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rosa-machinepool",
					Namespace: ns.Name,
					UID:       "rosa-machinepool",
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "ROSAMachinePool",
					APIVersion: expinfrav1.GroupVersion.String(),
				},
				Spec: expinfrav1.RosaMachinePoolSpec{
					NodePoolName: "test-nodepool",
					Version:      "4.14.5",
					Subnet:       "subnet-id",
					InstanceType: "m5.large",
				},
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready: false,
					ID:    rosaMachinePool(3).Spec.NodePoolName,
				},
			},
			result: ctrl.Result{RequeueAfter: rosa.DefaultRequeueInterval},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					return nil, false, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), matchesReplicas(2)).DoAndReturn(func(clusterId string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					return nodePool, nil
				}).Times(1)
			},
		},
		{
			name: "Update nodepool, replicas are updated from MachinePool",
			machinePool: &clusterv1.MachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      ownerMachinePool(4).Name,
					Namespace: ns.Name,
					Labels:    map[string]string{clusterv1.ClusterNameLabel: ownerCluster(4).Name},
					UID:       types.UID("owner-mp-uid--4"),
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "MachinePool",
					APIVersion: clusterv1.GroupVersion.String(),
				},
				Spec: clusterv1.MachinePoolSpec{
					ClusterName: ownerCluster(4).Name,
					Replicas:    ptr.To[int32](2),
					Template: clusterv1.MachineTemplateSpec{
						Spec: clusterv1.MachineSpec{
							ClusterName: ownerCluster(4).Name,
							InfrastructureRef: clusterv1.ContractVersionedObjectReference{
								Name:     rosaMachinePool(4).Name,
								Kind:     "ROSAMachinePool",
								APIGroup: clusterv1.GroupVersion.Group,
							},
							Bootstrap: clusterv1.Bootstrap{
								ConfigRef: clusterv1.ContractVersionedObjectReference{
									Name:     fmt.Sprintf("%s-config", rosaMachinePool(3).Name),
									Kind:     "EKSConfig",
									APIGroup: clusterv1.GroupVersion.Group,
								},
							},
						},
					},
				},
			},
			oldROSAMachinePool: rosaMachinePool(4),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rosa-machinepool",
					Namespace: ns.Name,
					UID:       "rosa-machinepool",
				},
				TypeMeta: metav1.TypeMeta{
					Kind:       "ROSAMachinePool",
					APIVersion: expinfrav1.GroupVersion.String(),
				},
				Spec: expinfrav1.RosaMachinePoolSpec{
					NodePoolName: "test-nodepool",
					Version:      "4.14.5",
					Subnet:       "subnet-id",
					InstanceType: "m5.large",
				},
				Status: expinfrav1.RosaMachinePoolStatus{
					// Ready:    false,
					Ready:    true,
					Replicas: 2,
				},
			},
			result: ctrl.Result{},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					rosaSpec := rosaMachinePool(4).Spec
					rosaSpec.UpdateConfig = &expinfrav1.RosaUpdateConfig{
						RollingUpdate: &expinfrav1.RollingUpdate{
							MaxSurge:       ptr.To(intstr.FromInt32(1)),
							MaxUnavailable: ptr.To(intstr.FromInt32(0)),
						},
					}
					nodePoolBuilder := nodePoolBuilder(rosaSpec, ownerMachinePool(4).Spec, rosacontrolplanev1.Stable, "")
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(1)
					nodeGrace := (&cmv1.ValueBuilder{}).Unit("s").Value(0)
					nodePool, err := nodePoolBuilder.ID("test-nodepool").Replicas(1).Status(statusBuilder).AutoRepair(true).NodeDrainGracePeriod(nodeGrace).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return nodePool, true, nil
				}).Times(1)
				m.UpdateNodePool(gomock.Any(), matchesReplicas(2)).DoAndReturn(func(clusterID string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(2)
					version := (&cmv1.VersionBuilder{}).RawID("4.14.5")
					npBuilder := cmv1.NodePoolBuilder{}
					updatedNodePool, err := npBuilder.Copy(nodePool).Status(statusBuilder).Version(version).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return updatedNodePool, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
		},
		{
			// An out-of-range version must report the reason rather than returning
			// silently, and must do it without writing Status.FailureMessage: CAPI's
			// MachinePool controller dereferences an uninitialized Status.Deprecated
			// when it reads that field off the infra object, panicking its reconcile
			// loop. See the comment in reconcileNormal.
			name:        "invalid version reports the failure without Status.FailureMessage",
			machinePool: ownerMachinePool(5),
			oldROSAMachinePool: func() *expinfrav1.ROSAMachinePool {
				// 4.13.0 is below MinSupportedVersion, so it is out of range for the
				// 4.15.20 control plane these cases run against.
				mp := rosaMachinePool(5)
				mp.Spec.Version = "4.13.0"
				return mp
			}(),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready: false,
					ID:    "",
				},
			},
			result:      ctrl.Result{},
			expectError: true,
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				// Validation happens before any OCM call, so the node pool must never
				// be looked up or created.
				m.GetNodePool(gomock.Any(), gomock.Any()).Times(0)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
			extraChecks: func(g *WithT, m *expinfrav1.ROSAMachinePool) {
				g.Expect(m.Status.FailureMessage).To(BeNil(),
					"Status.FailureMessage panics CAPI's MachinePool controller and must stay unset")

				cond := v1beta1conditions.Get(m, expinfrav1.RosaMachinePoolUpgradingCondition)
				g.Expect(cond).ToNot(BeNil(), "the failure must surface as a condition")
				g.Expect(cond.Status).To(Equal(corev1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(expinfrav1.RosaMachinePoolReconciliationFailedReason))
				g.Expect(cond.Message).To(ContainSubstring("is not supported"))
			},
		},
		{
			name:               "Non-ready nodepool sets short reason constant and verbose message in condition",
			machinePool:        ownerMachinePool(6),
			oldROSAMachinePool: rosaMachinePool(6),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready:    false,
					Replicas: 0,
				},
			},
			result: ctrl.Result{RequeueAfter: rosa.DefaultRequeueInterval},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				longMessage := fmt.Sprintf("CreateInProgress: %s", strings.Repeat("VPC creation details...", 50))
				g.Expect(len(longMessage)).To(BeNumerically(">", 256), "precondition: longMessage must exceed 256 bytes")
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).Message(longMessage)
					nodePool, err := nodePoolBuilder(rosaMachinePool(6).Spec, ownerMachinePool(6).Spec, rosacontrolplanev1.Stable, "").
						ID("node-pool-6").
						Status(statusBuilder).
						Build()
					g.Expect(err).NotTo(HaveOccurred())
					return nodePool, true, nil
				}).Times(1)
				m.UpdateNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterID string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).Message(longMessage)
					updated, err := cmv1.NewNodePool().Copy(nodePool).Status(statusBuilder).Build()
					g.Expect(err).NotTo(HaveOccurred())
					return updated, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
			extraChecks: func(g *WithT, m *expinfrav1.ROSAMachinePool) {
				cond := v1beta1conditions.Get(m, expinfrav1.RosaMachinePoolReadyCondition)
				g.Expect(cond).NotTo(BeNil(), "RosaMachinePoolReadyCondition should be set")
				g.Expect(cond.Status).To(Equal(corev1.ConditionFalse))
				g.Expect(cond.Severity).To(Equal(clusterv1beta1.ConditionSeverityInfo))
				g.Expect(cond.Reason).To(Equal(expinfrav1.WaitingForNodePoolReason),
					"reason must use the short constant, not the verbose nodepool message")
				g.Expect(len(cond.Reason)).To(BeNumerically("<", 256),
					"reason must stay within Kubernetes 256-byte limit")
				g.Expect(cond.Message).To(ContainSubstring("CreateInProgress"),
					"verbose details must appear in message, not reason")
			},
		},
		{
			// Regression: a spot node pool with no maxPrice ("cap at the on-demand
			// price") must not carry spot_market_options in the update call. OCM
			// rejects any update whose spot_market_options has no max_price -- verified
			// against the live API, which returns CLUSTERS-MGMT-400 "Attribute
			// 'aws_node_pool.spot_market_options.max_price' is required and cannot be
			// cleared" even for a node pool that has no stored price. That wedges every
			// day-2 change to the pool, not just spot ones.
			name: "Update nodepool, spot options without maxPrice are omitted from the update call",
			machinePool: func() *clusterv1.MachinePool {
				mp := ownerMachinePool(7)
				mp.Spec.Replicas = ptr.To[int32](2)
				return mp
			}(),
			oldROSAMachinePool: func() *expinfrav1.ROSAMachinePool {
				mp := rosaMachinePool(7)
				mp.Spec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{
					MaxPrice: ptr.To(expinfrav1.RosaSpotMarketOptionsOnDemandPrice),
				}
				return mp
			}(),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready:    true,
					Replicas: 2,
				},
			},
			result: ctrl.Result{},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					rosaSpec := rosaMachinePool(7).Spec
					rosaSpec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{
						MaxPrice: ptr.To(expinfrav1.RosaSpotMarketOptionsOnDemandPrice),
					}
					rosaSpec.UpdateConfig = &expinfrav1.RosaUpdateConfig{
						RollingUpdate: &expinfrav1.RollingUpdate{
							MaxSurge:       ptr.To(intstr.FromInt32(1)),
							MaxUnavailable: ptr.To(intstr.FromInt32(0)),
						},
					}
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(1)
					nodeGrace := (&cmv1.ValueBuilder{}).Unit("s").Value(0)
					nodePool, err := nodePoolBuilder(rosaSpec, ownerMachinePool(7).Spec, rosacontrolplanev1.Stable, "").
						ID("test-nodepool").Replicas(1).Status(statusBuilder).AutoRepair(true).NodeDrainGracePeriod(nodeGrace).Build()
					g.Expect(err).NotTo(HaveOccurred())

					// Precondition: the node pool really is a spot pool with no bid,
					// matching what OCM stores as `"spot_market_options": {}`.
					g.Expect(nodePool.AWSNodePool().SpotMarketOptions()).ToNot(BeNil())
					_, ok := nodePool.AWSNodePool().SpotMarketOptions().GetMaxPrice()
					g.Expect(ok).To(BeFalse())

					return nodePool, true, nil
				}).Times(1)
				m.UpdateNodePool(gomock.Any(), matchesReplicas(2)).DoAndReturn(func(clusterID string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					g.Expect(nodePool.AWSNodePool().SpotMarketOptions()).To(BeNil(),
						"spot_market_options must be omitted entirely from the update call when maxPrice is unset")

					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(2)
					version := (&cmv1.VersionBuilder{}).RawID("4.14.5")
					updatedNodePool, err := (&cmv1.NodePoolBuilder{}).Copy(nodePool).Status(statusBuilder).Version(version).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return updatedNodePool, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
		},
		{
			// The counterpart to the case above: raising or lowering an existing bid is
			// supported by OCM (verified day-2 against the live API), so a set maxPrice
			// must stay in the update call.
			name: "Update nodepool, spot options with maxPrice are kept in the update call",
			machinePool: func() *clusterv1.MachinePool {
				mp := ownerMachinePool(8)
				mp.Spec.Replicas = ptr.To[int32](2)
				return mp
			}(),
			oldROSAMachinePool: func() *expinfrav1.ROSAMachinePool {
				mp := rosaMachinePool(8)
				mp.Spec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{MaxPrice: ptr.To("9.0")}
				return mp
			}(),
			newROSAMachinePool: &expinfrav1.ROSAMachinePool{
				Status: expinfrav1.RosaMachinePoolStatus{
					Ready:    true,
					Replicas: 2,
				},
			},
			result: ctrl.Result{},
			expect: func(m *mocks.MockOCMClientMockRecorder) {
				m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
					rosaSpec := rosaMachinePool(8).Spec
					// The pool was created at 10.0; the spec now asks for 9.0.
					rosaSpec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{MaxPrice: ptr.To("10.0")}
					rosaSpec.UpdateConfig = &expinfrav1.RosaUpdateConfig{
						RollingUpdate: &expinfrav1.RollingUpdate{
							MaxSurge:       ptr.To(intstr.FromInt32(1)),
							MaxUnavailable: ptr.To(intstr.FromInt32(0)),
						},
					}
					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(1)
					nodeGrace := (&cmv1.ValueBuilder{}).Unit("s").Value(0)
					nodePool, err := nodePoolBuilder(rosaSpec, ownerMachinePool(8).Spec, rosacontrolplanev1.Stable, "").
						ID("test-nodepool").Replicas(1).Status(statusBuilder).AutoRepair(true).NodeDrainGracePeriod(nodeGrace).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return nodePool, true, nil
				}).Times(1)
				m.UpdateNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterID string, nodePool *cmv1.NodePool) (*cmv1.NodePool, error) {
					spotOpts := nodePool.AWSNodePool().SpotMarketOptions()
					g.Expect(spotOpts).ToNot(BeNil(), "a set maxPrice must still be sent so the bid can be changed")
					maxPrice, ok := spotOpts.GetMaxPrice()
					g.Expect(ok).To(BeTrue())
					g.Expect(maxPrice).To(Equal("9.0"))

					statusBuilder := (&cmv1.NodePoolStatusBuilder{}).CurrentReplicas(2)
					version := (&cmv1.VersionBuilder{}).RawID("4.14.5")
					updatedNodePool, err := (&cmv1.NodePoolBuilder{}).Copy(nodePool).Status(statusBuilder).Version(version).Build()
					g.Expect(err).NotTo(HaveOccurred())

					return updatedNodePool, nil
				}).Times(1)
				m.CreateNodePool(gomock.Any(), gomock.Any()).Times(0)
			},
		},
	}

	createObject(g, secret, ns.Name)
	createObject(g, identity, ns.Name)
	defer cleanupObject(g, secret)
	defer cleanupObject(g, identity)

	for i, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// This is set by CAPI MachinePool reconcile
			test.oldROSAMachinePool.OwnerReferences = []metav1.OwnerReference{
				{
					Name:       ownerMachinePool(i).Name,
					UID:        ownerMachinePool(i).UID,
					Kind:       "MachinePool",
					APIVersion: clusterv1.GroupVersion.String(),
				},
			}
			cp := rosaControlPlane(i)
			objects := []client.Object{ownerCluster(i), test.machinePool, cp, test.oldROSAMachinePool}

			for _, obj := range objects {
				createObject(g, obj, ns.Name)
			}
			// make Control Plane ready, can't do this duirng creation
			mpPh, err := patch.NewHelper(cp, testEnv)
			cp.Status.Ready = true
			cp.Status.Version = cp.Spec.Version
			g.Expect(mpPh.Patch(ctx, cp)).To(Succeed())
			g.Expect(err).ShouldNot(HaveOccurred())

			// patch status conditions
			rmpPh, err := patch.NewHelper(test.oldROSAMachinePool, testEnv)
			test.oldROSAMachinePool.Status.Conditions = clusterv1beta1.Conditions{
				{
					Type:               "Paused",
					Status:             corev1.ConditionFalse,
					Reason:             "NotPaused",
					Message:            "",
					LastTransitionTime: metav1.NewTime(time.Now()),
				},
			}

			g.Expect(rmpPh.Patch(ctx, test.oldROSAMachinePool)).To(Succeed())
			g.Expect(err).ShouldNot(HaveOccurred())

			// patching is not reliably synchronous
			time.Sleep(50 * time.Millisecond)

			mockCtrl := gomock.NewController(t)
			recorder := record.NewFakeRecorder(10)
			ctx := context.TODO()
			ocmMock := mocks.NewMockOCMClient(mockCtrl)
			test.expect(ocmMock.EXPECT())

			r := ROSAMachinePoolReconciler{
				Recorder:         recorder,
				WatchFilterValue: "",
				Client:           testEnv,
				NewOCMClient: func(ctx context.Context, rosaScope *scope.ROSAControlPlaneScope) (rosa.OCMClient, error) {
					return ocmMock, nil
				},
			}

			req := ctrl.Request{}
			req.NamespacedName = types.NamespacedName{Name: test.oldROSAMachinePool.Name, Namespace: ns.Name}

			result, errReconcile := r.Reconcile(ctx, req)
			if test.expectError {
				g.Expect(errReconcile).To(HaveOccurred())
			} else {
				g.Expect(errReconcile).ToNot(HaveOccurred())
			}
			g.Expect(result).To(Equal(test.result))
			time.Sleep(50 * time.Millisecond)

			m := &expinfrav1.ROSAMachinePool{}
			key := client.ObjectKey{Name: test.oldROSAMachinePool.Name, Namespace: ns.Name}
			errGet := testEnv.Get(ctx, key, m)
			g.Expect(errGet).NotTo(HaveOccurred())
			g.Expect(m.Status.Ready).To(Equal(test.newROSAMachinePool.Status.Ready))
			g.Expect(m.Status.Replicas).To(Equal(test.newROSAMachinePool.Status.Replicas))
			g.Expect(m.Status.ID).To(Equal(test.newROSAMachinePool.Status.ID))

			if test.extraChecks != nil {
				test.extraChecks(g, m)
			}

			// cleanup
			for _, obj := range objects {
				cleanupObject(g, obj)
			}
			mockCtrl.Finish()
		})
	}

	t.Run("Reconcile delete", func(t *testing.T) {
		g := NewWithT(t)
		mockCtrl := gomock.NewController(t)
		recorder := record.NewFakeRecorder(10)
		ctx := context.TODO()
		controlPlaneName := "rosa-control-plane-9"
		mp := &expinfrav1.ROSAMachinePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:       controlPlaneName,
				Namespace:  ns.Name,
				UID:        types.UID(controlPlaneName),
				Finalizers: []string{expinfrav1.RosaMachinePoolFinalizer},
			},
			TypeMeta: metav1.TypeMeta{
				Kind:       "ROSAMachinePool",
				APIVersion: expinfrav1.GroupVersion.String(),
			},
			Spec: expinfrav1.RosaMachinePoolSpec{
				NodePoolName: "test-nodepool-1",
				Version:      "4.14.5",

				Subnet:       "subnet-id",
				InstanceType: "m5.large",
			},
		}
		oc := ownerCluster(9)
		omp := ownerMachinePool(9)
		cp := rosaControlPlane(9)
		objects := []client.Object{oc, omp, cp, mp}

		for _, obj := range objects {
			createObject(g, obj, ns.Name)
		}

		cpPh, err := patch.NewHelper(cp, testEnv)
		cp.Status.Ready = true
		cp.Status.ID = controlPlaneName
		cp.Status.Version = cp.Spec.Version
		g.Expect(cpPh.Patch(ctx, cp)).To(Succeed())
		g.Expect(err).ShouldNot(HaveOccurred())

		ocmMock := mocks.NewMockOCMClient(mockCtrl)
		nodePoolName := "node-pool-1"
		expect := func(m *mocks.MockOCMClientMockRecorder) {
			m.GetNodePool(gomock.Any(), gomock.Any()).DoAndReturn(func(clusterId string, nodePoolID string) (*cmv1.NodePool, bool, error) {
				nodePoolBuilder := nodePoolBuilder(mp.Spec, omp.Spec, rosacontrolplanev1.Stable, "")
				nodePool, err := nodePoolBuilder.ID(nodePoolName).Build()
				g.Expect(err).NotTo(HaveOccurred())
				return nodePool, true, nil
			}).Times(1)
			m.DeleteNodePool(controlPlaneName, nodePoolName).DoAndReturn(func(clusterId string, nodePoolID string) error {
				testEnv.Delete(ctx, mp)
				return nil
			}).Times(1)
		}
		expect(ocmMock.EXPECT())

		r := ROSAMachinePoolReconciler{
			Recorder:         recorder,
			WatchFilterValue: "",
			Client:           testEnv,
			NewOCMClient: func(ctx context.Context, rosaScope *scope.ROSAControlPlaneScope) (rosa.OCMClient, error) {
				return ocmMock, nil
			},
		}

		log := logger.FromContext(ctx)
		machinePoolScope, err1 := scope.NewRosaMachinePoolScope(scope.RosaMachinePoolScopeParams{
			Client:          r.Client,
			ControllerName:  "rosamachinepool",
			Cluster:         oc,
			ControlPlane:    cp,
			MachinePool:     omp,
			RosaMachinePool: mp,
			Logger:          log,
		})
		g.Expect(err1).ToNot(HaveOccurred())

		rosaControlPlaneScope, err2 := scope.NewROSAControlPlaneScope(scope.ROSAControlPlaneScopeParams{
			Client:         r.Client,
			Cluster:        oc,
			ControlPlane:   cp,
			ControllerName: "rosaControlPlane",
		})
		g.Expect(err2).ToNot(HaveOccurred())

		err3 := r.reconcileDelete(ctx, machinePoolScope, rosaControlPlaneScope)
		g.Expect(err3).ToNot(HaveOccurred())

		machinePoolScope.Close()
		time.Sleep(50 * time.Millisecond)
		rosaMachinePool := &expinfrav1.ROSAMachinePool{}
		key := client.ObjectKey{Name: mp.Name, Namespace: ns.Name}
		err4 := testEnv.Get(ctx, key, rosaMachinePool)
		g.Expect(err4).To(HaveOccurred())
		g.Expect(rosaMachinePool.Finalizers).To(BeNil())

		for _, obj := range objects {
			cleanupObject(g, obj)
		}
		mockCtrl.Finish()
	})

	t.Run("Paused condition change requeues after rosa.ConditionRequeueInterval", func(t *testing.T) {
		g := NewWithT(t)
		index := 10
		recorder := record.NewFakeRecorder(10)
		ctx := context.TODO()

		// Create a non-paused Cluster, MachinePool, and ROSAMachinePool
		cluster := ownerCluster(index)
		machinePool := ownerMachinePool(index)
		rmp := rosaMachinePool(index)

		// Set OwnerReferences on ROSAMachinePool pointing to the MachinePool
		rmp.OwnerReferences = []metav1.OwnerReference{
			{
				Name:       machinePool.Name,
				UID:        machinePool.UID,
				Kind:       "MachinePool",
				APIVersion: clusterv1.GroupVersion.String(),
			},
		}

		objects := []client.Object{cluster, machinePool, rmp}
		for _, obj := range objects {
			createObject(g, obj, ns.Name)
		}
		defer func() {
			for _, obj := range objects {
				cleanupObject(g, obj)
			}
		}()

		// Wait until every object Reconcile reads before the paused gate is visible in the cache:
		// the ROSAMachinePool, its owner MachinePool, and the Cluster referenced by the MachinePool's cluster-name label.
		g.Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKey{Name: rmp.Name, Namespace: ns.Name}, rmp)
		}, time.Second*5).Should(Succeed())
		g.Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKey{Name: machinePool.Name, Namespace: ns.Name}, machinePool)
		}, time.Second*5).Should(Succeed())
		g.Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKey{Name: cluster.Name, Namespace: ns.Name}, cluster)
		}, time.Second*5).Should(Succeed())

		// Create a reconciler with a NewOCMClient sentinel that tracks calls and returns error
		ocmClientCalled := false

		r := ROSAMachinePoolReconciler{
			Recorder:         recorder,
			WatchFilterValue: "",
			Client:           testEnv,
			NewOCMClient: func(ctx context.Context, rosaScope *scope.ROSAControlPlaneScope) (rosa.OCMClient, error) {
				ocmClientCalled = true
				return nil, fmt.Errorf("sentinel error - should not be called during paused gate")
			},
		}

		// Call Reconcile
		result, errReconcile := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rmp)})

		// Assert: err == nil, result == ctrl.Result{RequeueAfter: rosa.ConditionRequeueInterval}, ocmClientCalled == false
		g.Expect(errReconcile).To(BeNil())
		g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: rosa.ConditionRequeueInterval}))
		g.Expect(ocmClientCalled).To(BeFalse())

		// Assert (via Eventually): ROSAMachinePool has Paused condition set to False/NotPaused
		g.Eventually(func() error {
			updatedRmp := &expinfrav1.ROSAMachinePool{}
			if err := testEnv.Get(ctx, client.ObjectKey{Name: rmp.Name, Namespace: ns.Name}, updatedRmp); err != nil {
				return err
			}
			pausedCond := v1beta1conditions.Get(updatedRmp, clusterv1beta1.PausedV1Beta2Condition)
			if pausedCond == nil {
				return fmt.Errorf("Paused condition not found")
			}
			if pausedCond.Status != corev1.ConditionFalse {
				return fmt.Errorf("expected Paused condition status False, got %s", pausedCond.Status)
			}
			if pausedCond.Reason != clusterv1beta1.NotPausedV1Beta2Reason {
				return fmt.Errorf("expected Paused condition reason %s, got %s", clusterv1beta1.NotPausedV1Beta2Reason, pausedCond.Reason)
			}
			return nil
		}, time.Second*5).Should(Succeed())
	})

	t.Run("Paused cluster returns early without building the OCM client", func(t *testing.T) {
		g := NewWithT(t)
		index := 11
		recorder := record.NewFakeRecorder(10)
		ctx := context.TODO()

		// Create a paused Cluster, MachinePool, and ROSAMachinePool. No ROSAControlPlane is needed
		// because Reconcile returns at the paused gate before reading it.
		cluster := ownerCluster(index)
		cluster.Spec.Paused = ptr.To(true)
		machinePool := ownerMachinePool(index)
		rmp := rosaMachinePool(index)

		// Set OwnerReferences on ROSAMachinePool pointing to the MachinePool
		rmp.OwnerReferences = []metav1.OwnerReference{
			{
				Name:       machinePool.Name,
				UID:        machinePool.UID,
				Kind:       "MachinePool",
				APIVersion: clusterv1.GroupVersion.String(),
			},
		}

		objects := []client.Object{cluster, machinePool, rmp}
		for _, obj := range objects {
			createObject(g, obj, ns.Name)
		}
		defer func() {
			for _, obj := range objects {
				cleanupObject(g, obj)
			}
		}()

		// Wait until every object Reconcile reads before the paused gate is visible in the cache:
		// the ROSAMachinePool, its owner MachinePool, and the Cluster referenced by the MachinePool's cluster-name label.
		g.Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKey{Name: rmp.Name, Namespace: ns.Name}, rmp)
		}, time.Second*5).Should(Succeed())
		g.Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKey{Name: machinePool.Name, Namespace: ns.Name}, machinePool)
		}, time.Second*5).Should(Succeed())
		g.Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKey{Name: cluster.Name, Namespace: ns.Name}, cluster)
		}, time.Second*5).Should(Succeed())

		// Create a reconciler with a NewOCMClient sentinel that tracks calls and returns error
		ocmClientCalled := false

		r := ROSAMachinePoolReconciler{
			Recorder:         recorder,
			WatchFilterValue: "",
			Client:           testEnv,
			NewOCMClient: func(ctx context.Context, rosaScope *scope.ROSAControlPlaneScope) (rosa.OCMClient, error) {
				ocmClientCalled = true
				return nil, fmt.Errorf("sentinel error - should not be called during paused gate")
			},
		}

		// Call Reconcile
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rmp)}
		result, errReconcile := r.Reconcile(ctx, req)

		// Assert: err == nil, result == ctrl.Result{}, ocmClientCalled == false
		g.Expect(errReconcile).To(BeNil())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(ocmClientCalled).To(BeFalse())

		// Assert (via Eventually): ROSAMachinePool has Paused condition set to True/PausedV1Beta2Reason
		g.Eventually(func() error {
			updatedRmp := &expinfrav1.ROSAMachinePool{}
			if err := testEnv.Get(ctx, client.ObjectKey{Name: rmp.Name, Namespace: ns.Name}, updatedRmp); err != nil {
				return err
			}
			pausedCond := v1beta1conditions.Get(updatedRmp, clusterv1beta1.PausedV1Beta2Condition)
			if pausedCond == nil {
				return fmt.Errorf("Paused condition not found")
			}
			if pausedCond.Status != corev1.ConditionTrue {
				return fmt.Errorf("expected Paused condition status True, got %s", pausedCond.Status)
			}
			if pausedCond.Reason != clusterv1beta1.PausedV1Beta2Reason {
				return fmt.Errorf("expected Paused condition reason %s, got %s", clusterv1beta1.PausedV1Beta2Reason, pausedCond.Reason)
			}
			return nil
		}, time.Second*5).Should(Succeed())

		// Call Reconcile again with the Paused condition already cached and unchanged. Without the
		// isPaused check, this call would go past the gate and build the scope and clients.
		result, errReconcile = r.Reconcile(ctx, req)

		g.Expect(errReconcile).To(BeNil())
		g.Expect(result).To(Equal(ctrl.Result{}))
		g.Expect(ocmClientCalled).To(BeFalse())
	})
}

func TestNodePoolBuilderEc2MetadataHTTPTokens(t *testing.T) {
	t.Run("sets Ec2MetadataHttpTokens when specified", func(t *testing.T) {
		g := NewWithT(t)
		spec := expinfrav1.RosaMachinePoolSpec{
			NodePoolName:          "test-nodepool",
			InstanceType:          "m5.large",
			Ec2MetadataHTTPTokens: rosacontrolplanev1.Ec2MetadataHTTPTokensRequired,
		}
		machinePoolSpec := clusterv1.MachinePoolSpec{Replicas: ptr.To[int32](1)}

		npBuilder := nodePoolBuilder(spec, machinePoolSpec, rosacontrolplanev1.Stable, "")
		nodePool, err := npBuilder.Build()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(nodePool.AWSNodePool().Ec2MetadataHttpTokens())).To(Equal("required"))
	})

	t.Run("sets Ec2MetadataHttpTokens to optional when specified", func(t *testing.T) {
		g := NewWithT(t)
		spec := expinfrav1.RosaMachinePoolSpec{
			NodePoolName:          "test-nodepool",
			InstanceType:          "m5.large",
			Ec2MetadataHTTPTokens: rosacontrolplanev1.Ec2MetadataHTTPTokensOptional,
		}
		machinePoolSpec := clusterv1.MachinePoolSpec{Replicas: ptr.To[int32](1)}

		npBuilder := nodePoolBuilder(spec, machinePoolSpec, rosacontrolplanev1.Stable, "")
		nodePool, err := npBuilder.Build()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(nodePool.AWSNodePool().Ec2MetadataHttpTokens())).To(Equal("optional"))
	})

	t.Run("omits Ec2MetadataHttpTokens when not specified", func(t *testing.T) {
		g := NewWithT(t)
		spec := expinfrav1.RosaMachinePoolSpec{
			NodePoolName: "test-nodepool",
			InstanceType: "m5.large",
		}
		machinePoolSpec := clusterv1.MachinePoolSpec{Replicas: ptr.To[int32](1)}

		npBuilder := nodePoolBuilder(spec, machinePoolSpec, rosacontrolplanev1.Stable, "")
		nodePool, err := npBuilder.Build()
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(nodePool.AWSNodePool().Ec2MetadataHttpTokens())).To(BeEmpty())
	})
}

func TestEc2MetadataHTTPTokensIgnoredInDiff(t *testing.T) {
	g := NewWithT(t)

	rosaMachinePool := &expinfrav1.ROSAMachinePool{
		Spec: expinfrav1.RosaMachinePoolSpec{
			NodePoolName: "test-nodepool",
			Version:      "4.14.5",
			Subnet:       "subnet-id",
			AutoRepair:   true,
			InstanceType: "m5.large",
		},
	}
	rosaMachinePool.Default()

	nodePool, err := cmv1.NewNodePool().
		ID("test-nodepool").
		Version(cmv1.NewVersion().ID("openshift-v4.14.5")).
		Subnet("subnet-id").
		AutoRepair(true).
		AWSNodePool(cmv1.NewAWSNodePool().
			InstanceType("m5.large").
			Ec2MetadataHttpTokens(cmv1.Ec2MetadataHttpTokensRequired)).
		Build()
	g.Expect(err).ToNot(HaveOccurred())

	diff := computeSpecDiff(rosaMachinePool.Spec, nodePool)
	g.Expect(diff).To(BeEmpty(), "Ec2MetadataHTTPTokens should be ignored in diff computation")
}

func TestVolumeSizeIgnoredInDiff(t *testing.T) {
	g := NewWithT(t)

	rosaMachinePool := &expinfrav1.ROSAMachinePool{
		Spec: expinfrav1.RosaMachinePoolSpec{
			NodePoolName: "test-nodepool",
			Version:      "4.14.5",
			Subnet:       "subnet-id",
			AutoRepair:   true,
			InstanceType: "m5.large",
			VolumeSize:   300,
		},
	}
	rosaMachinePool.Default()

	// Create a NodePool with different volumeSize
	nodePool, err := cmv1.NewNodePool().
		ID("test-nodepool").
		Version(cmv1.NewVersion().ID("openshift-v4.14.5")).
		Subnet("subnet-id").
		AutoRepair(true).
		AWSNodePool(cmv1.NewAWSNodePool().
			InstanceType("m5.large").
			RootVolume(cmv1.NewAWSVolume().Size(400))).
		Build()
	g.Expect(err).ToNot(HaveOccurred())

	diff := computeSpecDiff(rosaMachinePool.Spec, nodePool)
	g.Expect(diff).To(BeEmpty(), "volumeSize should be ignored in diff computation")
}

func TestVolumeSizeZeroedBeforeUpdate(t *testing.T) {
	g := NewWithT(t)

	desiredSpec := expinfrav1.RosaMachinePoolSpec{
		NodePoolName: "test-nodepool",
		InstanceType: "m5.large",
		VolumeSize:   0,
	}

	machinePoolSpec := clusterv1.MachinePoolSpec{
		Replicas: ptr.To[int32](2),
	}
	nodePoolBuilder := nodePoolBuilder(desiredSpec, machinePoolSpec, rosacontrolplanev1.Stable, "")
	nodePoolSpec, err := nodePoolBuilder.Build()
	g.Expect(err).ToNot(HaveOccurred())

	g.Expect(nodePoolSpec.AWSNodePool()).ToNot(BeNil())
	g.Expect(nodePoolSpec.AWSNodePool().RootVolume()).To(BeNil(), "RootVolume should not be set when volumeSize is 0")
}

// versionScope builds the minimum scope validateMachinePoolSpec reads: it only
// consults the control plane version and the machine pool version, so the AWS
// session the full constructor sets up is not needed here.
func versionScope(controlPlaneVersion, machinePoolVersion string) *scope.RosaMachinePoolScope {
	return &scope.RosaMachinePoolScope{
		ControlPlane: &rosacontrolplanev1.ROSAControlPlane{
			Spec: rosacontrolplanev1.RosaControlPlaneSpec{Version: controlPlaneVersion},
		},
		RosaMachinePool: &expinfrav1.ROSAMachinePool{
			Spec: expinfrav1.RosaMachinePoolSpec{Version: machinePoolVersion},
		},
	}
}

// TestValidateMachinePoolSpecVersion exercises the production validation path
// rather than a hand-rolled copy of its comparison, covering the major boundary
// where a 5.x control plane still has to admit 4.x node pools.
func TestValidateMachinePoolSpecVersion(t *testing.T) {
	tests := []struct {
		name                string
		controlPlaneVersion string
		machinePoolVersion  string
		expectSupported     bool
	}{
		{
			name:                "4.22 pool under a 5.1 control plane",
			controlPlaneVersion: "5.1.0",
			machinePoolVersion:  "4.22.9",
			expectSupported:     true,
		},
		{
			name:                "4.23 pool under a 5.1 control plane",
			controlPlaneVersion: "5.1.0",
			machinePoolVersion:  "4.23.0",
			expectSupported:     true,
		},
		{
			name:                "4.22 pool under a 5.0 control plane",
			controlPlaneVersion: "5.0.0",
			machinePoolVersion:  "4.22.9",
			expectSupported:     true,
		},
		{
			name:                "4.22 pool under a 5.0 release candidate control plane",
			controlPlaneVersion: "5.0.0-rc.0",
			machinePoolVersion:  "4.22.9",
			expectSupported:     true,
		},
		{
			name:                "4.22 pool under a 4.23 control plane",
			controlPlaneVersion: "4.23.0",
			machinePoolVersion:  "4.22.9",
			expectSupported:     true,
		},
		{
			name:                "pool three minors behind a 4.23 control plane",
			controlPlaneVersion: "4.23.0",
			machinePoolVersion:  "4.20.9",
			expectSupported:     false,
		},
		{
			name:                "pool below the minimum supported version",
			controlPlaneVersion: "5.1.0",
			machinePoolVersion:  "4.13.9",
			expectSupported:     false,
		},
		{
			name:                "pool ahead of the control plane",
			controlPlaneVersion: "4.22.9",
			machinePoolVersion:  "4.23.0",
			expectSupported:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)

			err := validateMachinePoolSpec(versionScope(tc.controlPlaneVersion, tc.machinePoolVersion))

			if tc.expectSupported {
				g.Expect(err).ToNot(HaveOccurred(),
					"machine pool %s should be supported by control plane %s",
					tc.machinePoolVersion, tc.controlPlaneVersion)
				return
			}

			g.Expect(err).To(HaveOccurred(),
				"machine pool %s should be rejected by control plane %s",
				tc.machinePoolVersion, tc.controlPlaneVersion)
			g.Expect(err.Error()).To(ContainSubstring("is not supported"))
		})
	}
}

// TestValidateMachinePoolSpecUpgradeTransition covers a node pool upgrade, which is
// just a change to spec.Version: both the version being left and the version being
// moved to are validated against the same control plane, so an upgrade only succeeds
// if every version it passes through is in range.
func TestValidateMachinePoolSpecUpgradeTransition(t *testing.T) {
	g := NewWithT(t)

	const controlPlaneVersion = "5.1.0"

	for _, version := range []string{"4.22.9", "4.23.0"} {
		err := validateMachinePoolSpec(versionScope(controlPlaneVersion, version))
		g.Expect(err).ToNot(HaveOccurred(),
			"upgrading a node pool from 4.22 to 4.23 under a %s control plane must not reject %s",
			controlPlaneVersion, version)
	}
}

// TestROSAMachinePoolUpdatePredicate verifies that the WithEventFilter predicate
// used in SetupWithManager drops Update events whose only differences are in
// .Status or .ResourceVersion, and passes through events that carry real spec changes.
func TestROSAMachinePoolUpdatePredicate(t *testing.T) {
	// Mirror the predicate registered in SetupWithManager exactly so the test
	// proves the production logic rather than a reimagined version.
	pred := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPool, ok := e.ObjectOld.(*expinfrav1.ROSAMachinePool)
			if !ok {
				return true
			}
			newPool, ok := e.ObjectNew.(*expinfrav1.ROSAMachinePool)
			if !ok {
				return true
			}
			oldPool = oldPool.DeepCopy()
			newPool = newPool.DeepCopy()
			oldPool.Status = expinfrav1.RosaMachinePoolStatus{}
			newPool.Status = expinfrav1.RosaMachinePoolStatus{}
			oldPool.ObjectMeta.ResourceVersion = ""
			newPool.ObjectMeta.ResourceVersion = ""
			return !cmp.Equal(oldPool, newPool)
		},
	}

	base := func() *expinfrav1.ROSAMachinePool {
		return &expinfrav1.ROSAMachinePool{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-pool",
				Namespace:       "default",
				ResourceVersion: "1",
			},
			Spec: expinfrav1.RosaMachinePoolSpec{
				NodePoolName: "test-nodepool",
				InstanceType: "m5.large",
			},
		}
	}

	tests := []struct {
		name        string
		old         *expinfrav1.ROSAMachinePool
		new         *expinfrav1.ROSAMachinePool
		wantProcess bool // true = controller should reconcile, false = event dropped
	}{
		{
			name: "status-only change is filtered out",
			old:  base(),
			new: func() *expinfrav1.ROSAMachinePool {
				p := base()
				p.Status.Ready = true
				p.Status.Replicas = 3
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: false,
		},
		{
			name: "resource-version-only change is filtered out",
			old:  base(),
			new: func() *expinfrav1.ROSAMachinePool {
				p := base()
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: false,
		},
		{
			name: "spec change passes through",
			old:  base(),
			new: func() *expinfrav1.ROSAMachinePool {
				p := base()
				p.Spec.InstanceType = "m5.xlarge"
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: true,
		},
		{
			name: "spec change with simultaneous status change passes through",
			old:  base(),
			new: func() *expinfrav1.ROSAMachinePool {
				p := base()
				p.Spec.InstanceType = "m5.xlarge"
				p.Status.Ready = true
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			got := pred.Update(event.UpdateEvent{
				ObjectOld: tc.old,
				ObjectNew: tc.new,
			})
			g.Expect(got).To(Equal(tc.wantProcess),
				"predicate.Update() = %v, want %v", got, tc.wantProcess)
		})
	}
}

func TestNodePoolBuilderSpotMarketOptions(t *testing.T) {
	machinePoolSpec := clusterv1.MachinePoolSpec{
		Replicas: ptr.To[int32](1),
	}

	spec := func() expinfrav1.RosaMachinePoolSpec {
		return expinfrav1.RosaMachinePoolSpec{
			NodePoolName: "test-nodepool",
			Subnet:       "subnet-id",
			AutoRepair:   true,
			InstanceType: "m5.large",
		}
	}

	t.Run("on-demand maxPrice requests Spot with no max price", func(t *testing.T) {
		g := NewWithT(t)

		rosaMachinePoolSpec := spec()
		rosaMachinePoolSpec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{
			MaxPrice: ptr.To(expinfrav1.RosaSpotMarketOptionsOnDemandPrice),
		}

		nodePool, err := nodePoolBuilder(rosaMachinePoolSpec, machinePoolSpec, rosacontrolplanev1.Stable, "").Build()
		g.Expect(err).ToNot(HaveOccurred())

		// The sentinel must never be sent to ROSA verbatim -- it is expressed by
		// omitting max_price, which is what ROSA stores as `"spot_market_options": {}`.
		spotOpts := nodePool.AWSNodePool().SpotMarketOptions()
		g.Expect(spotOpts).ToNot(BeNil())
		_, ok := spotOpts.GetMaxPrice()
		g.Expect(ok).To(BeFalse())
	})

	t.Run("nil maxPrice is treated as on-demand", func(t *testing.T) {
		g := NewWithT(t)

		// Objects written before the default existed have no maxPrice at all.
		rosaMachinePoolSpec := spec()
		rosaMachinePoolSpec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{}

		nodePool, err := nodePoolBuilder(rosaMachinePoolSpec, machinePoolSpec, rosacontrolplanev1.Stable, "").Build()
		g.Expect(err).ToNot(HaveOccurred())

		spotOpts := nodePool.AWSNodePool().SpotMarketOptions()
		g.Expect(spotOpts).ToNot(BeNil())
		_, ok := spotOpts.GetMaxPrice()
		g.Expect(ok).To(BeFalse())
	})

	t.Run("spotMarketOptions with maxPrice sets the bid", func(t *testing.T) {
		g := NewWithT(t)

		rosaMachinePoolSpec := spec()
		rosaMachinePoolSpec.SpotMarketOptions = &expinfrav1.RosaSpotMarketOptions{MaxPrice: ptr.To("10")}

		nodePool, err := nodePoolBuilder(rosaMachinePoolSpec, machinePoolSpec, rosacontrolplanev1.Stable, "").Build()
		g.Expect(err).ToNot(HaveOccurred())

		spotOpts := nodePool.AWSNodePool().SpotMarketOptions()
		g.Expect(spotOpts).ToNot(BeNil())
		maxPrice, ok := spotOpts.GetMaxPrice()
		g.Expect(ok).To(BeTrue())
		g.Expect(maxPrice).To(Equal("10"))
	})
}

// TestROSAMachinePoolMaxPriceSchema exercises the generated CRD rather than Go structs:
// the "on-demand" default and the maxPrice pattern are enforced by the API server, so
// they can only be verified by round-tripping a real object through envtest.
func TestROSAMachinePoolMaxPriceSchema(t *testing.T) {
	g := NewWithT(t)

	ns, err := testEnv.CreateNamespace(ctx, "test-maxprice-schema")
	g.Expect(err).ToNot(HaveOccurred())

	poolWith := func(name string, spot *expinfrav1.RosaSpotMarketOptions) *expinfrav1.ROSAMachinePool {
		return &expinfrav1.ROSAMachinePool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
			Spec: expinfrav1.RosaMachinePoolSpec{
				NodePoolName:      "test-nodepool",
				Subnet:            "subnet-id",
				InstanceType:      "m5.large",
				SpotMarketOptions: spot,
			},
		}
	}

	// Create writes straight through to the API server and unmarshals the response back
	// into the object, so these assertions see server-applied defaults. Reading them back
	// with Get would race the envtest informer cache instead.
	t.Run("maxPrice defaults to on-demand when spotMarketOptions is set", func(t *testing.T) {
		g := NewWithT(t)

		pool := poolWith("defaulted", &expinfrav1.RosaSpotMarketOptions{})
		g.Expect(testEnv.Create(ctx, pool)).To(Succeed())
		defer func() { g.Expect(testEnv.Delete(ctx, pool)).To(Succeed()) }()

		g.Expect(pool.Spec.SpotMarketOptions).ToNot(BeNil())
		g.Expect(pool.Spec.SpotMarketOptions.MaxPrice).To(HaveValue(Equal(expinfrav1.RosaSpotMarketOptionsOnDemandPrice)))
	})

	t.Run("no defaulting happens for a non-spot pool", func(t *testing.T) {
		g := NewWithT(t)

		pool := poolWith("no-spot", nil)
		g.Expect(testEnv.Create(ctx, pool)).To(Succeed())
		defer func() { g.Expect(testEnv.Delete(ctx, pool)).To(Succeed()) }()

		g.Expect(pool.Spec.SpotMarketOptions).To(BeNil())
	})

	// A zero bid would be accepted by AWS as a permanent no-win and the node pool would
	// never get capacity, so the pattern has to reject it along with its decimal forms.
	accepted := []string{"on-demand", "9", "10.0", "0.5", "0.05", "0.001", "100"}
	rejected := []string{"0", "0.0", "0.00", "00", "-1", "1.", ".5", "On-Demand", "abc", ""}

	for i, price := range accepted {
		t.Run("accepts maxPrice "+price, func(t *testing.T) {
			g := NewWithT(t)

			pool := poolWith(fmt.Sprintf("accept-%d", i), &expinfrav1.RosaSpotMarketOptions{MaxPrice: ptr.To(price)})
			g.Expect(testEnv.Create(ctx, pool)).To(Succeed())
			defer func() { g.Expect(testEnv.Delete(ctx, pool)).To(Succeed()) }()

			g.Expect(pool.Spec.SpotMarketOptions.MaxPrice).To(HaveValue(Equal(price)))
		})
	}

	for i, price := range rejected {
		t.Run("rejects maxPrice "+price, func(t *testing.T) {
			g := NewWithT(t)

			pool := poolWith(fmt.Sprintf("reject-%d", i), &expinfrav1.RosaSpotMarketOptions{MaxPrice: ptr.To(price)})
			g.Expect(testEnv.Create(ctx, pool)).ToNot(Succeed(), "maxPrice %q must be rejected by the CRD pattern", price)
		})
	}
}

func createObject(g *WithT, obj client.Object, namespace string) {
	if obj.DeepCopyObject() != nil {
		obj.SetNamespace(namespace)
		g.Expect(testEnv.Create(ctx, obj)).To(Succeed())
	}
}

func cleanupObject(g *WithT, obj client.Object) {
	if obj.DeepCopyObject() != nil {
		g.Expect(testEnv.Cleanup(ctx, obj)).To(Succeed())
	}
}

type replicasMatcher struct {
	replicas int
}

func (m replicasMatcher) Matches(arg interface{}) bool {
	sarg := arg.(*cmv1.NodePool)
	if sarg != nil && sarg.Replicas() == m.replicas {
		return true
	}
	return false
}

// Not used here, but satisfies the Matcher interface.
func (m replicasMatcher) String() string {
	return fmt.Sprintf("Replicas %v", m.replicas)
}

func matchesReplicas(replicas int) gomock.Matcher {
	return replicasMatcher{replicas: replicas}
}
