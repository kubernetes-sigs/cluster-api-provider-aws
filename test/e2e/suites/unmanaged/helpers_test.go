//go:build e2e
// +build e2e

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

package unmanaged

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/efs"
	efstypes "github.com/aws/aws-sdk-go-v2/service/efs/types"
	"github.com/blang/semver"
	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachinerytypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/awserrors"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/utils"
	"sigs.k8s.io/cluster-api-provider-aws/v2/test/e2e/shared"
	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta1"
	controlplanev1 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

// GetClusterByName returns a Cluster object given his name.
func GetAWSClusterByName(ctx context.Context, clusterProxy framework.ClusterProxy, namespace, name string) (*infrav1.AWSCluster, error) {
	cluster := &clusterv1.Cluster{}
	key := crclient.ObjectKey{
		Namespace: namespace,
		Name:      name,
	}
	if err := clusterProxy.GetClient().Get(ctx, key, cluster); err != nil {
		return nil, err
	}

	awsCluster := &infrav1.AWSCluster{}
	awsClusterKey := crclient.ObjectKey{
		Namespace: namespace,
		Name:      cluster.Spec.InfrastructureRef.Name,
	}
	err := clusterProxy.GetClient().Get(ctx, awsClusterKey, awsCluster)
	return awsCluster, err
}

func createCluster(ctx context.Context, configCluster clusterctl.ConfigClusterInput, result *clusterctl.ApplyClusterTemplateAndWaitResult) (*clusterv1.Cluster, []*clusterv1.MachineDeployment, *controlplanev1.KubeadmControlPlane) {
	clusterctl.ApplyClusterTemplateAndWait(ctx, clusterctl.ApplyClusterTemplateAndWaitInput{
		ClusterProxy:                 e2eCtx.Environment.BootstrapClusterProxy,
		ConfigCluster:                configCluster,
		WaitForClusterIntervals:      e2eCtx.E2EConfig.GetIntervals("", "wait-cluster"),
		WaitForControlPlaneIntervals: e2eCtx.E2EConfig.GetIntervals("", "wait-control-plane"),
		WaitForMachineDeployments:    e2eCtx.E2EConfig.GetIntervals("", "wait-worker-nodes"),
	}, result)

	return result.Cluster, result.MachineDeployments, result.ControlPlane
}

func defaultConfigCluster(clusterName, namespace string) clusterctl.ConfigClusterInput {
	return clusterctl.ConfigClusterInput{
		LogFolder:                filepath.Join(e2eCtx.Settings.ArtifactFolder, "clusters", e2eCtx.Environment.BootstrapClusterProxy.GetName()),
		ClusterctlConfigPath:     e2eCtx.Environment.ClusterctlConfigPath,
		KubeconfigPath:           e2eCtx.Environment.BootstrapClusterProxy.GetKubeconfigPath(),
		InfrastructureProvider:   clusterctl.DefaultInfrastructureProvider,
		Flavor:                   clusterctl.DefaultFlavor,
		Namespace:                namespace,
		ClusterName:              clusterName,
		KubernetesVersion:        e2eCtx.E2EConfig.MustGetVariable(shared.KubernetesVersion),
		ControlPlaneMachineCount: ptr.To[int64](1),
		WorkerMachineCount:       ptr.To[int64](0),
	}
}

func deleteCluster(ctx context.Context, cluster *clusterv1.Cluster) {
	framework.DeleteCluster(ctx, framework.DeleteClusterInput{
		Deleter: e2eCtx.Environment.BootstrapClusterProxy.GetClient(),
		Cluster: cluster,
	})

	framework.WaitForClusterDeleted(ctx, framework.WaitForClusterDeletedInput{
		ClusterProxy:         e2eCtx.Environment.BootstrapClusterProxy,
		Cluster:              cluster,
		ClusterctlConfigPath: e2eCtx.Environment.ClusterctlConfigPath,
		ArtifactFolder:       e2eCtx.Settings.ArtifactFolder,
	}, e2eCtx.E2EConfig.GetIntervals("", "wait-delete-cluster")...)
}

