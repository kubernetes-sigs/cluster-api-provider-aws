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

package controllers

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	awsSdk "github.com/aws/aws-sdk-go-v2/aws"
	iamv2 "github.com/aws/aws-sdk-go-v2/service/iam"
	iamTypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	stsv2 "github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/gomega"
	sdk "github.com/openshift-online/ocm-sdk-go"
	ocmlogging "github.com/openshift-online/ocm-sdk-go/logging"
	ocmsdk "github.com/openshift-online/ocm-sdk-go/testing"
	"github.com/openshift/rosa/pkg/aws"
	rosaMocks "github.com/openshift/rosa/pkg/aws/mocks"
	"github.com/openshift/rosa/pkg/ocm"
	rosacli "github.com/openshift/rosa/pkg/rosa"
	"github.com/sirupsen/logrus"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	infrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	rosacontrolplanev1 "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/rosa/api/v1beta2"
	expinfrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	caparosa "sigs.k8s.io/cluster-api-provider-aws/v2/pkg/rosa"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

// generateTestID creates a unique identifier for test resources.
func generateTestID() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), rand.Intn(10000))
}

// makeRuntimeFactory returns a runtimeFactory that always returns the given pre-built runtime.
// This replaces the old pattern of setting reconciler.Runtime directly.
func makeRuntimeFactory(rt *rosacli.Runtime) func(context.Context, *scope.RosaRoleConfigScope) (*rosacli.Runtime, error) {
	return func(_ context.Context, _ *scope.RosaRoleConfigScope) (*rosacli.Runtime, error) {
		return rt, nil
	}
}

// ownershipTag builds the rosa-role-config tag for the given owner.
func ownershipTag(owner string) iamTypes.Tag {
	return iamTypes.Tag{
		Key:   awsSdk.String(caparosa.ROSARoleConfigTagKey),
		Value: awsSdk.String(owner),
	}
}

