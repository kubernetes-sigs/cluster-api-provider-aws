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
	"fmt"
	"net/http"
	"strings"

	cmv1 "github.com/openshift-online/ocm-sdk-go/clustersmgmt/v1"

	rosacontrolplanev1 "sigs.k8s.io/cluster-api-provider-aws/v2/controlplane/rosa/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/cloud/scope"
	"sigs.k8s.io/cluster-api-provider-aws/v2/pkg/rosa"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

// reconcileClusterAutoscaler converges the OCM cluster autoscaler to spec.clusterAutoscaler, sending a PATCH
// with only the fields that differ, and always reports the OCM configuration in status.
// When spec.clusterAutoscaler has been removed, it resets OCM to the ROSA HCP defaults once and then stops
// managing the autoscaler. The ClusterAutoscalerConfigured condition marks a managed autoscaler, so it is
// also how a removal is told apart from an autoscaler that was never managed.
// When the autoscaler isn't managed, OCM is only read to report its configuration in status.
// It must only be called once the OCM cluster is ready.
//
// It returns an error only for failures that should be retried (for example OCM being unavailable).
// Errors caused by the configuration itself are reported in the ClusterAutoscalerConfigured condition.
func (r *ROSAControlPlaneReconciler) reconcileClusterAutoscaler(ctx context.Context, rosaScope *scope.ROSAControlPlaneScope, ocmClient rosa.OCMClient, cluster *cmv1.Cluster) error {
	spec := rosaScope.ControlPlane.Spec.ClusterAutoscaler
	removed := false

	if spec == nil {
		removed = v1beta1conditions.Has(
			rosaScope.ControlPlane,
			rosacontrolplanev1.ClusterAutoscalerConfiguredCondition,
		)
		if !removed {
			reportClusterAutoscalerStatus(ctx, rosaScope, ocmClient, cluster)
			return nil
		}

		// Reset every field to the ROSA HCP defaults.
		spec = &rosacontrolplanev1.ClusterAutoscaler{}
	}

	current, err := ocmClient.GetClusterAutoscaler(ctx, cluster.ID())
	if err != nil {
		return clusterAutoscalerError(rosaScope, fmt.Errorf("failed to get cluster autoscaler: %w", err))
	}

	patch, err := rosa.BuildClusterAutoscalerPatch(spec, current)
	if err != nil {
		return clusterAutoscalerError(rosaScope, err)
	}
	if patch != nil {
		message := "updating cluster autoscaler"
		if removed {
			message = "resetting cluster autoscaler to the defaults"
		}
		rosaScope.Info(message, "clusterID", cluster.ID(),
			"fields", strings.Join(rosa.ClusterAutoscalerPatchFields(patch), ","))
		updated, err := ocmClient.UpdateClusterAutoscaler(ctx, cluster.ID(), patch)
		if err != nil {
			rosaScope.ControlPlane.Status.ClusterAutoscaler = rosa.ClusterAutoscalerStatusFromOCM(current)
			return clusterAutoscalerError(rosaScope, fmt.Errorf("failed to update cluster autoscaler: %w", err))
		}
		if updated != nil {
			current = updated
		}
	}

	if removed {
		// The defaults are restored, so the autoscaler isn't managed anymore.
		v1beta1conditions.Delete(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)
	} else {
		v1beta1conditions.MarkTrue(rosaScope.ControlPlane, rosacontrolplanev1.ClusterAutoscalerConfiguredCondition)
	}
	rosaScope.ControlPlane.Status.ClusterAutoscaler = rosa.ClusterAutoscalerStatusFromOCM(current)
	return nil
}

// reportClusterAutoscalerStatus reports the OCM cluster autoscaler configuration in status for an autoscaler
// that isn't managed. A failure to read it only affects status, so it is logged and the previous status is kept.
func reportClusterAutoscalerStatus(ctx context.Context, rosaScope *scope.ROSAControlPlaneScope, ocmClient rosa.OCMClient, cluster *cmv1.Cluster) {
	current, err := ocmClient.GetClusterAutoscaler(ctx, cluster.ID())
	if err != nil {
		rosaScope.Info("failed to read cluster autoscaler, status not updated", "error", err.Error())
		return
	}
	rosaScope.ControlPlane.Status.ClusterAutoscaler = rosa.ClusterAutoscalerStatusFromOCM(current)
}

// clusterAutoscalerError reports err and decides whether it should be retried.
// The ClusterAutoscalerConfigured condition is set from the OCM HTTP status:
// 400 means OCM rejected the configuration and 403/404 mean the autoscaler API isn't available for
// the cluster; neither is retried. Any other failure (5xx, network, ...) is returned to be retried.
func clusterAutoscalerError(rosaScope *scope.ROSAControlPlaneScope, err error) error {
	switch rosa.OCMAPIErrorStatus(err) {
	case http.StatusBadRequest:
		v1beta1conditions.MarkFalse(rosaScope.ControlPlane,
			rosacontrolplanev1.ClusterAutoscalerConfiguredCondition,
			rosacontrolplanev1.ClusterAutoscalerValidationFailedReason,
			clusterv1beta1.ConditionSeverityError,
			"%s", err.Error())
		return nil
	case http.StatusForbidden, http.StatusNotFound:
		v1beta1conditions.MarkFalse(rosaScope.ControlPlane,
			rosacontrolplanev1.ClusterAutoscalerConfiguredCondition,
			rosacontrolplanev1.ClusterAutoscalerNotAvailableReason,
			clusterv1beta1.ConditionSeverityError,
			"%s", err.Error())
		return nil
	default:
		v1beta1conditions.MarkFalse(rosaScope.ControlPlane,
			rosacontrolplanev1.ClusterAutoscalerConfiguredCondition,
			rosacontrolplanev1.ReconciliationFailedReason,
			clusterv1beta1.ConditionSeverityWarning,
			"%s", err.Error())
		return err
	}
}

// markClusterAutoscalerWaitingForCluster reports that spec.clusterAutoscaler will be sent to OCM once the cluster is ready.
func markClusterAutoscalerWaitingForCluster(rosaScope *scope.ROSAControlPlaneScope, state cmv1.ClusterState) {
	if rosaScope.ControlPlane.Spec.ClusterAutoscaler == nil {
		return
	}
	v1beta1conditions.MarkFalse(rosaScope.ControlPlane,
		rosacontrolplanev1.ClusterAutoscalerConfiguredCondition,
		rosacontrolplanev1.ClusterAutoscalerWaitingForClusterReason,
		clusterv1beta1.ConditionSeverityInfo,
		"cluster autoscaler configuration will be sent to OCM once the cluster is ready, current state is %q", state)
}
