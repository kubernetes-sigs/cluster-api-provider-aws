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

package webhooks

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	expinfrav1 "sigs.k8s.io/cluster-api-provider-aws/v2/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api/util/topology"
)

var mmpTemplateLog = ctrl.Log.WithName("awsmanagedmachinepooltemplate-resource")

// AWSManagedMachinePoolTemplate implements a custom validation webhook for AWSManagedMachinePoolTemplate.
type AWSManagedMachinePoolTemplate struct{}

// SetupWebhookWithManager sets up the webhook with the Manager.
func (w *AWSManagedMachinePoolTemplate) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &expinfrav1.AWSManagedMachinePoolTemplate{}).
		WithCustomValidator(w).
		WithCustomDefaulter(w).
		Complete()
}

// +kubebuilder:webhook:verbs=create;update,path=/validate-infrastructure-cluster-x-k8s-io-v1beta2-awsmanagedmachinepooltemplate,mutating=false,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=awsmanagedmachinepooltemplates,versions=v1beta2,name=validation.awsmanagedmachinepooltemplates.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1;v1beta1
// +kubebuilder:webhook:verbs=create;update,path=/mutate-infrastructure-cluster-x-k8s-io-v1beta2-awsmanagedmachinepooltemplate,mutating=true,failurePolicy=fail,matchPolicy=Equivalent,groups=infrastructure.cluster.x-k8s.io,resources=awsmanagedmachinepooltemplates,versions=v1beta2,name=default.awsmanagedmachinepooltemplates.infrastructure.cluster.x-k8s.io,sideEffects=None,admissionReviewVersions=v1;v1beta1

var _ webhook.CustomDefaulter = &AWSManagedMachinePoolTemplate{}
var _ webhook.CustomValidator = &AWSManagedMachinePoolTemplate{}

// ValidateCreate will do any extra validation when creating a AWSManagedMachinePoolTemplate.
func (w *AWSManagedMachinePoolTemplate) ValidateCreate(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	r, ok := obj.(*expinfrav1.AWSManagedMachinePoolTemplate)
	if !ok {
		return nil, fmt.Errorf("expected an AWSManagedMachinePoolTemplate object but got %T", obj)
	}

	mmpTemplateLog.Info("Validating AWSManagedMachinePoolTemplate create", "name", r.Name)

	var allErrs field.ErrorList

	spec := r.Spec.Template.Spec
	specPath := field.NewPath("spec", "template", "spec")

	if spec.ProviderIDList != nil {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("providerIDList"), "cannot be set in templates"))
	}

	allErrs = append(allErrs, validateManagedMachinePoolScaling(spec.Scaling, specPath.Child("scaling"))...)
	allErrs = append(allErrs, validateManagedMachinePoolUpdateConfig(spec.UpdateConfig, specPath.Child("updateConfig"))...)
	allErrs = append(allErrs, validateManagedMachinePoolRemoteAccess(spec.RemoteAccess, specPath.Child("remoteAccess"))...)
	allErrs = append(allErrs, validateManagedMachinePoolLaunchTemplate(spec.AWSLaunchTemplate, spec.InstanceType, spec.DiskSize, specPath)...)
	allErrs = append(allErrs, validateLifecycleHooks(spec.AWSLifecycleHooks, specPath.Child("lifecycleHooks"))...)
	allErrs = append(allErrs, spec.AdditionalTags.ValidateWithPath(specPath.Child("additionalTags"))...)

	if len(allErrs) == 0 {
		return nil, nil
	}

	return nil, apierrors.NewInvalid(
		schema.GroupKind{Group: infrastructureGroup, Kind: "AWSManagedMachinePoolTemplate"},
		r.Name,
		allErrs,
	)
}

