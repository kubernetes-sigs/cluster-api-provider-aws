# Creating a ROSA HCP cluster

## Prerequisites

1. Install the required tools and set up the prerequisite infrastructure using the [ROSA Setup guide](https://docs.aws.amazon.com/rosa/latest/userguide/set-up.html).


2. Export the following: 
    ```shell
    export EXP_ROSA=true
    export EXP_MACHINE_POOL=true
    ```
   
3. Create a management cluster using the [Quick Start Guide.](https://cluster-api-aws.sigs.k8s.io/quick-start)

## IAM Role Configuration

**Note:** This step is only required when using a ROSA HCP or OCP cluster as the management cluster.

Configure the IAM role authentication for the CAPA controller following the directions [here](specify-management-iam-role.md).

## Authentication

The CAPA controller requires service account credentials to provision ROSA HCP clusters.

**Note:** If you already have a service account, you can skip these steps.

1. Create a service account by visiting [https://console.redhat.com/iam/service-accounts](https://console.redhat.com/iam/service-accounts).
2. For every newly created service account, make sure to activate the account using the [ROSA command line tool](https://github.com/openshift/rosa).
   First, log in using your newly created service account:
    ```shell
    rosa login --client-id ... --client-secret ...
    ```
3. Then activate your service account:
    ```shell
    rosa whoami
    ```

## Permissions


1. Create a new kubernetes secret with the service account credentials to be referenced later by the `ROSAControlPlane`

    ```shell
    kubectl create secret generic rosa-creds-secret \
      --from-literal=ocmClientID='....' \
      --from-literal=ocmClientSecret='eyJhbGciOiJIUzI1NiIsI....' \
      --from-literal=ocmApiUrl='https://api.openshift.com'
    ```

    **Note:** The secret must be created in the same namespace where your ROSA resources will be deployed. Alternatively, to consume the secret without the need to reference it from your `ROSAControlPlane`, name your secret `rosa-creds-secret` and create it in the CAPA manager namespace (usually `capa-system`)

    ```shell
    kubectl -n capa-system create secret generic rosa-creds-secret \
      --from-literal=ocmClientID='....' \
      --from-literal=ocmClientSecret='eyJhbGciOiJIUzI1NiIsI....' \
      --from-literal=ocmApiUrl='https://api.openshift.com'
    ```


## Creating the cluster

1. Prepare the environment:
    ```bash
    export OPENSHIFT_VERSION="4.20.11"  # check available versions with: rosa list versions --hosted-cp
    export AWS_REGION="us-west-2"
    export AWS_AVAILABILITY_ZONE="us-west-2a"
    export AWS_ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
    export AWS_CREATOR_ARN=$(aws sts get-caller-identity --query Arn --output text)
    ```

1. Create the `ROSARoleConfig` and `ROSANetwork` resources.

    The `ROSARoleConfig` automates the creation of the AWS IAM resources required by ROSA HCP clusters:
    - **Account roles**: Installer, Support, and Worker IAM roles (e.g. `<prefix>-HCP-ROSA-Installer-Role`)
    - **Operator roles**: IAM roles for cluster operators including ingress, image registry, storage, network, kube cloud controller, node pool management, control plane operator, and KMS provider
    - **OIDC provider**: A managed OpenID Connect provider used for operator role authentication

    The `ROSANetwork` automates the creation of the VPC networking infrastructure via an AWS CloudFormation stack, including:

    - A VPC with the specified CIDR block
    - Public and private subnet pairs for each availability zone
    - Associated networking resources (internet gateway, NAT gateways, route tables)

    **Note:** The `prefix` field has a maximum length of 4 characters.

    Every account role, operator role and managed OIDC identity provider a `ROSARoleConfig` creates or adopts is tagged `rosa-role-config: <namespace>/<name>`, naming the `ROSARoleConfig` that owns it. An unmanaged OIDC provider is supplied by you and shared by design, so it is never tagged. A `ROSAOCMRoleConfig` is tracked the same way, through a `rosa-ocm-role-config` tag holding its name.

    Each pass starts by reading those resources without changing anything. Ownership is decided for three sets as a whole — the account roles of a prefix, the operator roles of a prefix, and the OIDC provider — so a single role carrying the tag of a *different* resource puts its entire set in conflict. When that happens, everything found is still reported in the status and the resource still becomes ready — the roles exist, so anything referring to them can proceed — but the pass stops there: nothing is created, modified or tagged, including the sets that are not themselves in conflict. The clash is reported on a separate `OwnershipConflict` condition, which names each affected set along with the resource that settled it, and disappears once the conflict does:

    ```shell
    kubectl get rosaroleconfig role-config -n capa-system -o jsonpath='{.status.conditions[?(@.type=="OwnershipConflict")]}'
    ```

    Deleting a resource while this condition stands removes the custom resource only: every AWS resource is left exactly as it is, and the roles and OIDC provider that were preserved are recorded in a Kubernetes event on the way out.

    A `ROSAOCMRoleConfig` is the one case that does not become ready on a conflict: if the role it found belongs to another resource *and* is not linked to the organization, linking it would mean completing and modifying a role this resource does not own, so it stops and reports `ROSAOCMRoleConfigReady=False` with reason `OwnershipConflict`. When the role is already linked, the organization is pointing at it as intended and the resource is ready.

    **Note:** Ownership is identified by namespace and name only, so it distinguishes `ROSARoleConfig` resources *within one management cluster*. Two management clusters that apply the same manifest against the same AWS account compute the same owner value, and each will accept the other's roles as its own. Do not share an AWS account and role prefix between management clusters, or give the `ROSARoleConfig` a distinct namespace or name on each one.

    Optionally, you can set `trustPolicyExternalID` in `accountRoleConfig` to embed an `sts:ExternalId` condition in the installer and support role trust policies. This adds an additional layer of cross-account protection when OCM assumes those roles.

    ```shell
    cat <<EOF > rosa-role-network.yaml
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: ROSARoleConfig
    metadata:
      name: "role-config"
      namespace: "capa-system"
    spec:
      accountRoleConfig:
        prefix: "rosa"
        version: "4.20.11"
       # trustPolicyExternalID: "my-external-id"   optional 
      operatorRoleConfig:
        prefix: "rosa"
      credentialsSecretRef:
        name: rosa-creds-secret
      oidcProviderType: Managed
    ---
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: ROSANetwork
    metadata:
      name: "rosa-vpc"
      namespace: "capa-system"
    spec:
      region: "us-west-2"
      stackName: "rosa-hcp-net"
      availabilityZones:
      - "us-west-2a"
      - "us-west-2b"
      - "us-west-2c"
      cidrBlock: 10.0.0.0/16
    EOF
    ```

    ```shell
    kubectl apply -f rosa-role-network.yaml
    ```

    Verify the `ROSARoleConfig` was successfully created. The status should contain the `accountRolesRef`, `oidcID`, `oidcProviderARN` and `operatorRolesRef`:

    ```shell
    kubectl get rosaroleconfig role-config -n capa-system -o yaml
    ```

    Example expected status:

    ```yaml
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: ROSARoleConfig
    metadata:
      name: "role-config"
      namespace: "capa-system"
    spec:
      ...
    status:
      accountRolesRef:
        installerRoleARN: arn:aws:iam::123456789012:role/rosa-HCP-ROSA-Installer-Role
        supportRoleARN: arn:aws:iam::123456789012:role/rosa-HCP-ROSA-Support-Role
        workerRoleARN: arn:aws:iam::123456789012:role/rosa-HCP-ROSA-Worker-Role
      conditions:
      - lastTransitionTime: "2025-11-03T18:12:09Z"
        status: "True"
        type: Ready
      - lastTransitionTime: "2025-11-03T18:12:09Z"
        message: RosaRoleConfig is ready
        reason: Created
        severity: Info
        status: "True"
        type: RosaRoleConfigReady
      oidcID: anyoidcanyoidctuq4b
      oidcProviderARN: arn:aws:iam::123456789012:oidc-provider/oidc.os1.devshift.org/anyoidcanyoidctuq4b
      operatorRolesRef:
        controlPlaneOperatorARN: arn:aws:iam::123456789012:role/rosa-kube-system-control-plane-operator
        imageRegistryARN: arn:aws:iam::123456789012:role/rosa-openshift-image-registry-installer-cloud-credentials
        ingressARN: arn:aws:iam::123456789012:role/rosa-openshift-ingress-operator-cloud-credentials
        kmsProviderARN: arn:aws:iam::123456789012:role/rosa-kube-system-kms-provider
        kubeCloudControllerARN: arn:aws:iam::123456789012:role/rosa-kube-system-kube-controller-manager
        networkARN: arn:aws:iam::123456789012:role/rosa-openshift-cloud-network-config-controller-cloud-credentials
        nodePoolManagementARN: arn:aws:iam::123456789012:role/rosa-kube-system-capa-controller-manager
        storageARN: arn:aws:iam::123456789012:role/rosa-openshift-cluster-csi-drivers-ebs-cloud-credentials
    ```

    Verify the `ROSANetwork` was successfully created. The status should contain the created subnets:

    ```shell
    kubectl get rosanetwork rosa-vpc -o yaml
    ```

    Example expected status:

    ```yaml
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: ROSANetwork
    metadata:
      name: "rosa-vpc"
      namespace: "capa-system"
    spec:
       ...
    status:
      conditions:
      - lastTransitionTime: "2025-11-03T18:15:05Z"
        reason: Created
        severity: Info
        status: "True"
        type: ROSANetworkReady
      subnets:
      - availabilityZone: us-west-2a
        privateSubnet: subnet-084ebac3893fc14ff
        publicSubnet: subnet-0ec9fa706a26519ee
      - availabilityZone: us-west-2b
        privateSubnet: subnet-07727689065612f6e
        publicSubnet: subnet-0bb2220505b16f606
      - availabilityZone: us-west-2c
        privateSubnet: subnet-002e071b9624727f3
        publicSubnet: subnet-049fa2a528d896356
    ```

1. Create the `AWSClusterControllerIdentity` resource:

    ```shell
    cat <<EOF > aws-cluster-controller-identity.yaml
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: AWSClusterControllerIdentity
    metadata:
      name: "default"
    spec:
      allowedNamespaces: {}  # matches all namespaces
    EOF
    ```

    ```shell
    kubectl apply -f aws-cluster-controller-identity.yaml
    ```

1. Create the `Cluster`, `ROSACluster`, and `ROSAControlPlane` resources:

    ```shell
    cat <<EOF > rosa-cluster.yaml
    apiVersion: cluster.x-k8s.io/v1beta2
    kind: Cluster
    metadata:
      name: "rosa-hcp-1"
    spec:
      clusterNetwork:
        pods:
          cidrBlocks: ["192.168.0.0/16"]
      infrastructureRef:
        apiGroup: infrastructure.cluster.x-k8s.io
        kind: ROSACluster
        name: "rosa-hcp-1"
      controlPlaneRef:
        apiGroup: controlplane.cluster.x-k8s.io
        kind: ROSAControlPlane
        name: "rosa-hcp-1-control-plane"
    ---
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: ROSACluster
    metadata:
      name: "rosa-hcp-1"
    spec: {}
    ---
    apiVersion: controlplane.cluster.x-k8s.io/v1beta2
    kind: ROSAControlPlane
    metadata:
      name: "rosa-hcp-1-control-plane"
    spec:
      credentialsSecretRef:
        name: rosa-creds-secret
      rosaClusterName: rosa-hcp-1
      domainPrefix: rosa-hcp
      rosaRoleConfigRef:
        name: role-config  # reference to the ROSARoleConfig created above
      version: "4.20.11"
      region: "us-west-2"
      rosaNetworkRef:
        name: "rosa-vpc" # reference to the ROSANetwork created above
      network:
        machineCIDR: "10.0.0.0/16"
        podCIDR: "10.128.0.0/14"
        serviceCIDR: "172.30.0.0/16"
      defaultMachinePoolSpec:
        autoscaling:
          maxReplicas: 6
          minReplicas: 3
      additionalTags:
        env: "demo"
    EOF
    ```

    ```shell
    kubectl apply -f rosa-cluster.yaml
    ```

    **Note:** `instanceType` is omitted from `defaultMachinePoolSpec` so the ROSA service applies its flavour default. You can set it explicitly if you need a specific instance type.

    **Note:** If you are providing pre-created role ARNs directly on `ROSAControlPlane` (without `rosaRoleConfigRef`) and your roles require an STS external ID, set `trustPolicyExternalID` on the `ROSAControlPlane` spec. In this case, you are responsible for ensuring the roles' trust policies already include the `sts:ExternalId` condition; CAPA will only pass the value to OCM, not modify the trust policies.

1. Check the `ROSAControlPlane` status:

    ```shell
    kubectl get ROSAControlPlane rosa-hcp-1-control-plane

    NAME                       CLUSTER      READY
    rosa-hcp-1-control-plane   rosa-hcp-1   true
    ```

    The ROSA HCP cluster can take around 40 minutes to be fully provisioned.

1. After provisioning has completed, verify the `ROSAMachinePool` resources were successfully created:

    ```shell
    kubectl get ROSAMachinePool

    NAME        READY   REPLICAS
    workers-0   true    1
    workers-1   true    1
    workers-2   true    1
    ```

    **Note:** The number of default `ROSAMachinePool` resources corresponds to the number of availability zones configured.

1. To add an additional `ROSAMachinePool`, save the following to a file `rosa-machinepool-extra.yaml`:

    ```shell
    cat <<EOF > rosa-machinepool-extra.yaml
    apiVersion: cluster.x-k8s.io/v1beta2
    kind: MachinePool
    metadata:
      name: "rosa-hcp-1-workers-extra"
    spec:
      clusterName: "rosa-hcp-1"
      replicas: 2
      template:
        spec:
          clusterName: "rosa-hcp-1"
          bootstrap:
            dataSecretName: ""
          infrastructureRef:
            apiGroup: infrastructure.cluster.x-k8s.io
            kind: ROSAMachinePool
            name: "workers-extra"
    ---
    apiVersion: infrastructure.cluster.x-k8s.io/v1beta2
    kind: ROSAMachinePool
    metadata:
      name: "workers-extra"
    spec:
      nodePoolName: "workers-extra"
      version: "4.20.11"
      instanceType: "m7i.xlarge"
      autoRepair: true
    EOF
    ```

    **Note:** `m7i.xlarge` is not available in all AWS regions. Choose an instance type available in your target region.

    ```shell
    kubectl apply -f rosa-machinepool-extra.yaml
    ```

## Deleting a ROSA HCP cluster

When `spec.deleteProtection` is set to `Enabled` on the `ROSAControlPlane`, deleting the `ROSAControlPlane` CR will remove the Kubernetes resource but leave the ROSA cluster intact in OCM. No cascade deletion of NodePools or the cluster itself will occur. To fully delete a protected cluster:

1. Set `spec.deleteProtection` to `Disabled` on the `ROSAControlPlane`.
2. Wait for reconciliation to complete.
3. Delete the `Cluster` and `ROSAControlPlane` resources.

To delete a ROSA HCP cluster, delete the `Cluster` and `ROSAControlPlane` resources. This will also clean up the associated `ROSACluster`, `MachinePool`, and `ROSAMachinePool` resources:

```shell
kubectl delete -n <namespace> cluster/rosa-hcp-1 --wait=false
kubectl delete -n <namespace> rosacontrolplane/rosa-hcp-1-control-plane
```

After the cluster has been fully deleted, you can clean up the `ROSARoleConfig` and `ROSANetwork` resources:

```shell
kubectl delete rosaroleconfig role-config
kubectl delete rosanetwork rosa-vpc
```

see [ROSAControlPlane CRD Reference](https://cluster-api-aws.sigs.k8s.io/crd/#controlplane.cluster.x-k8s.io/v1beta2.ROSAControlPlane) for all possible configurations.