func deleteMachine(namespace *corev1.Namespace, md *clusterv1.MachineDeployment) {
	machineList := &clusterv1.MachineList{}
	selector, err := metav1.LabelSelectorAsMap(&md.Spec.Selector)
	Expect(err).NotTo(HaveOccurred())

	bootstrapClient := e2eCtx.Environment.BootstrapClusterProxy.GetClient()
	err = bootstrapClient.List(context.TODO(), machineList, crclient.InNamespace(namespace.Name), crclient.MatchingLabels(selector))
	Expect(err).NotTo(HaveOccurred())

	Expect(len(machineList.Items)).ToNot(Equal(0))
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace.Name,
			Name:      machineList.Items[0].Name,
		},
	}
	Expect(bootstrapClient.Delete(context.TODO(), machine)).To(Succeed())
}

func getEvents(namespace string) *corev1.EventList {
	eventsList := &corev1.EventList{}
	if err := e2eCtx.Environment.BootstrapClusterProxy.GetClient().List(context.TODO(), eventsList, crclient.InNamespace(namespace), crclient.MatchingLabels{}); err != nil {
		fmt.Fprintf(ginkgo.GinkgoWriter, "Got error while fetching events of namespace: %s, %s \n", namespace, err.Error())
	}

	return eventsList
}

func getSubnetID(filterKey, filterValue, clusterName string) *string {
	var subnetOutput *ec2.DescribeSubnetsOutput
	var err error

	ec2Client := ec2.NewFromConfig(*e2eCtx.AWSSession)
	subnetInput := &ec2.DescribeSubnetsInput{
		Filters: []types.Filter{
			{
				Name: aws.String(filterKey),
				Values: []string{
					filterValue,
				},
			},
			{
				Name:   aws.String("tag-key"),
				Values: []string{"sigs.k8s.io/cluster-api-provider-aws/cluster/" + clusterName},
			},
		},
	}

	Eventually(func() int {
		subnetOutput, err = ec2Client.DescribeSubnets(context.TODO(), subnetInput)
		Expect(err).NotTo(HaveOccurred())
		return len(subnetOutput.Subnets)
	}, e2eCtx.E2EConfig.GetIntervals("", "wait-infra-subnets")...).Should(Equal(1))

	return subnetOutput.Subnets[0].SubnetId
}

func isErrorEventExists(namespace, machineDeploymentName, eventReason, errorMsg string, eList *corev1.EventList) bool {
	k8sClient := e2eCtx.Environment.BootstrapClusterProxy.GetClient()
	machineDeployment := &clusterv1.MachineDeployment{}
	if err := k8sClient.Get(context.TODO(), apimachinerytypes.NamespacedName{Namespace: namespace, Name: machineDeploymentName}, machineDeployment); err != nil {
		fmt.Fprintf(ginkgo.GinkgoWriter, "Got error while getting machinedeployment %s \n", machineDeploymentName)
		return false
	}

	selector, err := metav1.LabelSelectorAsMap(&machineDeployment.Spec.Selector)
	if err != nil {
		fmt.Fprintf(ginkgo.GinkgoWriter, "Got error while reading lables of machinedeployment: %s, %s \n", machineDeploymentName, err.Error())
		return false
	}

	awsMachineList := &infrav1.AWSMachineList{}
	if err := k8sClient.List(context.TODO(), awsMachineList, crclient.InNamespace(namespace), crclient.MatchingLabels(selector)); err != nil {
		fmt.Fprintf(ginkgo.GinkgoWriter, "Got error while getting awsmachines of machinedeployment: %s, %s \n", machineDeploymentName, err.Error())
		return false
	}

	eventMachinesCnt := 0
	for _, awsMachine := range awsMachineList.Items {
		for _, event := range eList.Items {
			if strings.Contains(event.Name, awsMachine.Name) && event.Reason == eventReason && strings.Contains(event.Message, errorMsg) {
				eventMachinesCnt++
				break
			}
		}
	}
	return len(awsMachineList.Items) == eventMachinesCnt
}

func getAWSMachinesForDeployment(namespace string, machineDeployment clusterv1.MachineDeployment) *infrav1.AWSMachineList {
	k8sClient := e2eCtx.Environment.BootstrapClusterProxy.GetClient()
	selector, err := metav1.LabelSelectorAsMap(&machineDeployment.Spec.Selector)
	Expect(err).NotTo(HaveOccurred())
	awsMachineList := &infrav1.AWSMachineList{}
	Expect(k8sClient.List(context.TODO(), awsMachineList, crclient.InNamespace(namespace), crclient.MatchingLabels(selector))).NotTo(HaveOccurred())
	return awsMachineList
}