// ValidateUpdate will do any extra validation when updating a AWSManagedMachinePoolTemplate.
func (w *AWSManagedMachinePoolTemplate) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldTemplate, ok := oldObj.(*expinfrav1.AWSManagedMachinePoolTemplate)
	if !ok {
		return nil, fmt.Errorf("expected an AWSManagedMachinePoolTemplate object but got %T", oldObj)
	}

	newTemplate, ok := newObj.(*expinfrav1.AWSManagedMachinePoolTemplate)
	if !ok {
		return nil, fmt.Errorf("expected an AWSManagedMachinePoolTemplate object but got %T", newObj)
	}

	req, err := admission.RequestFromContext(ctx)
	if err != nil {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected an admission.Request inside context: %v", err))
	}

	mmpTemplateLog.Info("Validating AWSManagedMachinePoolTemplate update", "name", newTemplate.Name)

	var allErrs field.ErrorList

	spec := newTemplate.Spec.Template.Spec
	specPath := field.NewPath("spec", "template", "spec")

	if spec.ProviderIDList != nil {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("providerIDList"), "cannot be set in templates"))
	}

	// Topology dry-run requests from the ClusterClass controller must be allowed to
	// change immutable fields so it can compute rollout diffs; see
	// https://cluster-api.sigs.k8s.io/developer/providers/contracts/clusterclass
	if !topology.IsDryRunRequest(req, newTemplate) {
		allErrs = append(allErrs, validateManagedMachinePoolSpecImmutable(&oldTemplate.Spec.Template.Spec, &spec, specPath)...)
	}
	allErrs = append(allErrs, validateManagedMachinePoolScaling(spec.Scaling, specPath.Child("scaling"))...)
	allErrs = append(allErrs, validateManagedMachinePoolUpdateConfig(spec.UpdateConfig, specPath.Child("updateConfig"))...)
	allErrs = append(allErrs, validateManagedMachinePoolRemoteAccess(spec.RemoteAccess, specPath.Child("remoteAccess"))...)
	allErrs = append(allErrs, validateManagedMachinePoolLaunchTemplate(spec.AWSLaunchTemplate, spec.InstanceType, spec.DiskSize, specPath)...)
	allErrs = append(allErrs, validateLifecycleHooks(spec.AWSLifecycleHooks, specPath.Child("lifecycleHooks"))...)
	allErrs = append(allErrs, spec.AdditionalTags.ValidateWithPath(specPath.Child("additionalTags"))...)

	if len(allErrs) > 0 {
		return nil, apierrors.NewInvalid(
			schema.GroupKind{Group: infrastructureGroup, Kind: "AWSManagedMachinePoolTemplate"},
			newTemplate.Name,
			allErrs,
		)
	}

	return nil, nil
}

// ValidateDelete allows you to add any extra validation when deleting.
func (w *AWSManagedMachinePoolTemplate) ValidateDelete(_ context.Context, obj runtime.Object) (admission.Warnings, error) {
	r, ok := obj.(*expinfrav1.AWSManagedMachinePoolTemplate)
	if !ok {
		return nil, fmt.Errorf("expected an AWSManagedMachinePoolTemplate object but got %T", obj)
	}

	mmpTemplateLog.Info("Validating AWSManagedMachinePoolTemplate delete", "name", r.Name)

	return nil, nil
}

// Default will set default values for the AWSManagedMachinePoolTemplate.
func (w *AWSManagedMachinePoolTemplate) Default(_ context.Context, obj runtime.Object) error {
	r, ok := obj.(*expinfrav1.AWSManagedMachinePoolTemplate)
	if !ok {
		return fmt.Errorf("expected an AWSManagedMachinePoolTemplate object but got %T", obj)
	}

	mmpTemplateLog.Info("AWSManagedMachinePoolTemplate setting defaults", "name", klog.KObj(r))

	if r.Spec.Template.Spec.UpdateConfig == nil {
		r.Spec.Template.Spec.UpdateConfig = &expinfrav1.UpdateConfig{
			MaxUnavailable: ptr.To[int](1),
		}
	}

	return nil
}