func TestROSARoleConfigReconcileCreate(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)

	// Generate unique test ID for resource isolation
	testID := generateTestID()

	ssoServer := ocmsdk.MakeTCPServer()
	apiServer := ocmsdk.MakeTCPServer()
	defer ssoServer.Close()
	defer apiServer.Close()
	apiServer.SetAllowUnhandledRequests(true)
	apiServer.SetUnhandledRequestStatusCode(http.StatusInternalServerError)
	ctx := context.TODO()

	// Create the token:
	accessToken := ocmsdk.MakeTokenString("Bearer", 15*time.Minute)

	// Prepare the server:
	ssoServer.AppendHandlers(
		ocmsdk.RespondWithAccessToken(accessToken),
	)
	logger, err := ocmlogging.NewGoLoggerBuilder().
		Debug(false).
		Build()
	Expect(err).ToNot(HaveOccurred())
	// Set up the connection with the fake config
	connection, err := sdk.NewConnectionBuilder().
		Logger(logger).
		Tokens(accessToken).
		URL(apiServer.URL()).
		Build()
	// Initialize client object
	Expect(err).To(BeNil())
	ocmClient := ocm.NewClientWithConnection(connection)

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	// mock iam client to expect ListRoles call
	mockIamClient := rosaMocks.NewMockIamApiClient(mockCtrl)
	mockIamClient.EXPECT().ListRoles(gomock.Any(), gomock.Any()).Return(&iamv2.ListRolesOutput{
		Roles: []iamTypes.Role{},
	}, nil).AnyTimes()

	mockIamClient.EXPECT().ListOpenIDConnectProviders(gomock.Any(), gomock.Any()).Return(&iamv2.ListOpenIDConnectProvidersOutput{
		OpenIDConnectProviderList: []iamTypes.OpenIDConnectProviderListEntry{},
	}, nil).AnyTimes()

	// Mock GetRole calls - return role not found error to trigger role creation
	mockIamClient.EXPECT().GetRole(gomock.Any(), gomock.Any()).Return(nil, &iamTypes.NoSuchEntityException{
		Message: awsSdk.String("The role with name test-role does not exist."),
	}).AnyTimes()

	// Mock CreateRole calls for role creation
	mockIamClient.EXPECT().CreateRole(gomock.Any(), gomock.Any()).Return(&iamv2.CreateRoleOutput{
		Role: &iamTypes.Role{
			RoleName: awsSdk.String("test-role"),
			Arn:      awsSdk.String("arn:aws:iam::123456789012:role/test-role"),
		},
	}, nil).AnyTimes()

	providerARN := "test-oidc-id-created"
	mockIamClient.EXPECT().CreateOpenIDConnectProvider(gomock.Any(), gomock.Any(), gomock.Any()).Return(
		&iamv2.CreateOpenIDConnectProviderOutput{OpenIDConnectProviderArn: &providerARN}, nil).AnyTimes()

	// Mock AttachRolePolicy calls
	mockIamClient.EXPECT().AttachRolePolicy(gomock.Any(), gomock.Any()).Return(&iamv2.AttachRolePolicyOutput{}, nil).AnyTimes()

	// Mock CreatePolicy calls
	mockIamClient.EXPECT().CreatePolicy(gomock.Any(), gomock.Any()).Return(&iamv2.CreatePolicyOutput{
		Policy: &iamTypes.Policy{
			PolicyName: awsSdk.String("test-policy"),
			Arn:        awsSdk.String("arn:aws:iam::123456789012:policy/test-policy"),
		},
	}, nil).AnyTimes()

	// Mock GetPolicy calls - return success for AWS managed policies, not found for others
	mockIamClient.EXPECT().GetPolicy(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, input *iamv2.GetPolicyInput) (*iamv2.GetPolicyOutput, error) {
		switch *input.PolicyArn {
		case "arn:aws:iam::aws:policy/sts_hcp_installer_permission_policy":
			return &iamv2.GetPolicyOutput{
				Policy: &iamTypes.Policy{
					PolicyName: awsSdk.String("sts_hcp_installer_permission_policy"),
					Arn:        awsSdk.String("arn:aws:iam::aws:policy/sts_hcp_installer_permission_policy"),
				},
			}, nil
		case "arn:aws:iam::aws:policy/sts_hcp_support_permission_policy":
			return &iamv2.GetPolicyOutput{
				Policy: &iamTypes.Policy{
					PolicyName: awsSdk.String("sts_hcp_support_permission_policy"),
					Arn:        awsSdk.String("arn:aws:iam::aws:policy/sts_hcp_support_permission_policy"),
				},
			}, nil
		case "arn:aws:iam::aws:policy/sts_hcp_worker_permission_policy":
			return &iamv2.GetPolicyOutput{
				Policy: &iamTypes.Policy{
					PolicyName: awsSdk.String("sts_hcp_worker_permission_policy"),
					Arn:        awsSdk.String("arn:aws:iam::aws:policy/sts_hcp_worker_permission_policy"),
				},
			}, nil
		default:
			return nil, &iamTypes.NoSuchEntityException{
				Message: awsSdk.String("The policy does not exist."),
			}
		}
	}).AnyTimes()

	// Mock ListPolicies calls - return expected ROSA managed policies
	mockIamClient.EXPECT().ListPolicies(gomock.Any(), gomock.Any()).Return(&iamv2.ListPoliciesOutput{
		Policies: []iamTypes.Policy{
			{
				PolicyName: awsSdk.String("sts_hcp_installer_permission_policy"),
				Arn:        awsSdk.String("arn:aws:iam::aws:policy/sts_hcp_installer_permission_policy"),
			},
			{
				PolicyName: awsSdk.String("sts_hcp_support_permission_policy"),
				Arn:        awsSdk.String("arn:aws:iam::aws:policy/sts_hcp_support_permission_policy"),
			},
			{
				PolicyName: awsSdk.String("sts_hcp_worker_permission_policy"),
				Arn:        awsSdk.String("arn:aws:iam::aws:policy/sts_hcp_worker_permission_policy"),
			},
		},
	}, nil).AnyTimes()

	// mock sts - add common STS calls that might be needed during role creation
	mockSTSClient := rosaMocks.NewMockStsApiClient(mockCtrl)
	mockSTSClient.EXPECT().GetCallerIdentity(gomock.Any(), gomock.Any()).Return(&stsv2.GetCallerIdentityOutput{
		Arn:     awsSdk.String("fake"),
		Account: awsSdk.String("123"),
		UserId:  awsSdk.String("test-user-id"),
	}, nil).AnyTimes()

	awsClient := aws.New(
		awsSdk.Config{},
		aws.NewLoggerWrapper(logrus.New(), nil),
		mockIamClient,
		rosaMocks.NewMockEc2ApiClient(mockCtrl),
		rosaMocks.NewMockOrganizationsApiClient(mockCtrl),
		rosaMocks.NewMockS3ApiClient(mockCtrl),
		rosaMocks.NewMockSecretsManagerApiClient(mockCtrl),
		mockSTSClient,
		rosaMocks.NewMockCloudFormationApiClient(mockCtrl),
		rosaMocks.NewMockServiceQuotasApiClient(mockCtrl),
		rosaMocks.NewMockServiceQuotasApiClient(mockCtrl),
		&aws.AccessKey{},
		false,
	)

	rt := rosacli.NewRuntime()
	rt.OCMClient = ocmClient
	rt.AWSClient = awsClient
	rt.Creator = &aws.Creator{
		ARN:       "fake",
		AccountID: "123",
		IsSTS:     false,
	}
	// Mock OCM API calls using path-based routing
	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/aws_inquiries/sts_policies",
		func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query().Get("search")
			if strings.Contains(query, "AccountRole") {
				// Return AccountRole policies
				ocmsdk.RespondWithJSON(http.StatusOK, `{
					"items": [
						{
							"id": "sts_hcp_installer_permission_policy",
							"arn": "arn:aws:iam::aws:policy/sts_hcp_installer_permission_policy",
							"type": "AccountRole"
						},
						{
							"id": "sts_hcp_support_permission_policy",
							"arn": "arn:aws:iam::aws:policy/sts_hcp_support_permission_policy",
							"type": "AccountRole"
						},
						{
							"id": "sts_hcp_worker_permission_policy",
							"arn": "arn:aws:iam::aws:policy/sts_hcp_worker_permission_policy",
							"type": "AccountRole"
						},
						{
							"id": "sts_hcp_instance_worker_permission_policy",
							"arn": "arn:aws:iam::aws:policy/sts_hcp_instance_worker_permission_policy",
							"type": "AccountRole"
						}
					]
				}`)(w, r)
			} else if strings.Contains(query, "OperatorRole") {
				// Return OperatorRole policies
				ocmsdk.RespondWithJSON(http.StatusOK, `{
					"items": [
						{
							"id": "openshift_hcp_ingress_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_ingress_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_image_registry_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_image_registry_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_storage_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_storage_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_network_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_network_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_kube_controller_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_kube_controller_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_node_pool_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_node_pool_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_control_plane_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_control_plane_policy",
							"type": "OperatorRole"
						},
						{
							"id": "openshift_hcp_kms_policy",
							"arn": "arn:aws:iam::aws:policy/openshift_hcp_kms_policy",
							"type": "OperatorRole"
						}
					]
				}`)(w, r)
			} else {
				// Default response for other queries
				ocmsdk.RespondWithJSON(http.StatusOK, `{"items": []}`)(w, r)
			}
		})

	// Mock ocm API calls - first call gets tris response
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, "",
		),
	)
	// Mock GetOidcConfig call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"id": "test-oidc-id", "issuer_url": "https://test.oidc.url"}`,
		),
	)
	// Mock OIDC config creation calls - POST /api/clusters_mgmt/v1/oidc_configs
	apiServer.RouteToHandler("POST", "/api/clusters_mgmt/v1/oidc_configs",
		ocmsdk.RespondWithJSON(
			http.StatusCreated, `{"id": "test-oidc-id-created", "issuer_url": "https://test.oidc.url"}`,
		),
	)
	// Additional OIDC config call mock for GET requests
	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/oidc_configs/test-oidc-id-created",
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"id": "test-oidc-id-created", "issuer_url": "https://test.oidc.url"}`,
		),
	)

	// Mock GetAllCredRequests call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `[]`,
		),
	)
	// Mock HasAClusterUsingOperatorRolesPrefix call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `false`,
		),
	)
	// GET /api/clusters_mgmt/v1/products/rosa/technology_previews/hcp-zero-egress
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusInternalServerError, "",
		),
	)

	// Create CRs with unique names to avoid conflicts
	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-namespace-%s", testID))
	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosa-role-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
		},
	}
	g.Expect(err).ToNot(HaveOccurred())

	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	// Setup the reconciler using runtimeFactory to inject mock clients per reconciliation.
	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		runtimeFactory: makeRuntimeFactory(rt),
	}
	req := ctrl.Request{}
	req.NamespacedName = types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}

	g.Eventually(func(g Gomega) {
		// Call the Reconcile function
		_, errReconcile := reconciler.Reconcile(ctx, req)

		// Assertions - expect the installer role empty error since AccountRolesRef is not populated yet
		g.Expect(errReconcile).ToNot(HaveOccurred())

		// Check the status of the ROSARoleConfig resource
		updatedRoleConfig := &expinfrav1.ROSARoleConfig{}
		err = reconciler.Client.Get(ctx, req.NamespacedName, updatedRoleConfig)
		g.Expect(err).ToNot(HaveOccurred())

		// We expect only oidcID to be set with first reconcile happen, Account roles and Operator roles should be empty
		g.Expect(updatedRoleConfig.Status.OIDCID).To(Equal("test-oidc-id-created"))
		g.Expect(updatedRoleConfig.Status.AccountRolesRef).To(Equal(expinfrav1.AccountRolesRef{}))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef).To(Equal(rosacontrolplanev1.AWSRolesRef{}))

		// Ready condition should be false.
		for _, condition := range updatedRoleConfig.Status.Conditions {
			if condition.Type == expinfrav1.RosaRoleConfigReadyCondition {
				g.Expect(condition.Status).To(Equal(corev1.ConditionFalse))
				break
			}
		}
	}).WithTimeout(30 * time.Second).Should(Succeed())
}

func TestROSARoleConfigReconcileExist(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)

	// Generate unique test ID for resource isolation
	testID := generateTestID()

	ssoServer := ocmsdk.MakeTCPServer()
	apiServer := ocmsdk.MakeTCPServer()
	defer ssoServer.Close()
	defer apiServer.Close()
	apiServer.SetAllowUnhandledRequests(true)
	apiServer.SetUnhandledRequestStatusCode(http.StatusInternalServerError)
	ctx := context.TODO()

	// Create the token:
	accessToken := ocmsdk.MakeTokenString("Bearer", 15*time.Minute)

	// Prepare the server:
	ssoServer.AppendHandlers(
		ocmsdk.RespondWithAccessToken(accessToken),
	)
	logger, err := ocmlogging.NewGoLoggerBuilder().
		Debug(false).
		Build()
	Expect(err).ToNot(HaveOccurred())
	// Set up the connection with the fake config
	connection, err := sdk.NewConnectionBuilder().
		Logger(logger).
		Tokens(accessToken).
		URL(apiServer.URL()).
		Build()
	// Initialize client object
	Expect(err).To(BeNil())
	ocmClient := ocm.NewClientWithConnection(connection)

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	// mock iam client to expect ListRoles call - return existing account roles and operator roles

	mockAWSClient := aws.NewMockClient(mockCtrl)
	mockAWSClient.EXPECT().HasManagedPolicies(gomock.Any()).Return(false, nil).AnyTimes()
	mockAWSClient.EXPECT().HasHostedCPPolicies(gomock.Any()).Return(true, nil).AnyTimes()

	// Return existing account roles by exact name (avoids ListAccountRoles → ListRoleTags throttling).
	mockAWSClient.EXPECT().GetRoleByName("test-HCP-ROSA-Installer-Role").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-HCP-ROSA-Installer-Role")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-HCP-ROSA-Support-Role").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-HCP-ROSA-Support-Role")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-HCP-ROSA-Worker-Role").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-HCP-ROSA-Worker-Role")}, nil).AnyTimes()

	// Return existing operator roles by exact name (avoids ListOperatorRoles → ListRoleTags throttling).
	mockAWSClient.EXPECT().GetRoleByName("test-openshift-ingress-operator-cloud-credentials").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-openshift-ingress-operator-cloud-credentials")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-openshift-image-registry-installer-cloud-credentials").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-openshift-image-registry-installer-cloud-credentials")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-openshift-cluster-csi-drivers-ebs-cloud-credentials").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-openshift-cluster-csi-drivers-ebs-cloud-credentials")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-openshift-cloud-network-config-controller-cloud-credentials").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-openshift-cloud-network-config-controller-cloud-credentials")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-kube-system-kube-controller-manager").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-kube-system-kube-controller-manager")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-kube-system-capa-controller-manager").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-kube-system-capa-controller-manager")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-kube-system-control-plane-operator").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-kube-system-control-plane-operator")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-kube-system-kms-provider").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-kube-system-kms-provider")}, nil).AnyTimes()

	// Return existing OIDC provider ARN by issuer URL (avoids ListOpenIDConnectProviderTags throttling).
	mockAWSClient.EXPECT().GetOpenIDConnectProviderByOidcEndpointUrl("https://test.existing.oidc.url").Return(
		"arn:aws:iam::123456789012:oidc-provider/test-existing-oidc-id", nil).AnyTimes()

	// The roles above carry no rosa-role-config tag, so the reconciler must add it to each of them.
	taggedRoles := map[string]string{}
	mockAWSClient.EXPECT().AddRoleTag(gomock.Any(), caparosa.ROSARoleConfigTagKey, gomock.Any()).DoAndReturn(
		func(roleName string, _ string, value string) error {
			taggedRoles[roleName] = value
			return nil
		}).AnyTimes()

	mockAWSClient.EXPECT().GetCreator().Return(&aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}, nil).AnyTimes()

	rt := rosacli.NewRuntime()
	rt.OCMClient = ocmClient
	rt.AWSClient = mockAWSClient
	rt.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	// mock ocm API calls - first call gets tris response
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, "",
		),
	)
	// Mock GetOidcConfig call - return existing OIDC config
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"id": "test-existing-oidc-id", "issuer_url": "https://test.existing.oidc.url"}`,
		),
	)
	// Mock GetAllClusters call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"items": []}`,
		),
	)
	// Mock GetAllCredRequests call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{}`,
		),
	)
	// Mock HasAClusterUsingOperatorRolesPrefix call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `false`,
		),
	)

	// Mock existing OIDC config GET request
	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/oidc_configs/test-existing-oidc-id",
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"id": "test-existing-oidc-id", "issuer_url": "https://test.existing.oidc.url"}`,
		),
	)

	// Create CRs with unique names to avoid conflicts
	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-namespace-existing-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosarole-existing-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
		},
		Status: expinfrav1.ROSARoleConfigStatus{
			OIDCID: "test-existing-oidc-id",
		},
	}

	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	// Setup the reconciler using runtimeFactory to inject mock clients per reconciliation.
	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		runtimeFactory: makeRuntimeFactory(rt),
	}

	req := ctrl.Request{}
	req.NamespacedName = types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}

	g.Eventually(func(g Gomega) {
		// Call the Reconcile function
		_, errReconcile := reconciler.Reconcile(ctx, req)

		// Assertions - since all resources exist, reconciliation should succeed
		g.Expect(errReconcile).ToNot(HaveOccurred())

		// Check the status of the ROSARoleConfig resource
		updatedRoleConfig := &expinfrav1.ROSARoleConfig{}
		g.Expect(reconciler.Client.Get(ctx, req.NamespacedName, updatedRoleConfig)).ToNot(HaveOccurred())

		// Verify that all existing account roles are preserved
		g.Expect(updatedRoleConfig.Status.AccountRolesRef.InstallerRoleARN).To(Equal("arn:aws:iam::123456789012:role/test-HCP-ROSA-Installer-Role"))
		g.Expect(updatedRoleConfig.Status.AccountRolesRef.SupportRoleARN).To(Equal("arn:aws:iam::123456789012:role/test-HCP-ROSA-Support-Role"))
		g.Expect(updatedRoleConfig.Status.AccountRolesRef.WorkerRoleARN).To(Equal("arn:aws:iam::123456789012:role/test-HCP-ROSA-Worker-Role"))

		// Verify OIDC config is preserved
		g.Expect(updatedRoleConfig.Status.OIDCID).To(Equal("test-existing-oidc-id"))
		g.Expect(updatedRoleConfig.Status.OIDCProviderARN).To(Equal("arn:aws:iam::123456789012:oidc-provider/test-existing-oidc-id"))

		// Verify operator roles are populated with existing roles
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.IngressARN).To(Equal("arn:aws:iam::123456789012:role/test-openshift-ingress-operator-cloud-credentials"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.ImageRegistryARN).To(Equal("arn:aws:iam::123456789012:role/test-openshift-image-registry-installer-cloud-credentials"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.StorageARN).To(Equal("arn:aws:iam::123456789012:role/test-openshift-cluster-csi-drivers-ebs-cloud-credentials"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.NetworkARN).To(Equal("arn:aws:iam::123456789012:role/test-openshift-cloud-network-config-controller-cloud-credentials"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.KubeCloudControllerARN).To(Equal("arn:aws:iam::123456789012:role/test-kube-system-kube-controller-manager"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.NodePoolManagementARN).To(Equal("arn:aws:iam::123456789012:role/test-kube-system-capa-controller-manager"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.ControlPlaneOperatorARN).To(Equal("arn:aws:iam::123456789012:role/test-kube-system-control-plane-operator"))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef.KMSProviderARN).To(Equal("arn:aws:iam::123456789012:role/test-kube-system-kms-provider"))

		// Should have a condition indicating success - expect Ready condition to be True
		readyCondition := v1beta1conditions.Get(updatedRoleConfig, expinfrav1.RosaRoleConfigReadyCondition)
		g.Expect(readyCondition).ToNot(BeNil())
		g.Expect(readyCondition.Status).To(Equal(corev1.ConditionTrue))
		g.Expect(readyCondition.Reason).To(Equal(expinfrav1.RosaRoleConfigCreatedReason))
	}).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())

	// Every adopted IAM role must have been tagged with "<namespace>/<name>".
	owner := fmt.Sprintf("%s/%s", rosaRoleConfig.Namespace, rosaRoleConfig.Name)
	expectedTagged := accountRoleNames("test")
	expectedTagged = append(expectedTagged, operatorRoleNames("test")...)
	g.Expect(taggedRoles).To(HaveLen(len(expectedTagged)))
	for _, roleName := range expectedTagged {
		g.Expect(taggedRoles).To(HaveKeyWithValue(roleName, owner))
	}
}

// TestROSARoleConfigSetUpRuntimePerReconciliation verifies that setUpRuntime always invokes
// runtimeFactory on every call — i.e. no singleton caching across reconciliations.
// This is the regression test for the bug where the first reconciliation's AWSClient was
// reused for all subsequent ones regardless of identityRef.
//
// The test calls setUpRuntime directly with two distinct stub scopes so it doesn't depend
// on the reconciler's Get/scope-creation path, avoiding any environment-specific flakiness.
func TestROSARoleConfigSetUpRuntimePerReconciliation(t *testing.T) {
	g := NewWithT(t)
	ctx := context.TODO()

	callCount := 0
	var capturedScopes []*scope.RosaRoleConfigScope

	reconciler := &ROSARoleConfigReconciler{
		runtimeFactory: func(_ context.Context, s *scope.RosaRoleConfigScope) (*rosacli.Runtime, error) {
			callCount++
			capturedScopes = append(capturedScopes, s)
			return rosacli.NewRuntime(), nil
		},
	}

	scope1 := &scope.RosaRoleConfigScope{}
	scope2 := &scope.RosaRoleConfigScope{}

	_, err := reconciler.setUpRuntime(ctx, scope1)
	g.Expect(err).ToNot(HaveOccurred())

	_, err = reconciler.setUpRuntime(ctx, scope2)
	g.Expect(err).ToNot(HaveOccurred())

	// runtimeFactory must be called once per setUpRuntime call — no early-return caching.
	g.Expect(callCount).To(Equal(2), "runtimeFactory must be called for every reconciliation")

	// Each call received the scope it was given, not a shared/cached one.
	g.Expect(capturedScopes).To(HaveLen(2))
	g.Expect(capturedScopes[0]).To(BeIdenticalTo(scope1))
	g.Expect(capturedScopes[1]).To(BeIdenticalTo(scope2))
}

// TestROSARoleConfigSetUpRuntimeError verifies that when runtimeFactory fails, the error
// propagates and no stale runtime leaks into subsequent reconciliations.
func TestROSARoleConfigSetUpRuntimeError(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	callCount := 0
	reconciler := &ROSARoleConfigReconciler{
		Client: testEnv.Client,
		runtimeFactory: func(c context.Context, s *scope.RosaRoleConfigScope) (*rosacli.Runtime, error) {
			callCount++
			return nil, fmt.Errorf("simulated AWS credential failure (call %d)", callCount)
		},
	}

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-err-%s", generateTestID()))
	g.Expect(err).ToNot(HaveOccurred())

	rc := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("rc-err-%s", generateTestID()),
			Namespace: ns.Name,
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig:  expinfrav1.AccountRoleConfig{Prefix: "err", Version: "4.15.0"},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{Prefix: "err"},
			OidcProviderType:   expinfrav1.Managed,
		},
	}
	createObject(g, rc, ns.Name)
	defer cleanupObject(g, rc)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rc.Name, Namespace: rc.Namespace}}

	// Wait for the cache to sync the newly created object before reconciling.
	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	// First reconciliation: runtimeFactory fails.
	_, err1 := reconciler.Reconcile(ctx, req)
	g.Expect(err1).To(HaveOccurred())
	g.Expect(err1.Error()).To(ContainSubstring("failed to set up runtime"))
	g.Expect(callCount).To(Equal(1))

	// Second reconciliation: runtimeFactory is called again (no early-return / stale runtime).
	_, err2 := reconciler.Reconcile(ctx, req)
	g.Expect(err2).To(HaveOccurred())
	g.Expect(callCount).To(Equal(2), "runtimeFactory must be called on every reconciliation, even after a previous failure")
}

func TestROSARoleConfigReconcileDelete(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)

	// Generate unique test ID for resource isolation
	testID := generateTestID()

	ssoServer := ocmsdk.MakeTCPServer()
	apiServer := ocmsdk.MakeTCPServer()
	defer ssoServer.Close()
	defer apiServer.Close()
	apiServer.SetAllowUnhandledRequests(true)
	apiServer.SetUnhandledRequestStatusCode(http.StatusInternalServerError)
	ctx := context.TODO()

	// Create the token:
	accessToken := ocmsdk.MakeTokenString("Bearer", 15*time.Minute)

	// Prepare the server:
	ssoServer.AppendHandlers(
		ocmsdk.RespondWithAccessToken(accessToken),
	)
	logger, err := ocmlogging.NewGoLoggerBuilder().
		Debug(false).
		Build()
	Expect(err).ToNot(HaveOccurred())
	// Set up the connection with the fake config
	connection, err := sdk.NewConnectionBuilder().
		Logger(logger).
		Tokens(accessToken).
		URL(apiServer.URL()).
		Build()
	// Initialize client object
	Expect(err).To(BeNil())
	ocmClient := ocm.NewClientWithConnection(connection)

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()
	mockAWSClient := aws.NewMockClient(mockCtrl)
	mockAWSClient.EXPECT().HasManagedPolicies(gomock.Any()).Return(false, nil).AnyTimes()
	mockAWSClient.EXPECT().HasHostedCPPolicies(gomock.Any()).Return(true, nil).AnyTimes()
	mockAWSClient.EXPECT().GetOperatorRolesFromAccountByPrefix(gomock.Any(), gomock.Any()).Return([]string{
		"test-openshift-ingress-operator-cloud-credentials",
		"test-openshift-image-registry-installer-cloud-credentials",
		"test-openshift-cluster-csi-drivers-ebs-cloud-credentials",
		"test-openshift-cloud-network-config-controller-cloud-credentials",
		"test-kube-system-kube-controller-manager",
		"test-kube-system-capa-controller-manager",
		"test-kube-system-control-plane-operator",
		"test-kube-system-kms-provider",
	}, nil).AnyTimes()

	// The pre-delete ownership check reads every role; all of them carry this ROSARoleConfig's tag.
	deleteOwner := ""
	mockAWSClient.EXPECT().GetRoleByName(gomock.Any()).DoAndReturn(func(roleName string) (iamTypes.Role, error) {
		return iamTypes.Role{
			Arn:  awsSdk.String("arn:aws:iam::123456789012:role/" + roleName),
			Tags: []iamTypes.Tag{ownershipTag(deleteOwner)},
		}, nil
	}).AnyTimes()

	// Delete operator roles (called individually for each role)
	mockAWSClient.EXPECT().DeleteOperatorRole(gomock.Any(), gomock.Any(), true).Return(map[string]bool{}, nil).AnyTimes()

	// Mock OIDC provider deletion
	mockAWSClient.EXPECT().DeleteOpenIDConnectProvider("arn:aws:iam::123456789012:oidc-provider/test-existing-oidc-id").Return(nil).AnyTimes()

	// Delete account roles (called individually for each role)
	mockAWSClient.EXPECT().DeleteAccountRole(gomock.Any(), gomock.Any(), true, false).Return(nil).AnyTimes()

	mockAWSClient.EXPECT().GetCreator().Return(&aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}, nil).AnyTimes()

	rt := rosacli.NewRuntime()
	rt.OCMClient = ocmClient
	rt.AWSClient = mockAWSClient
	rt.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	// Mock OCM API calls
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, "",
		),
	)
	// Mock GetOidcConfig call - return existing OIDC config
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"id": "test-existing-oidc-id", "issuer_url": "https://test.existing.oidc.url"}`,
		),
	)
	// Mock GetAllClusters call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"items": []}`,
		),
	)
	// Mock GetAllCredRequests call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{}`,
		),
	)
	// Mock HasAClusterUsingOperatorRolesPrefix call
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(
			http.StatusOK, `false`,
		),
	)

	// Mock existing OIDC config GET request
	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/oidc_configs/test-existing-oidc-id",
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{"id": "test-existing-oidc-id", "issuer_url": "https://test.existing.oidc.url"}`,
		),
	)

	// Mock OIDC config deletion
	apiServer.RouteToHandler("DELETE", "/api/clusters_mgmt/v1/oidc_configs/test-existing-oidc-id",
		ocmsdk.RespondWithJSON(
			http.StatusOK, `{}`,
		),
	)

	// Create CRs with unique names to avoid conflicts
	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-namespace-delete-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	// Create ROSARoleConfig with populated status (simulating existing resources)
	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosa-role-delete-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
			// Set deletion timestamp to simulate deletion request
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
		},
		Status: expinfrav1.ROSARoleConfigStatus{
			OIDCID:          "test-existing-oidc-id",
			OIDCProviderARN: "arn:aws:iam::123456789012:oidc-provider/test-existing-oidc-id",
			AccountRolesRef: expinfrav1.AccountRolesRef{
				InstallerRoleARN: "arn:aws:iam::123456789012:role/test-HCP-ROSA-Installer-Role",
				SupportRoleARN:   "arn:aws:iam::123456789012:role/test-HCP-ROSA-Support-Role",
				WorkerRoleARN:    "arn:aws:iam::123456789012:role/test-HCP-ROSA-Worker-Role",
			},
			OperatorRolesRef: rosacontrolplanev1.AWSRolesRef{
				IngressARN:              "arn:aws:iam::123456789012:role/test-openshift-ingress-operator-cloud-credentials",
				ImageRegistryARN:        "arn:aws:iam::123456789012:role/test-openshift-image-registry-installer-cloud-credentials",
				StorageARN:              "arn:aws:iam::123456789012:role/test-openshift-cluster-csi-drivers-ebs-cloud-credentials",
				NetworkARN:              "arn:aws:iam::123456789012:role/test-openshift-cloud-network-config-controller-cloud-credentials",
				KubeCloudControllerARN:  "arn:aws:iam::123456789012:role/test-kube-system-kube-controller-manager",
				NodePoolManagementARN:   "arn:aws:iam::123456789012:role/test-kube-system-capa-controller-manager",
				ControlPlaneOperatorARN: "arn:aws:iam::123456789012:role/test-kube-system-control-plane-operator",
				KMSProviderARN:          "arn:aws:iam::123456789012:role/test-kube-system-kms-provider",
			},
		},
	}

	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	// The roles in AWS are tagged as owned by this ROSARoleConfig, so deletion proceeds normally.
	deleteOwner = fmt.Sprintf("%s/%s", rosaRoleConfig.Namespace, rosaRoleConfig.Name)

	// Setup the reconciler using runtimeFactory to inject mock clients per reconciliation.
	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		runtimeFactory: makeRuntimeFactory(rt),
	}

	// Call the Reconcile function
	req := ctrl.Request{}
	req.NamespacedName = types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}

	err = reconciler.Client.Delete(ctx, rosaRoleConfig)
	g.Expect(err).ToNot(HaveOccurred())

	// Wait for the cache to reflect the deletion timestamp before reconciling.
	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
		g.Expect(got.DeletionTimestamp).ToNot(BeNil())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	_, errReconcile := reconciler.Reconcile(ctx, req)
	g.Expect(errReconcile).ToNot(HaveOccurred())

	// Wait for finalizers to be removed after reconciliation.
	g.Eventually(func(g Gomega) {
		deletedRoleConfig := &expinfrav1.ROSARoleConfig{}
		if err := reconciler.Client.Get(ctx, req.NamespacedName, deletedRoleConfig); err != nil {
			return // Object fully deleted — desired state.
		}
		g.Expect(deletedRoleConfig.Finalizers).To(BeEmpty(), "Finalizers should be removed after successful deletion")
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigReconcileOwnedByAnotherRoleConfig verifies that when the IAM roles already
// exist and carry a rosa-role-config tag naming a different ROSARoleConfig, the reconciler does
// not touch them and reports the conflict on the ready condition.
func TestROSARoleConfigReconcileOwnedByAnotherRoleConfig(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	testID := generateTestID()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockAWSClient := aws.NewMockClient(mockCtrl)

	// Every role exists and is owned by a different ROSARoleConfig.
	mockAWSClient.EXPECT().GetRoleByName(gomock.Any()).DoAndReturn(func(roleName string) (iamTypes.Role, error) {
		return iamTypes.Role{
			Arn:  awsSdk.String("arn:aws:iam::123456789012:role/" + roleName),
			Tags: []iamTypes.Tag{ownershipTag("other-namespace/other-role-config")},
		}, nil
	}).AnyTimes()

	// Neither tagging nor role creation may happen: no AddRoleTag expectation is registered, so
	// gomock fails the test if the reconciler tries to take ownership of a foreign role.

	rt := rosacli.NewRuntime()
	rt.AWSClient = mockAWSClient
	rt.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-owned-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosarole-owned-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
		},
	}
	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		runtimeFactory: makeRuntimeFactory(rt),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}}

	g.Eventually(func(g Gomega) {
		// A conflict is permanent rather than transient, so it is surfaced on the condition
		// instead of being returned as a reconcile error.
		res, errReconcile := reconciler.Reconcile(ctx, req)
		g.Expect(errReconcile).ToNot(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(defaultRequeueInterval))

		updatedRoleConfig := &expinfrav1.ROSARoleConfig{}
		g.Expect(reconciler.Client.Get(ctx, req.NamespacedName, updatedRoleConfig)).To(Succeed())

		readyCondition := v1beta1conditions.Get(updatedRoleConfig, expinfrav1.RosaRoleConfigReadyCondition)
		g.Expect(readyCondition).ToNot(BeNil())
		g.Expect(readyCondition.Status).To(Equal(corev1.ConditionFalse))
		g.Expect(readyCondition.Reason).To(Equal(expinfrav1.RosaRoleConfigOwnershipConflictReason))
		g.Expect(readyCondition.Message).To(Equal(caparosa.ROSARoleConfigOwnershipConflictMessage))

		// The owning ROSARoleConfig named by the tag must not be disclosed on the CR.
		g.Expect(readyCondition.Message).ToNot(ContainSubstring("other-namespace/other-role-config"))

		// No ARN is adopted from a role owned by another ROSARoleConfig.
		g.Expect(updatedRoleConfig.Status.AccountRolesRef).To(Equal(expinfrav1.AccountRolesRef{}))
		g.Expect(updatedRoleConfig.Status.OperatorRolesRef).To(Equal(rosacontrolplanev1.AWSRolesRef{}))
	}).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigReconcileDeleteOwnedByAnotherRoleConfig verifies that deleting a
// ROSARoleConfig whose IAM roles are owned by a different ROSARoleConfig removes the CR without
// deleting any AWS resource.
func TestROSARoleConfigReconcileDeleteOwnedByAnotherRoleConfig(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	testID := generateTestID()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockAWSClient := aws.NewMockClient(mockCtrl)
	mockAWSClient.EXPECT().GetRoleByName(gomock.Any()).DoAndReturn(func(roleName string) (iamTypes.Role, error) {
		return iamTypes.Role{
			Arn:  awsSdk.String("arn:aws:iam::123456789012:role/" + roleName),
			Tags: []iamTypes.Tag{ownershipTag("other-namespace/other-role-config")},
		}, nil
	}).AnyTimes()

	// No DeleteAccountRole / DeleteOperatorRole / DeleteOpenIDConnectProvider expectations are
	// registered: gomock fails the test if the reconciler tries to delete a foreign AWS resource.

	rt := rosacli.NewRuntime()
	rt.AWSClient = mockAWSClient
	rt.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-owned-del-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosarole-owned-del-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
		},
		// No OIDC resources were ever created, so there is nothing of this ROSARoleConfig's own
		// left to clean up.
	}
	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	recorder := record.NewFakeRecorder(10)
	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		Recorder:       recorder,
		runtimeFactory: makeRuntimeFactory(rt),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}}

	g.Expect(reconciler.Client.Delete(ctx, rosaRoleConfig)).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
		g.Expect(got.DeletionTimestamp).ToNot(BeNil())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	_, errReconcile := reconciler.Reconcile(ctx, req)
	g.Expect(errReconcile).ToNot(HaveOccurred())

	// The preserved roles are reported as an event, which outlives the deleted CR, rather than on
	// a ready condition that disappears with it.
	g.Expect(recorder.Events).To(Receive(And(
		ContainSubstring(expinfrav1.RosaRoleConfigOwnershipConflictReason),
		ContainSubstring("Preserved IAM roles owned by another ROSARoleConfig"),
	)))

	// The CR itself is removed even though no AWS resource was deleted.
	g.Eventually(func(g Gomega) {
		deleted := &expinfrav1.ROSARoleConfig{}
		if err := reconciler.Client.Get(ctx, req.NamespacedName, deleted); err != nil {
			return // Object fully deleted — desired state.
		}
		g.Expect(deleted.Finalizers).To(BeEmpty(), "Finalizers should be removed even when AWS resources are left in place")
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigReconcileDeleteForeignOperatorRolesOnly covers the mixed-ownership case: a
// ROSARoleConfig whose operator role prefix is owned by a different ROSARoleConfig, but whose
// account roles and managed OIDC resources are its own. Deleting it must preserve the foreign
// operator roles while still cleaning up everything it does own, so nothing is orphaned.
func TestROSARoleConfigReconcileDeleteForeignOperatorRolesOnly(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	testID := generateTestID()

	ssoServer := ocmsdk.MakeTCPServer()
	apiServer := ocmsdk.MakeTCPServer()
	defer ssoServer.Close()
	defer apiServer.Close()
	apiServer.SetAllowUnhandledRequests(true)
	apiServer.SetUnhandledRequestStatusCode(http.StatusInternalServerError)

	accessToken := ocmsdk.MakeTokenString("Bearer", 15*time.Minute)
	ssoServer.AppendHandlers(ocmsdk.RespondWithAccessToken(accessToken))

	ocmLogger, err := ocmlogging.NewGoLoggerBuilder().Debug(false).Build()
	g.Expect(err).ToNot(HaveOccurred())
	connection, err := sdk.NewConnectionBuilder().
		Logger(ocmLogger).
		Tokens(accessToken).
		URL(apiServer.URL()).
		Build()
	g.Expect(err).To(BeNil())
	ocmClient := ocm.NewClientWithConnection(connection)

	// GetOidcConfig, then GetAllClusters for HasAClusterUsingOidcProvider.
	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/oidc_configs/test-oidc-id",
		ocmsdk.RespondWithJSON(http.StatusOK, `{"id": "test-oidc-id", "issuer_url": "https://test.oidc.url"}`))
	apiServer.RouteToHandler("DELETE", "/api/clusters_mgmt/v1/oidc_configs/test-oidc-id",
		ocmsdk.RespondWithJSON(http.StatusOK, `{}`))
	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/clusters",
		ocmsdk.RespondWithJSON(http.StatusOK, `{"items": []}`))

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-mixed-del-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	roleConfigName := fmt.Sprintf("test-rosarole-mixed-del-%s", testID)
	owner := fmt.Sprintf("%s/%s", ns.Name, roleConfigName)

	// Account roles (prefix "bbbb") belong to this ROSARoleConfig; operator roles (prefix "aaaa")
	// are owned by another one.
	mockAWSClient := aws.NewMockClient(mockCtrl)
	mockAWSClient.EXPECT().GetRoleByName(gomock.Any()).DoAndReturn(func(roleName string) (iamTypes.Role, error) {
		tagOwner := owner
		if strings.HasPrefix(roleName, "aaaa") {
			tagOwner = "other-namespace/other-role-config"
		}
		return iamTypes.Role{
			Arn:  awsSdk.String("arn:aws:iam::123456789012:role/" + roleName),
			Tags: []iamTypes.Tag{ownershipTag(tagOwner)},
		}, nil
	}).AnyTimes()

	// Only this ROSARoleConfig's own account roles may be deleted.
	var deletedAccountRoles []string
	mockAWSClient.EXPECT().DeleteAccountRole(gomock.Any(), "bbbb", true, false).DoAndReturn(
		func(roleName string, _ string, _ bool, _ bool) error {
			deletedAccountRoles = append(deletedAccountRoles, roleName)
			return nil
		}).AnyTimes()

	// Its managed OIDC provider is its own and must still be cleaned up.
	oidcProviderDeleted := false
	mockAWSClient.EXPECT().DeleteOpenIDConnectProvider("arn:aws:iam::123456789012:oidc-provider/test-oidc-id").DoAndReturn(
		func(_ string) error {
			oidcProviderDeleted = true
			return nil
		}).Times(1)

	// No DeleteOperatorRole expectation: gomock fails the test if a foreign operator role is
	// deleted. HasAClusterUsingOperatorRolesPrefix must not be reached either.
	mockAWSClient.EXPECT().GetCreator().Return(&aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}, nil).AnyTimes()

	rt := rosacli.NewRuntime()
	rt.OCMClient = ocmClient
	rt.AWSClient = mockAWSClient
	rt.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       roleConfigName,
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "bbbb",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "aaaa",
			},
			OidcProviderType: expinfrav1.Managed,
		},
	}
	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	// Status is a subresource, so it has to be written separately from the create above.
	rosaRoleConfig.Status = expinfrav1.ROSARoleConfigStatus{
		OIDCID:          "test-oidc-id",
		OIDCProviderARN: "arn:aws:iam::123456789012:oidc-provider/test-oidc-id",
	}
	g.Expect(testEnv.Client.Status().Update(ctx, rosaRoleConfig)).To(Succeed())

	recorder := record.NewFakeRecorder(10)
	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		Recorder:       recorder,
		runtimeFactory: makeRuntimeFactory(rt),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}}

	// Wait for the cache to serve the OIDC status before deleting, otherwise the reconciler would
	// see an empty status and skip the OIDC cleanup this test is asserting on.
	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
		g.Expect(got.Status.OIDCID).To(Equal("test-oidc-id"))
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	g.Expect(reconciler.Client.Delete(ctx, rosaRoleConfig)).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
		g.Expect(got.DeletionTimestamp).ToNot(BeNil())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	_, errReconcile := reconciler.Reconcile(ctx, req)
	g.Expect(errReconcile).ToNot(HaveOccurred())

	// This ROSARoleConfig's own resources are gone...
	g.Expect(deletedAccountRoles).To(ConsistOf(accountRoleNames("bbbb")))
	g.Expect(oidcProviderDeleted).To(BeTrue(), "the OIDC provider this ROSARoleConfig created must be deleted")

	// ...the foreign operator roles are reported as an event rather than on a ready condition
	// that would vanish along with the CR...
	g.Expect(recorder.Events).To(Receive(And(
		ContainSubstring(expinfrav1.RosaRoleConfigOwnershipConflictReason),
		ContainSubstring("aaaa"),
	)))

	// ...and only then is the CR allowed to go away.
	g.Eventually(func(g Gomega) {
		deleted := &expinfrav1.ROSARoleConfig{}
		if err := reconciler.Client.Get(ctx, req.NamespacedName, deleted); err != nil {
			return // Object fully deleted — desired state.
		}
		g.Expect(deleted.Finalizers).To(BeEmpty())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigReconcileDeleteMissingRoles covers deleting a ROSARoleConfig whose IAM roles
// are already gone from AWS. Such roles must not be handed to the delete calls: rosa's
// DeleteAccountRole surfaces NoSuchEntity for a role that no longer exists and deleteAccountRoles
// aggregates every error it sees, which would leave the finalizer stuck forever.
func TestROSARoleConfigReconcileDeleteMissingRoles(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	testID := generateTestID()

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockAWSClient := aws.NewMockClient(mockCtrl)
	mockAWSClient.EXPECT().GetRoleByName(gomock.Any()).DoAndReturn(func(roleName string) (iamTypes.Role, error) {
		return iamTypes.Role{}, &iamTypes.NoSuchEntityException{
			Message: awsSdk.String(fmt.Sprintf("Role %s not found", roleName)),
		}
	}).AnyTimes()

	// AWS behaves the same way for the delete calls, so reaching them at all wedges the finalizer.
	deleteAttempts := 0
	mockAWSClient.EXPECT().DeleteAccountRole(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(roleName string, _ string, _ bool, _ bool) error {
			deleteAttempts++
			return &iamTypes.NoSuchEntityException{Message: awsSdk.String(fmt.Sprintf("Role %s not found", roleName))}
		}).AnyTimes()
	mockAWSClient.EXPECT().DeleteOperatorRole(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(roleName string, _ bool, _ bool) (map[string]bool, error) {
			deleteAttempts++
			return nil, &iamTypes.NoSuchEntityException{Message: awsSdk.String(fmt.Sprintf("Role %s not found", roleName))}
		}).AnyTimes()

	mockAWSClient.EXPECT().GetCreator().Return(&aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}, nil).AnyTimes()

	rt := rosacli.NewRuntime()
	rt.AWSClient = mockAWSClient
	rt.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-gone-del-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosarole-gone-del-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "gone",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "gone",
			},
			OidcProviderType: expinfrav1.Managed,
		},
		// No OIDC resources were recorded in status, so deleteOIDC has nothing to do either.
	}
	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	recorder := record.NewFakeRecorder(10)
	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		Recorder:       recorder,
		runtimeFactory: makeRuntimeFactory(rt),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}}

	g.Expect(reconciler.Client.Delete(ctx, rosaRoleConfig)).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
		g.Expect(got.DeletionTimestamp).ToNot(BeNil())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	_, errReconcile := reconciler.Reconcile(ctx, req)
	g.Expect(errReconcile).ToNot(HaveOccurred())

	g.Expect(deleteAttempts).To(BeZero(), "roles that no longer exist must not be passed to the delete calls")

	// Nothing was preserved, so no ownership conflict is reported.
	g.Expect(recorder.Events).ToNot(Receive())

	g.Eventually(func(g Gomega) {
		deleted := &expinfrav1.ROSARoleConfig{}
		if err := reconciler.Client.Get(ctx, req.NamespacedName, deleted); err != nil {
			return // Object fully deleted — desired state.
		}
		g.Expect(deleted.Finalizers).To(BeEmpty(), "deletion must complete when the IAM roles are already gone")
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigRoleNamesMatchLookups pins the role sets that reconciliation tags and
// deletion sweeps. Both are now derived from one lookup table per role kind, so this test fails
// loudly if a suffix is added, renamed or dropped without the change being intended.
func TestROSARoleConfigRoleNamesMatchLookups(t *testing.T) {
	g := NewWithT(t)

	g.Expect(operatorRoleNames("pfx")).To(Equal([]string{
		"pfx" + expinfrav1.IngressOperatorARNSuffix,
		"pfx" + expinfrav1.ImageRegistryARNSuffix,
		"pfx" + expinfrav1.StorageARNSuffix,
		"pfx" + expinfrav1.NetworkARNSuffix,
		"pfx" + expinfrav1.KubeCloudControllerARNSuffix,
		"pfx" + expinfrav1.NodePoolManagementARNSuffix,
		"pfx" + expinfrav1.ControlPlaneOperatorARNSuffix,
		"pfx" + expinfrav1.KMSProviderARNSuffix,
	}))

	g.Expect(accountRoleNames("pfx")).To(Equal([]string{
		"pfx" + expinfrav1.HCPROSAInstallerRole,
		"pfx" + expinfrav1.HCPROSASupportRole,
		"pfx" + expinfrav1.HCPROSAWorkerRole,
	}))

	// Every lookup must target a distinct role and a distinct destination field, otherwise one
	// role's ARN would silently overwrite another's.
	operatorRef := rosacontrolplanev1.AWSRolesRef{}
	assertLookupsAreDistinct(g, operatorRoleLookups("pfx", &operatorRef))

	accountRef := expinfrav1.AccountRolesRef{}
	assertLookupsAreDistinct(g, accountRoleLookups("pfx", &accountRef))
}

// assertLookupsAreDistinct checks that no role name and no ARN destination is repeated. The maps
// are read directly rather than through HaveKey, which compares pointers by pointed-to value and
// would treat every empty ARN field as the same key.
func assertLookupsAreDistinct(g Gomega, lookups []roleNameLookup) {
	names := map[string]bool{}
	dests := map[*string]bool{}
	for _, lk := range lookups {
		g.Expect(names[lk.name]).To(BeFalse(), "duplicate role name %q", lk.name)
		g.Expect(dests[lk.dest]).To(BeFalse(), "duplicate ARN destination for role %q", lk.name)
		names[lk.name] = true
		dests[lk.dest] = true
	}
}

// fakeSTSAssumeRoleResponse returns valid STS AssumeRole XML for the fake STS httptest server.
func fakeSTSAssumeRoleResponse(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIAIOSFODNN7EXAMPLE</AccessKeyId>
      <SecretAccessKey>wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY</SecretAccessKey>
      <SessionToken>AQoXnyc4MCrrlandlJKwBQ==</SessionToken>
      <Expiration>2030-01-01T00:00:00Z</Expiration>
    </Credentials>
    <AssumedRoleUser>
      <Arn>arn:aws:sts::123456789012:assumed-role/fake-rosa-role/test</Arn>
      <AssumedRoleId>ARO123EXAMPLE123:test</AssumedRoleId>
    </AssumedRoleUser>
  </AssumeRoleResult>
  <ResponseMetadata>
    <RequestId>12345678-1234-1234-1234-123456789012</RequestId>
  </ResponseMetadata>
</AssumeRoleResponse>`)
}