func makeAWSMachineTemplate(namespace, name, instanceType string, subnetID *string) *infrav1.AWSMachineTemplate {
	awsMachine := &infrav1.AWSMachineTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: infrav1.AWSMachineTemplateSpec{
			Template: infrav1.AWSMachineTemplateResource{
				Spec: infrav1.AWSMachineSpec{
					InstanceType:       instanceType,
					IAMInstanceProfile: "nodes.cluster-api-provider-aws.sigs.k8s.io",
					SSHKeyName:         ptr.To[string](os.Getenv("AWS_SSH_KEY_NAME")),
				},
			},
		},
	}

	if subnetID != nil {
		resRef := &infrav1.AWSResourceReference{
			ID: subnetID,
		}
		awsMachine.Spec.Template.Spec.Subnet = resRef
	}

	return awsMachine
}

func makeJoinBootstrapConfigTemplate(namespace, name string) *bootstrapv1.KubeadmConfigTemplate {
	return &bootstrapv1.KubeadmConfigTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: bootstrapv1.KubeadmConfigTemplateSpec{
			Template: bootstrapv1.KubeadmConfigTemplateResource{
				Spec: bootstrapv1.KubeadmConfigSpec{
					JoinConfiguration: &bootstrapv1.JoinConfiguration{
						NodeRegistration: bootstrapv1.NodeRegistrationOptions{
							Name:             "{{ ds.meta_data.local_hostname }}",
							KubeletExtraArgs: map[string]string{"cloud-provider": "external"},
						},
					},
				},
			},
		},
	}
}

func makeMachineDeployment(namespace, mdName, clusterName string, az *string, replicas int32) *clusterv1.MachineDeployment {
	machineDeployment := &clusterv1.MachineDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mdName,
			Namespace: namespace,
			Labels: map[string]string{
				"cluster.x-k8s.io/cluster-name": clusterName,
				"nodepool":                      mdName,
			},
		},
		Spec: clusterv1.MachineDeploymentSpec{
			Replicas: &replicas,
			Selector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"cluster.x-k8s.io/cluster-name": clusterName,
					"nodepool":                      mdName,
				},
			},
			ClusterName: clusterName,
			Template: clusterv1.MachineTemplateSpec{
				ObjectMeta: clusterv1.ObjectMeta{
					Labels: map[string]string{
						"cluster.x-k8s.io/cluster-name": clusterName,
						"nodepool":                      mdName,
					},
				},
				Spec: clusterv1.MachineSpec{
					ClusterName: clusterName,
					Bootstrap: clusterv1.Bootstrap{
						ConfigRef: clusterv1.ContractVersionedObjectReference{
							Kind:     "KubeadmConfigTemplate",
							APIGroup: bootstrapv1.GroupVersion.Group,
							Name:     mdName,
						},
					},
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						Kind:     "AWSMachineTemplate",
						APIGroup: infrav1.GroupVersion.Group,
						Name:     mdName,
					},
					Version: e2eCtx.E2EConfig.MustGetVariable(shared.KubernetesVersion),
				},
			},
		},
	}
	if az != nil {
		machineDeployment.Spec.Template.Spec.FailureDomain = *az
	}
	return machineDeployment
}

func assertSpotInstanceType(instanceID string) {
	ginkgo.By(fmt.Sprintf("Finding EC2 spot instance with ID: %s", instanceID))
	ec2Client := ec2.NewFromConfig(*e2eCtx.AWSSession)
	input := &ec2.DescribeInstancesInput{
		InstanceIds: []string{
			instanceID[strings.LastIndex(instanceID, "/")+1:],
		},
		Filters: []types.Filter{{Name: aws.String("instance-lifecycle"), Values: []string{"spot"}}},
	}

	result, err := ec2Client.DescribeInstances(context.TODO(), input)
	Expect(err).To(BeNil())
	Expect(len(result.Reservations)).To(Equal(1))
	Expect(len(result.Reservations[0].Instances)).To(Equal(1))
}

