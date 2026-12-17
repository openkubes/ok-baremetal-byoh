// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"errors"
	"reflect"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	pivotBootstrapGroup = "bootstrap.cluster.x-k8s.io"
	pivotBootstrapKind  = "KubeadmConfig"
	// PivotBootstrapMachineAnnotation identifies the Machine which already
	// completed bootstrap before this historical configuration was imported.
	PivotBootstrapMachineAnnotation = infrav1.AdoptedBootstrapMachine
)

func pivotBootstrapObject() *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetAPIVersion(pivotBootstrapGroup + "/v1beta2")
	object.SetKind(pivotBootstrapKind)
	return object
}

func pivotBootstrapReference(machine *clusterv1.Machine, name string) bool {
	ref := machine.Spec.Bootstrap.ConfigRef
	return name != "" && ref.APIGroup == pivotBootstrapGroup && ref.Kind == pivotBootstrapKind && ref.Name == name
}

// PivotBootstrapProjectionDigest seals the historical spec and requested
// metadata. Admission verifies the destination Machine owner separately
// because Kubernetes assigns its UID after the grant is issued.
func PivotBootstrapProjectionDigest(config *unstructured.Unstructured) (string, error) {
	if config.GetAPIVersion() != pivotBootstrapGroup+"/v1beta2" || config.GetKind() != pivotBootstrapKind {
		return "", errors.New("protected transfer requires a v1beta2 KubeadmConfig")
	}
	projection := config.DeepCopy()
	projection.SetOwnerReferences(nil)
	return PivotParentProjectionDigest(projection)
}

func (p *pivotMachineAdmission) verifyHistoricalBootstrap(ctx context.Context, machine *clusterv1.Machine, grant PivotMachineGrant) error {
	config, err := infrav1.ReadPausedAdoptedBootstrap(ctx, p.target, machine)
	if err != nil {
		return errors.New("the approved historical bootstrap configuration must exist before infrastructure adoption")
	}
	digest, err := PivotBootstrapProjectionDigest(config)
	if err != nil || config.GetName() != grant.BootstrapName || digest != grant.BootstrapSHA256 {
		return errors.New("the historical bootstrap configuration no longer matches the paused approved projection and adopted owner")
	}
	return nil
}

func (p *pivotMachineAdmission) bootstrapCreate(ctx context.Context, req *admission.Request, config *unstructured.Unstructured, reg NamespaceRegistration) Decision {
	annotations := config.GetAnnotations()
	machineName := annotations[PivotBootstrapMachineAnnotation]
	pause, paused := annotations[clusterv1.PausedAnnotation]
	owner := metav1.GetControllerOf(config)
	status, _, err := unstructured.NestedMap(config.Object, "status")
	if req.SubResource != "" || req.Name != config.GetName() || req.Namespace != config.GetNamespace() ||
		config.GetLabels()[clusterv1.ClusterNameLabel] != reg.ClusterName || !paused || pause != "" ||
		owner == nil || owner.APIVersion != clusterv1.GroupVersion.String() || owner.Kind != "Machine" ||
		owner.Name != machineName || owner.UID == "" || len(config.GetOwnerReferences()) != 1 ||
		owner.BlockOwnerDeletion == nil || !*owner.BlockOwnerDeletion || err != nil || len(status) != 0 {
		return deny("historical bootstrap import requires a paused KubeadmConfig with the exact Machine owner and no bootstrap status")
	}
	grant, err := p.grant(ctx, req.Namespace, machineName)
	if err != nil {
		return deny(err.Error())
	}
	machine := &clusterv1.Machine{}
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: machineName}, machine); err != nil ||
		machine.UID != owner.UID || !machine.DeletionTimestamp.IsZero() || machine.Spec.ClusterName != reg.ClusterName ||
		machine.Annotations[infrav1.AdoptedNodeUID] != grant.NodeUID || !pivotBootstrapReference(machine, grant.BootstrapName) ||
		machine.Spec.Bootstrap.DataSecretName == nil || *machine.Spec.Bootstrap.DataSecretName == "" {
		return deny("the exact adopted Machine must exist before its historical bootstrap import")
	}
	namespace := &corev1.Namespace{}
	if err := p.target.Get(ctx, client.ObjectKey{Name: req.Namespace}, namespace); err != nil ||
		string(namespace.UID) != grant.NamespaceUID || !namespace.DeletionTimestamp.IsZero() ||
		namespace.Labels[ProtectedNamespaceLabel] != labelValueTrue {
		return deny("the protected bootstrap namespace changed")
	}
	machineDigest, err := PivotMachineProjectionDigest(machine)
	if err != nil || grant.ClusterUID != reg.ClusterUID || grant.MachineSHA256 != machineDigest {
		return deny("the live Machine and protected bootstrap approval no longer match")
	}
	configDigest, err := PivotBootstrapProjectionDigest(config)
	if err != nil || config.GetName() != grant.BootstrapName || configDigest != grant.BootstrapSHA256 {
		return deny("historical bootstrap differs from its approved projection")
	}
	if err := infrav1.VerifyPivotTargetSlot(ctx, p.target, grant.PivotAuthority, "admit"); err != nil {
		return deny(err.Error())
	}
	if !grant.validAt(time.Now()) {
		return deny("protected Machine adoption grant expired during bootstrap admission")
	}
	return allow()
}