// TestROSARoleConfigReconcilerWithRoleIdentity verifies that ROSARoleConfigReconciler can
// create its scope (resolving credentials) when the ROSARoleConfig's IdentityRef points
// to an AWSClusterRoleIdentity backed by a fake IAM role.
//
// The fake STS server satisfies the AssumeRole call that happens during scope creation.
// The runtimeFactory is used as a canary: if it is called, scope creation (including
// credential resolution via AWSClusterRoleIdentity) succeeded.
func TestROSARoleConfigReconcilerWithRoleIdentity(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	// Start a local STS server that returns fake AssumeRole credentials.
	stsServer := httptest.NewServer(http.HandlerFunc(fakeSTSAssumeRoleResponse))
	defer stsServer.Close()

	// Point the AWS SDK at the fake STS server and supply dummy source credentials so
	// config.LoadDefaultConfig has something to work with when building the STS client.
	t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "fake-access-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fake-secret-access-key")
	t.Setenv("AWS_REGION", "us-east-1")

	testID := generateTestID()

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-roleident-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	// AWSClusterControllerIdentity is the source for the role identity.
	// The webhook requires sourceIdentityRef to be non-nil, so we use the controller
	// identity as a source — it returns no providers of its own, causing the role
	// provider to fall back to the env-var credentials when calling STS.
	controllerIdentity := &infrav1.AWSClusterControllerIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
		Spec: infrav1.AWSClusterControllerIdentitySpec{
			AWSClusterIdentitySpec: infrav1.AWSClusterIdentitySpec{
				AllowedNamespaces: &infrav1.AllowedNamespaces{},
			},
		},
	}
	createObject(g, controllerIdentity, ns.Name)
	defer cleanupObject(g, controllerIdentity)

	// AWSClusterRoleIdentity with a fake IAM role ARN — AllowedNamespaces is empty,
	// meaning every namespace may use this identity.
	roleIdentity := &infrav1.AWSClusterRoleIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("fake-role-identity-%s", testID),
		},
		Spec: infrav1.AWSClusterRoleIdentitySpec{
			AWSRoleSpec: infrav1.AWSRoleSpec{
				RoleArn:     fmt.Sprintf("arn:aws:iam::123456789012:role/fake-rosa-role-%s", testID),
				SessionName: "test-session",
			},
			AWSClusterIdentitySpec: infrav1.AWSClusterIdentitySpec{
				AllowedNamespaces: &infrav1.AllowedNamespaces{},
			},
			SourceIdentityRef: &infrav1.AWSIdentityReference{
				Name: controllerIdentity.Name,
				Kind: infrav1.ControllerIdentityKind,
			},
		},
	}
	roleIdentity.SetGroupVersionKind(infrav1.GroupVersion.WithKind("AWSClusterRoleIdentity"))
	createObject(g, roleIdentity, ns.Name)
	defer cleanupObject(g, roleIdentity)

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-role-config-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
			IdentityRef: &infrav1.AWSIdentityReference{
				Name: roleIdentity.Name,
				Kind: infrav1.ClusterRoleIdentityKind,
			},
		},
	}
	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	runtimeCalled := false
	reconciler := &ROSARoleConfigReconciler{
		Client: testEnv.Client,
		// runtimeFactory acts as a canary: if it is invoked, scope creation (and
		// therefore AWSClusterRoleIdentity credential resolution) succeeded.
		runtimeFactory: func(_ context.Context, _ *scope.RosaRoleConfigScope) (*rosacli.Runtime, error) {
			runtimeCalled = true
			return nil, fmt.Errorf("sentinel: runtimeFactory reached after role-identity scope creation")
		},
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace},
	}

	g.Eventually(func(g Gomega) {
		_, errReconcile := reconciler.Reconcile(ctx, req)

		// The reconciler must have advanced past scope creation and reached runtimeFactory.
		// A "failed to create rosaroleconfig scope" error here would mean credential
		// resolution via AWSClusterRoleIdentity failed.
		g.Expect(errReconcile).To(HaveOccurred())
		g.Expect(errReconcile.Error()).To(ContainSubstring("failed to set up runtime"))
		g.Expect(errReconcile.Error()).NotTo(ContainSubstring("failed to create rosaroleconfig scope"))
		g.Expect(runtimeCalled).To(BeTrue())
	}).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigReconcilerWithRoleIdentityNamespaceNotAllowed verifies that when the