func assertInstanceMetadataOptions(instanceID string, expected infrav1.InstanceMetadataOptions) {
	ginkgo.By(fmt.Sprintf("Finding EC2 instance with ID: %s", instanceID))
	ec2Client := ec2.NewFromConfig(*e2eCtx.AWSSession)
	input := &ec2.DescribeInstancesInput{
		InstanceIds: []string{
			instanceID[strings.LastIndex(instanceID, "/")+1:],
		},
	}

	result, err := ec2Client.DescribeInstances(context.TODO(), input)
	Expect(err).To(BeNil())
	Expect(len(result.Reservations)).To(Equal(1))
	Expect(len(result.Reservations[0].Instances)).To(Equal(1))

	metadataOptions := result.Reservations[0].Instances[0].MetadataOptions
	Expect(metadataOptions).ToNot(BeNil())

	Expect(string(metadataOptions.HttpTokens)).To(HaveValue(Equal(string(expected.HTTPTokens))))
	Expect(string(metadataOptions.HttpEndpoint)).To(HaveValue(Equal(string(expected.HTTPEndpoint))))
	Expect(string(metadataOptions.InstanceMetadataTags)).To(HaveValue(Equal(string(expected.InstanceMetadataTags))))
	Expect(utils.ToInt64Value(metadataOptions.HttpPutResponseHopLimit)).To(HaveValue(Equal(expected.HTTPPutResponseHopLimit)))
}

func assertUnencryptedUserDataIgnition(instanceID string, expected string) {
	ginkgo.By(fmt.Sprintf("Finding EC2 instance with ID: %s", instanceID))
	ec2Client := ec2.NewFromConfig(*e2eCtx.AWSSession)
	input := &ec2.DescribeInstanceAttributeInput{
		Attribute:  types.InstanceAttributeNameUserData,
		InstanceId: aws.String(instanceID[strings.LastIndex(instanceID, "/")+1:]),
	}

	result, err := ec2Client.DescribeInstanceAttribute(context.TODO(), input)
	Expect(err).ToNot(HaveOccurred(), "expected DescribeInstanceAttribute call to succeed")

	userData, err := base64.StdEncoding.DecodeString(*result.UserData.Value)
	Expect(err).ToNot(HaveOccurred(), "expected ec2 instance user data to be base64 decodable")
	Expect(string(userData)).To(HaveValue(MatchJSON(expected)), "expected userdata to match")
}

func terminateInstance(instanceID string) {
	ginkgo.By(fmt.Sprintf("Terminating EC2 instance with ID: %s", instanceID))
	ec2Client := ec2.NewFromConfig(*e2eCtx.AWSSession)
	input := &ec2.TerminateInstancesInput{
		InstanceIds: []string{
			instanceID[strings.LastIndex(instanceID, "/")+1:],
		},
	}

	result, err := ec2Client.TerminateInstances(context.TODO(), input)
	Expect(err).To(BeNil())
	Expect(len(result.TerminatingInstances)).To(Equal(1))
	termCode := int64(32)
	Expect(utils.ToInt64Value(result.TerminatingInstances[0].CurrentState.Code)).To(Equal(termCode))
}

func assertNitroEnclaveEnabled(ctx context.Context, clusterName string) {
	ginkgo.By(fmt.Sprintf("Verifying Nitro Enclave enabled on instances in cluster: %s", clusterName))
	ec2Client := ec2.NewFromConfig(*e2eCtx.AWSSession)
	// Filter only worker (node) instances — this flavor enables enclaveOptions on the machine pool
	// launch template only, not on the control plane AWSMachineTemplate.
	input := &ec2.DescribeInstancesInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("tag:sigs.k8s.io/cluster-api-provider-aws/cluster/" + clusterName),
				Values: []string{"owned"},
			},
			{
				Name:   aws.String("tag:sigs.k8s.io/cluster-api-provider-aws/role"),
				Values: []string{"node"},
			},
			{
				Name:   aws.String("instance-state-name"),
				Values: []string{"running"},
			},
		},
	}
	// Use Eventually because MachinePool instances may not yet be running immediately
	// after createCluster returns (ApplyClusterTemplateAndWait waits for MachineDeployments,
	// not MachinePools).
	Eventually(func(g Gomega) {
		result, err := ec2Client.DescribeInstances(ctx, input)
		g.Expect(err).To(BeNil())
		g.Expect(result.Reservations).ToNot(BeEmpty())
		for _, r := range result.Reservations {
			for _, inst := range r.Instances {
				g.Expect(inst.EnclaveOptions).ToNot(BeNil())
				g.Expect(aws.ToBool(inst.EnclaveOptions.Enabled)).To(BeTrue(),
					"expected instance %s to have EnclaveOptions.Enabled=true", aws.ToString(inst.InstanceId))
			}
		}
	}, e2eCtx.E2EConfig.GetIntervals("", "wait-worker-nodes")...).Should(Succeed())
}