func (h *ByoMachineAdmissionHandler) pivotBootstrap(ctx context.Context, req *admission.Request, reg NamespaceRegistration) (Decision, bool) {
	if req.Resource.Group != pivotBootstrapGroup || req.Resource.Version != "v1beta2" ||
		req.Resource.Resource != "kubeadmconfigs" {
		return Decision{}, false
	}
	old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if (len(req.OldObject.Raw) != 0 && old.UnmarshalJSON(req.OldObject.Raw) != nil) ||
		(len(req.Object.Raw) != 0 && next.UnmarshalJSON(req.Object.Raw) != nil) {
		return deny("malformed protected bootstrap configuration"), true
	}
	_, wasAdopted := old.GetAnnotations()[PivotBootstrapMachineAnnotation]
	_, isAdopted := next.GetAnnotations()[PivotBootstrapMachineAnnotation]
	if !wasAdopted && !isAdopted {
		if req.Operation == admissionv1.Create && h.pivot != nil {
			slot := &corev1.ConfigMap{}
			if err := h.pivot.target.Get(ctx, client.ObjectKey{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation"}, slot); err != nil ||
				slot.UID == "" || !slot.DeletionTimestamp.IsZero() {
				return deny("could not verify the protected bootstrap lifecycle slot"), true
			}
			if slot.Data["phase"] == "active" && slot.Data["operation"] == "protected-pivot" {
				return deny("fresh bootstrap configuration is forbidden during protected transfer"), true
			}
		}
		return Decision{}, false
	}
	if req.Operation == admissionv1.Create && h.pivot != nil && req.UserInfo.Username == h.pivot.importer {
		return h.pivot.bootstrapCreate(ctx, req, next, reg), true
	}
	if req.Operation != admissionv1.Update || !wasAdopted || !isAdopted {
		return deny("historical bootstrap import is limited to the scoped importer and its protected object cannot be deleted"), true
	}
	old.SetManagedFields(nil)
	next.SetManagedFields(nil)
	if reflect.DeepEqual(old.Object, next.Object) {
		return allow(), true
	}
	if req.SubResource == "status" && h.scale != nil && req.UserInfo.Username == h.scale.bootstrapUser &&
		pausedBootstrapStatus(old, next) {
		return allow(), true
	}
	if h.historicalBootstrapUpgrade(ctx, req, old, next, reg) {
		return allow(), true
	}
	return deny("the adopted bootstrap configuration must remain paused and cannot publish bootstrap data"), true
}

func pausedBootstrapStatus(old, next *unstructured.Unstructured) bool {
	_, paused := old.GetAnnotations()[clusterv1.PausedAnnotation]
	if !paused {
		return false
	}
	status, _, err := unstructured.NestedMap(next.Object, "status")
	if err != nil || !infrav1.OnlyAdoptedBootstrapPausedCondition(status) {
		return false
	}
	unstructured.RemoveNestedField(old.Object, "status")
	unstructured.RemoveNestedField(next.Object, "status")
	return reflect.DeepEqual(old.Object, next.Object)
}