// AWSClusterRoleIdentity's AllowedNamespaces does not include the ROSARoleConfig's namespace,
// scope creation fails with a credential error and the runtimeFactory is never called.
func TestROSARoleConfigReconcilerWithRoleIdentityNamespaceNotAllowed(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)
	ctx := context.TODO()

	stsServer := httptest.NewServer(http.HandlerFunc(fakeSTSAssumeRoleResponse))
	defer stsServer.Close()

	t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "fake-access-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fake-secret-access-key")
	t.Setenv("AWS_REGION", "us-east-1")

	testID := generateTestID()

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-roleident-denied-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	controllerIdentity := &infrav1.AWSClusterControllerIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name: "default",
		},
		Spec: infrav1.AWSClusterControllerIdentitySpec{
			AWSClusterIdentitySpec: infrav1.AWSClusterIdentitySpec{
				AllowedNamespaces: &infrav1.AllowedNamespaces{},
			},
		},
	}
	createObject(g, controllerIdentity, ns.Name)
	defer cleanupObject(g, controllerIdentity)

	// AllowedNamespaces lists only "other-namespace", so ns.Name is not permitted.
	roleIdentity := &infrav1.AWSClusterRoleIdentity{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("restricted-role-identity-%s", testID),
		},
		Spec: infrav1.AWSClusterRoleIdentitySpec{
			AWSRoleSpec: infrav1.AWSRoleSpec{
				RoleArn:     fmt.Sprintf("arn:aws:iam::123456789012:role/restricted-rosa-role-%s", testID),
				SessionName: "test-session",
			},
			AWSClusterIdentitySpec: infrav1.AWSClusterIdentitySpec{
				AllowedNamespaces: &infrav1.AllowedNamespaces{
					NamespaceList: []string{"other-namespace"},
				},
			},
			SourceIdentityRef: &infrav1.AWSIdentityReference{
				Name: controllerIdentity.Name,
				Kind: infrav1.ControllerIdentityKind,
			},
		},
	}
	roleIdentity.SetGroupVersionKind(infrav1.GroupVersion.WithKind("AWSClusterRoleIdentity"))
	createObject(g, roleIdentity, ns.Name)
	defer cleanupObject(g, roleIdentity)

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-role-config-denied-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:  "test",
				Version: "4.15.0",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{Prefix: "test"},
			OidcProviderType:   expinfrav1.Managed,
			IdentityRef: &infrav1.AWSIdentityReference{
				Name: roleIdentity.Name,
				Kind: infrav1.ClusterRoleIdentityKind,
			},
		},
	}
	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	runtimeCalled := false
	reconciler := &ROSARoleConfigReconciler{
		Client: testEnv.Client,
		runtimeFactory: func(_ context.Context, _ *scope.RosaRoleConfigScope) (*rosacli.Runtime, error) {
			runtimeCalled = true
			return nil, nil
		},
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace},
	}

	// Wait for the cache to sync all created objects before reconciling.
	g.Eventually(func(g Gomega) {
		got := &expinfrav1.ROSARoleConfig{}
		g.Expect(testEnv.Client.Get(ctx, req.NamespacedName, got)).To(Succeed())
	}).WithTimeout(10 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

	_, errReconcile := reconciler.Reconcile(ctx, req)

	// Scope creation must fail because the namespace is not in AllowedNamespaces.
	g.Expect(errReconcile).To(HaveOccurred())
	g.Expect(errReconcile.Error()).To(ContainSubstring("failed to create rosaroleconfig scope"))
	g.Expect(runtimeCalled).To(BeFalse())
}