// LatestCIReleaseForVersion returns the latest ci release of a specific version.
func LatestCIReleaseForVersion(searchVersion string) (string, error) {
	ciVersionURL := "https://dl.k8s.io/ci/latest-%d.%d.txt"
	tagPrefix := "v"
	searchSemVer, err := semver.Make(strings.TrimPrefix(searchVersion, tagPrefix))
	if err != nil {
		return "", err
	}
	searchSemVer.Minor++
	resp, err := http.Get(fmt.Sprintf(ciVersionURL, searchSemVer.Major, searchSemVer.Minor))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(b)), nil
}

type conditionAssertion struct {
	conditionType clusterv1beta1.ConditionType
	status        corev1.ConditionStatus
	severity      clusterv1beta1.ConditionSeverity
	reason        string
}

func hasAWSClusterConditions(m *infrav1.AWSCluster, expected []conditionAssertion) bool {
	if len(m.Status.Conditions) < len(expected) {
		return false
	}
	for _, c := range expected {
		actual := v1beta1conditions.Get(m, c.conditionType)
		if actual == nil {
			return false
		}

		if actual.Type != c.conditionType {
			return false
		}
		if actual.Status != c.status {
			return false
		}
		if actual.Severity != c.severity {
			return false
		}
		if actual.Reason != c.reason {
			return false
		}
	}

	return true
}

func createEFS(ctx context.Context) *efs.CreateFileSystemOutput {
	efs, err := shared.CreateEFS(e2eCtx, string(uuid.NewUUID()))
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() (string, error) {
		state, err := shared.GetEFSState(ctx, e2eCtx, aws.ToString(efs.FileSystemId))
		return aws.ToString(state), err
	}, 2*time.Minute, 5*time.Second).Should(Equal("available"))
	return efs
}

func createSecurityGroupForEFS(clusterName string, vpc *types.Vpc) *ec2.CreateSecurityGroupOutput {
	securityGroup, err := shared.CreateSecurityGroup(e2eCtx, clusterName+"-efs-sg", "security group for EFS Access", *(vpc.VpcId))
	Expect(err).NotTo(HaveOccurred())
	nameFilter := types.Filter{
		Name:   aws.String("tag:Name"),
		Values: []string{clusterName + "-node"},
	}
	nodeSecurityGroups, err := shared.GetSecurityGroupByFilters(e2eCtx, []types.Filter{
		nameFilter,
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(len(nodeSecurityGroups)).To(Equal(1))
	_, err = shared.CreateSecurityGroupIngressRuleWithSourceSG(e2eCtx, aws.ToString(securityGroup.GroupId), "tcp", 2049, aws.ToString(nodeSecurityGroups[0].GroupId))
	Expect(err).NotTo(HaveOccurred())
	return securityGroup
}

func createMountTarget(ctx context.Context, efs *efs.CreateFileSystemOutput, securityGroup *ec2.CreateSecurityGroupOutput, vpc *types.Vpc) *efs.CreateMountTargetOutput {
	mt, err := shared.CreateMountTargetOnEFS(ctx, e2eCtx, aws.ToString(efs.FileSystemId), aws.ToString(vpc.VpcId), aws.ToString(securityGroup.GroupId))
	Expect(err).NotTo(HaveOccurred())
	Eventually(func() (string, error) {
		state, err := shared.GetMountTargetState(ctx, e2eCtx, *mt.MountTargetId)
		return aws.ToString(state), err
	}, 5*time.Minute, 10*time.Second).Should(Equal("available"))
	return mt
}

func deleteMountTarget(ctx context.Context, mountTarget *efs.CreateMountTargetOutput) {
	_, err := shared.DeleteMountTarget(ctx, e2eCtx, *mountTarget.MountTargetId)
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		_, err = shared.GetMountTarget(ctx, e2eCtx, *mountTarget.MountTargetId)
		g.Expect(err).ShouldNot(BeNil())
		code, ok := awserrors.Code(err)
		g.Expect(ok).To(BeTrue())
		g.Expect(code).To(Equal((&efstypes.MountTargetNotFound{}).ErrorCode()))
	}, 5*time.Minute, 10*time.Second).Should(Succeed())
}