func TestROSARoleConfigReconcileExistWithTrustPolicyExternalID(t *testing.T) {
	RegisterTestingT(t)
	g := NewWithT(t)

	testID := generateTestID()

	ssoServer := ocmsdk.MakeTCPServer()
	apiServer := ocmsdk.MakeTCPServer()
	defer ssoServer.Close()
	defer apiServer.Close()
	apiServer.SetAllowUnhandledRequests(true)
	apiServer.SetUnhandledRequestStatusCode(http.StatusInternalServerError)
	ctx := context.TODO()

	accessToken := ocmsdk.MakeTokenString("Bearer", 15*time.Minute)
	ssoServer.AppendHandlers(
		ocmsdk.RespondWithAccessToken(accessToken),
	)
	logger, err := ocmlogging.NewGoLoggerBuilder().
		Debug(false).
		Build()
	Expect(err).ToNot(HaveOccurred())
	connection, err := sdk.NewConnectionBuilder().
		Logger(logger).
		Tokens(accessToken).
		URL(apiServer.URL()).
		Build()
	Expect(err).To(BeNil())
	ocmClient := ocm.NewClientWithConnection(connection)

	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	mockAWSClient := aws.NewMockClient(mockCtrl)
	mockAWSClient.EXPECT().HasManagedPolicies(gomock.Any()).Return(false, nil).AnyTimes()
	mockAWSClient.EXPECT().HasHostedCPPolicies(gomock.Any()).Return(true, nil).AnyTimes()

	mockAWSClient.EXPECT().GetRoleByName("test-HCP-ROSA-Installer-Role").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-HCP-ROSA-Installer-Role")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-HCP-ROSA-Support-Role").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-HCP-ROSA-Support-Role")}, nil).AnyTimes()
	mockAWSClient.EXPECT().GetRoleByName("test-HCP-ROSA-Worker-Role").Return(
		iamTypes.Role{Arn: awsSdk.String("arn:aws:iam::123456789012:role/test-HCP-ROSA-Worker-Role")}, nil).AnyTimes()

	mockAWSClient.EXPECT().AddRoleTag(gomock.Any(), caparosa.ROSARoleConfigTagKey, gomock.Any()).Return(nil).AnyTimes()

	mockAWSClient.EXPECT().GetCreator().Return(&aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}, nil).AnyTimes()

	r := rosacli.NewRuntime()
	r.OCMClient = ocmClient
	r.AWSClient = mockAWSClient
	r.Creator = &aws.Creator{
		ARN:       "arn:aws:iam::123456789012:user/test-user",
		AccountID: "123456789012",
		IsSTS:     false,
	}

	// Mock OCM API calls in order: initial call, GetOidcConfig, GetAllClusters, GetAllCredRequests, HasAClusterUsingOperatorRolesPrefix
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(http.StatusOK, ""),
	)
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(http.StatusOK, `{"id": "test-existing-oidc-id", "issuer_url": "https://test.existing.oidc.url"}`),
	)
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(http.StatusOK, `{"items": []}`),
	)
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(http.StatusOK, `{}`),
	)
	apiServer.AppendHandlers(
		ocmsdk.RespondWithJSON(http.StatusOK, `false`),
	)

	apiServer.RouteToHandler("GET", "/api/clusters_mgmt/v1/oidc_configs/test-existing-oidc-id",
		ocmsdk.RespondWithJSON(http.StatusOK, `{"id": "test-existing-oidc-id", "issuer_url": "https://test.existing.oidc.url"}`),
	)

	ns, err := testEnv.CreateNamespace(ctx, fmt.Sprintf("test-ns-extid-%s", testID))
	g.Expect(err).ToNot(HaveOccurred())

	rosaRoleConfig := &expinfrav1.ROSARoleConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       fmt.Sprintf("test-rosarole-extid-%s", testID),
			Namespace:  ns.Name,
			Finalizers: []string{expinfrav1.RosaRoleConfigFinalizer},
		},
		Spec: expinfrav1.ROSARoleConfigSpec{
			AccountRoleConfig: expinfrav1.AccountRoleConfig{
				Prefix:                "test",
				Version:               "4.15.0",
				TrustPolicyExternalID: "223B9588-36A5-ECA4-BE8D-7C673B77CEC1",
			},
			OperatorRoleConfig: expinfrav1.OperatorRoleConfig{
				Prefix: "test",
			},
			OidcProviderType: expinfrav1.Managed,
		},
		Status: expinfrav1.ROSARoleConfigStatus{
			OIDCID: "test-existing-oidc-id",
		},
	}

	createObject(g, rosaRoleConfig, ns.Name)
	defer cleanupObject(g, rosaRoleConfig)

	reconciler := &ROSARoleConfigReconciler{
		Client:         testEnv.Client,
		runtimeFactory: makeRuntimeFactory(r),
	}

	req := ctrl.Request{}
	req.NamespacedName = types.NamespacedName{Name: rosaRoleConfig.Name, Namespace: rosaRoleConfig.Namespace}

	g.Eventually(func(g Gomega) {
		_, errReconcile := reconciler.Reconcile(ctx, req)
		// Trust policy application requires real IAM access which is unavailable in envtest.
		// The reconciliation will fail at that step, but account roles should still be populated
		// and the spec field preserved.
		g.Expect(errReconcile).To(HaveOccurred())
		g.Expect(errReconcile.Error()).To(ContainSubstring("trust policy external ID"))

		updatedRoleConfig := &expinfrav1.ROSARoleConfig{}
		g.Expect(reconciler.Client.Get(ctx, req.NamespacedName, updatedRoleConfig)).ToNot(HaveOccurred())

		g.Expect(updatedRoleConfig.Status.AccountRolesRef.InstallerRoleARN).To(Equal("arn:aws:iam::123456789012:role/test-HCP-ROSA-Installer-Role"))
		g.Expect(updatedRoleConfig.Status.AccountRolesRef.SupportRoleARN).To(Equal("arn:aws:iam::123456789012:role/test-HCP-ROSA-Support-Role"))
		g.Expect(updatedRoleConfig.Status.AccountRolesRef.WorkerRoleARN).To(Equal("arn:aws:iam::123456789012:role/test-HCP-ROSA-Worker-Role"))

		// TrustPolicyExternalID on spec is preserved
		g.Expect(updatedRoleConfig.Spec.AccountRoleConfig.TrustPolicyExternalID).To(Equal("223B9588-36A5-ECA4-BE8D-7C673B77CEC1"))

		readyCondition := v1beta1conditions.Get(updatedRoleConfig, expinfrav1.RosaRoleConfigReadyCondition)
		g.Expect(readyCondition).ToNot(BeNil())
		g.Expect(readyCondition.Status).To(Equal(corev1.ConditionFalse))
		g.Expect(readyCondition.Reason).To(Equal(expinfrav1.RosaRoleConfigReconciliationFailedReason))
	}).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())
}

// TestROSARoleConfigUpdatePredicate verifies that the WithEventFilter predicate in
// SetupWithManager drops Update events whose only differences are in .Status or
// .ResourceVersion, and passes through events that carry real spec changes.
func TestROSARoleConfigUpdatePredicate(t *testing.T) {
	pred := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRC, ok := e.ObjectOld.(*expinfrav1.ROSARoleConfig)
			if !ok {
				return true
			}
			newRC, ok := e.ObjectNew.(*expinfrav1.ROSARoleConfig)
			if !ok {
				return true
			}
			oldRC = oldRC.DeepCopy()
			newRC = newRC.DeepCopy()
			oldRC.Status = expinfrav1.ROSARoleConfigStatus{}
			newRC.Status = expinfrav1.ROSARoleConfigStatus{}
			oldRC.ObjectMeta.ResourceVersion = ""
			newRC.ObjectMeta.ResourceVersion = ""
			return !cmp.Equal(oldRC, newRC)
		},
	}

	base := func() *expinfrav1.ROSARoleConfig {
		return &expinfrav1.ROSARoleConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:            "test-role-config",
				Namespace:       "default",
				ResourceVersion: "1",
			},
			Spec: expinfrav1.ROSARoleConfigSpec{
				AccountRoleConfig: expinfrav1.AccountRoleConfig{
					Prefix:  "test",
					Version: "4.15.0",
				},
			},
		}
	}

	tests := []struct {
		name        string
		old         *expinfrav1.ROSARoleConfig
		new         *expinfrav1.ROSARoleConfig
		wantProcess bool
	}{
		{
			name: "status-only change is filtered out",
			old:  base(),
			new: func() *expinfrav1.ROSARoleConfig {
				p := base()
				p.Status.OIDCID = "test-oidc-id"
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: false,
		},
		{
			name: "resource-version-only change is filtered out",
			old:  base(),
			new: func() *expinfrav1.ROSARoleConfig {
				p := base()
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: false,
		},
		{
			name: "spec change passes through",
			old:  base(),
			new: func() *expinfrav1.ROSARoleConfig {
				p := base()
				p.Spec.AccountRoleConfig.Prefix = "updated"
				p.ResourceVersion = "2"
				return p
			}(),
			wantProcess: true,
		},
		{
			name: "spec change with simultaneous status change passes through",
			old:  base(),
			new: func() *expinfrav1.ROSARoleConfig {
				p := base()
				p.Spec.AccountRoleConfig.Prefix = "updated"
				p.Status.OIDCID = "test-oidc-id"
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