// example taken from aws-efs-csi-driver (https://github.com/kubernetes-sigs/aws-efs-csi-driver/blob/master/examples/kubernetes/dynamic_provisioning/specs/storageclass.yaml)
func createEFSStorageClass(storageClassName string, clusterClient crclient.Client, efs *efs.CreateFileSystemOutput) {
	storageClass := &storagev1.StorageClass{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "storage.k8s.io/v1",
			Kind:       "StorageClass",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: storageClassName,
		},
		MountOptions: []string{"tls"},
		Parameters: map[string]string{
			"provisioningMode": "efs-ap",
			"fileSystemId":     aws.ToString(efs.FileSystemId),
			"directoryPerms":   "700",
			"gidRangeStart":    "1000",
			"gidRangeEnd":      "2000",
		},
		Provisioner: "efs.csi.aws.com",
	}
	Expect(clusterClient.Create(context.TODO(), storageClass)).NotTo(HaveOccurred())
}

// example taken from aws-efs-csi-driver (https://github.com/kubernetes-sigs/aws-efs-csi-driver/blob/master/examples/kubernetes/dynamic_provisioning/specs/pod.yaml)
func createPVCForEFS(storageClassName string, clusterClient crclient.Client) {
	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "PersistentVolumeClaim",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "efs-claim",
			Namespace: metav1.NamespaceDefault,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{
				corev1.ReadWriteMany,
			},
			StorageClassName: &storageClassName,
			Resources: corev1.VolumeResourceRequirements{
				Requests: map[corev1.ResourceName]resource.Quantity{
					corev1.ResourceStorage: *resource.NewQuantity(5*1024*1024*1024, resource.BinarySI),
				},
			},
		},
	}
	Expect(clusterClient.Create(context.TODO(), pvc)).NotTo(HaveOccurred())
}

// example taken from aws-efs-csi-driver (https://github.com/kubernetes-sigs/aws-efs-csi-driver/blob/master/examples/kubernetes/dynamic_provisioning/specs/pod.yaml)
func createPodWithEFSMount(clusterClient crclient.Client) {
	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "efs-app",
			Namespace: metav1.NamespaceDefault,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:    "app",
					Image:   "ubuntu",
					Command: []string{"/bin/sh"},
					Args:    []string{"-c", "while true; do echo $(date -u) >> /data/out; sleep 5; done"},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "persistent-storage",
							MountPath: "/data",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "persistent-storage",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
							ClaimName: "efs-claim",
						},
					},
				},
			},
		},
	}
	Expect(clusterClient.Create(context.TODO(), pod)).NotTo(HaveOccurred())
}

func getRawBootstrapDataWithFormat(c crclient.Client, m clusterv1.Machine) ([]byte, string, error) {
	if m.Spec.Bootstrap.DataSecretName == nil {
		return nil, "", fmt.Errorf("error retrieving bootstrap data: linked Machine's bootstrap.dataSecretName is nil")
	}

	secret := &corev1.Secret{}
	key := apimachinerytypes.NamespacedName{Namespace: m.Namespace, Name: *m.Spec.Bootstrap.DataSecretName}
	if err := c.Get(context.TODO(), key, secret); err != nil {
		return nil, "", fmt.Errorf("failed to retrieve bootstrap data secret for AWSMachine %s/%s: %v", m.Namespace, m.Name, err)
	}

	value, ok := secret.Data["value"]
	if !ok {
		return nil, "", fmt.Errorf("error retrieving bootstrap data: secret value key is missing")
	}

	return value, string(secret.Data["format"]), nil
}
