// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"reflect"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	bootstrapv1 "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	controlplanev1 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controlplane/kubeadm/pkg/desiredstate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The standalone runtime ships the pinned CAPI KubeadmControlPlane Deployment
// and ServiceAccount in this namespace. The core Machine and MachineSet
// reconcilers share the separately verified protected-scale CAPI principal.
const pinnedPivotKCPUser = "system:serviceaccount:capi-kubeadm-control-plane-system:capi-kubeadm-control-plane-manager"

// historicalBootstrapUpgrade follows the native Machine and ByoMachine
// handshake. The bootstrap object can acknowledge the same claimed upgrade
// only while preserving its historical contents and permanent pause.
func (h *ByoMachineAdmissionHandler) historicalBootstrapUpgrade(ctx context.Context, req *admission.Request,
	old, next *unstructured.Unstructured, reg NamespaceRegistration) bool {
	if req.SubResource != "" || h.pivot == nil || h.scale == nil || h.grants == nil ||
		(req.UserInfo.Username != pinnedPivotKCPUser && req.UserInfo.Username != h.scale.capiUser) ||
		req.Name != old.GetName() || req.Namespace != old.GetNamespace() || old.GetUID() == "" {
		return false
	}
	marker := annoDelta(old.GetAnnotations(), next.GetAnnotations(), updateInProgressAnnotation)
	_, marked := old.GetAnnotations()[updateInProgressAnnotation]
	pruneInit := marker == AnnoUnchanged && marked && req.UserInfo.Username == pinnedPivotKCPUser
	if (marker != AnnoAdded && marker != AnnoRemoved && !pruneInit) || next.GetAnnotations()[updateInProgressAnnotation] != "" ||
		old.GetAnnotations()[updateInProgressAnnotation] != "" {
		return false
	}
	staging := marker == AnnoAdded || pruneInit
	reader := h.pivot.target
	resolver := TargetResolver{Reader: reader}
	machine, err := resolver.OwnerMachine(ctx, old)
	if err != nil || !machine.DeletionTimestamp.IsZero() || machine.Spec.ClusterName != reg.ClusterName ||
		machine.Annotations[infrav1.AdoptedNodeUID] == "" || !pivotBootstrapReference(machine, old.GetName()) {
		return false
	}
	live, err := infrav1.ReadPausedAdoptedBootstrap(ctx, reader, machine)
	if err != nil || live.GetUID() != old.GetUID() || live.GetResourceVersion() != old.GetResourceVersion() ||
		!bootstrapUpgradeStage(ctx, reader, machine, staging) {
		return false
	}
	kind, target, template := historicalBootstrapTarget(ctx, reader, machine, reg)
	actor := h.scale.capiUser
	if kind == TargetKubeadmControlPlane && staging {
		actor = pinnedPivotKCPUser
	}
	if target == "" || req.UserInfo.Username != actor || pruneInit && kind != TargetKubeadmControlPlane {
		return false
	}
	now := time.Now()
	grant, err := h.grants.GrantFor(ctx, machine.Namespace, reg.ClusterUID, kind, target, string(machine.UID), now)
	if err != nil || grant == nil || grant.MachineUID != "" && grant.MachineUID != string(machine.UID) {
		return false
	}
	shape, version := ShapeRemoveInProgress, grant.ToVersion
	if staging {
		shape, version = ShapeAddInProgress, grant.FromVersion
	}
	// The bootstrap marker is written after its infrastructure sibling. Use
	// the same enumerated infrastructure transition and require a real claim
	// even for a dry run of this historical object.
	if machine.Spec.Version != version || !VerifyGrant(Scope{Protected: true, Verified: true}, grant, GrantQuery{
		ClusterUID: reg.ClusterUID, TargetKind: kind, TargetUID: target, MachineUID: string(machine.UID),
		Transition: byoMachineTransitionID(shape, kind), Now: now,
	}).Allowed {
		return false
	}
	if !pruneInit && bootstrapUpgradeDiff(old, next, template, marker == AnnoAdded) {
		return true
	}
	return kind == TargetKubeadmControlPlane && staging &&
		bootstrapInitConversion(ctx, reader, old, next, machine, reg, grant, pruneInit)
}

func bootstrapUpgradeStage(ctx context.Context, reader client.Reader, machine *clusterv1.Machine, adding bool) bool {
	// A paused transfer can import the historical object, but only the closed
	// destination can run a new upgrade. The native upgrade uses its own grant.
	slot := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation"}, slot); err != nil ||
		slot.UID == "" || !slot.DeletionTimestamp.IsZero() || slot.Data["phase"] != "idle" || len(slot.Data) != 3 ||
		slot.Data["managementUID"] == "" || slot.Data["epoch"] == "" {
		return false
	}
	ref := machine.Spec.InfrastructureRef
	infra := &infrav1.ByoMachine{}
	if ref.APIGroup != infrav1.GroupVersion.Group || ref.Kind != "ByoMachine" || ref.Name == "" ||
		reader.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: ref.Name}, infra) != nil ||
		infra.UID == "" || !metav1.IsControlledBy(infra, machine) || !liveScaleParent(infra, machine, "Machine") {
		return false
	}
	machineValue, machineMarked := machine.Annotations[updateInProgressAnnotation]
	infraValue, infraMarked := infra.Annotations[updateInProgressAnnotation]
	return machineMarked == adding && infraMarked == adding && machineValue == "" && infraValue == ""
}

func historicalBootstrapTarget(ctx context.Context, reader client.Reader, machine *clusterv1.Machine,
	reg NamespaceRegistration) (TargetKind, string, string) {
	owner := metav1.GetControllerOf(machine)
	if owner == nil || owner.UID == "" || owner.Name == "" {
		return "", "", ""
	}
	key := client.ObjectKey{Namespace: machine.Namespace, Name: owner.Name}
	switch {
	case owner.APIVersion == controlplanev1.GroupVersion.String() && owner.Kind == string(TargetKubeadmControlPlane):
		kcp := &controlplanev1.KubeadmControlPlane{}
		if reader.Get(ctx, key, kcp) == nil && kcp.UID == owner.UID && kcp.DeletionTimestamp.IsZero() {
			for _, ref := range kcp.OwnerReferences {
				if ref.APIVersion == clusterv1.GroupVersion.String() && ref.Kind == "Cluster" &&
					ref.Name == reg.ClusterName && string(ref.UID) == reg.ClusterUID {
					return TargetKubeadmControlPlane, string(kcp.UID), ""
				}
			}
		}
	case owner.APIVersion == clusterv1.GroupVersion.String() && owner.Kind == string(TargetMachineSet):
		set := &clusterv1.MachineSet{}
		if reader.Get(ctx, key, set) == nil && set.UID == owner.UID && set.DeletionTimestamp.IsZero() && set.Spec.ClusterName == reg.ClusterName {
			ref, parent := set.Spec.Template.Spec.Bootstrap.ConfigRef, metav1.GetControllerOf(set)
			if parent != nil && parent.APIVersion == clusterv1.GroupVersion.String() && parent.Kind == string(TargetMachineDeployment) &&
				ref.APIGroup == pivotBootstrapGroup && ref.Kind == "KubeadmConfigTemplate" && ref.Name != "" {
				deployment := &clusterv1.MachineDeployment{}
				if reader.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: parent.Name}, deployment) == nil &&
					deployment.UID != "" && deployment.UID == parent.UID && deployment.DeletionTimestamp.IsZero() && deployment.Spec.ClusterName == reg.ClusterName {
					return TargetMachineDeployment, string(deployment.UID), ref.Name
				}
			}
		}
	}
	return "", "", ""
}

func bootstrapUpgradeDiff(old, next *unstructured.Unstructured, template string, adding bool) bool {
	original, desired := old.GetAnnotations(), next.GetAnnotations()
	// MachineSet's triggered apply also writes provenance for the exact
	// bootstrap template referenced by its current MachineSet.
	if adding && template != "" {
		if desired[clusterv1.TemplateClonedFromNameAnnotation] != template ||
			desired[clusterv1.TemplateClonedFromGroupKindAnnotation] != "KubeadmConfigTemplate."+pivotBootstrapGroup {
			return false
		}
		restoreAnnotation(desired, original, clusterv1.TemplateClonedFromNameAnnotation)
		restoreAnnotation(desired, original, clusterv1.TemplateClonedFromGroupKindAnnotation)
	}
	restoreAnnotation(desired, original, updateInProgressAnnotation)
	comparison := next.DeepCopy()
	comparison.SetAnnotations(desired)
	return reflect.DeepEqual(old.Object, comparison.Object)
}

func restoreAnnotation(desired, original map[string]string, key string) {
	if value, exists := original[key]; exists {
		desired[key] = value
	} else {
		delete(desired, key)
	}
}

// KCP computes the joining configuration for an in-place upgrade of the
// original init Machine. SSA can leave the importer's InitConfiguration in
// place; KCP then removes exactly that field with a separate native patch.
func bootstrapInitConversion(ctx context.Context, reader client.Reader, old, next *unstructured.Unstructured,
	machine *clusterv1.Machine, reg NamespaceRegistration, grant *Grant, pruneInit bool) bool {
	oldInit, hadInit, err := unstructured.NestedMap(old.Object, "spec", "initConfiguration")
	if err != nil || !hadInit || len(oldInit) == 0 {
		return false
	}
	nextInit, keepsInit, err := unstructured.NestedMap(next.Object, "spec", "initConfiguration")
	if err != nil || keepsInit && (pruneInit || !reflect.DeepEqual(oldInit, nextInit)) {
		return false
	}
	kcp := &controlplanev1.KubeadmControlPlane{}
	owner := metav1.GetControllerOf(machine)
	cluster := &clusterv1.Cluster{}
	if reader.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: owner.Name}, kcp) != nil ||
		kcp.UID != owner.UID || !kcp.DeletionTimestamp.IsZero() || kcp.Spec.Version != grant.ToVersion ||
		reader.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: reg.ClusterName}, cluster) != nil ||
		string(cluster.UID) != reg.ClusterUID || !cluster.DeletionTimestamp.IsZero() {
		return false
	}
	historical := &bootstrapv1.KubeadmConfig{}
	if runtime.DefaultUnstructuredConverter.FromUnstructured(old.Object, historical) != nil {
		return false
	}
	desired, err := desiredstate.ComputeDesiredKubeadmConfig(kcp, cluster, true, machine.Name, historical)
	if err != nil {
		return false
	}
	join, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&desired.Spec.JoinConfiguration)
	actualJoin, hasJoin, readErr := unstructured.NestedMap(next.Object, "spec", "joinConfiguration")
	if err != nil || readErr != nil || !hasJoin || !reflect.DeepEqual(actualJoin, join) {
		return false
	}
	priorJoin, hadJoin, err := unstructured.NestedMap(old.Object, "spec", "joinConfiguration")
	if err != nil || (pruneInit && (!hadJoin || !reflect.DeepEqual(priorJoin, join))) || (!pruneInit && hadJoin) {
		return false
	}
	original, _, err := unstructured.NestedMap(old.Object, "spec")
	requested, _, readErr := unstructured.NestedMap(next.Object, "spec")
	if err != nil || readErr != nil {
		return false
	}
	// SSA may retain fields from the importer, including InitConfiguration.
	// Accept only the native desired projection over those original fields.
	expected := runtime.DeepCopyJSON(original)
	if !pruneInit {
		native, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&desired.Spec)
		if err != nil {
			return false
		}
		overlayBootstrapSpec(expected, native)
	}
	if !keepsInit {
		delete(expected, "initConfiguration")
	}
	if !reflect.DeepEqual(expected, requested) || next.GetGeneration() != old.GetGeneration()+1 {
		return false
	}
	comparison := next.DeepCopy()
	comparison.Object["spec"] = original
	comparison.SetGeneration(old.GetGeneration())
	return bootstrapUpgradeDiff(old, comparison, "", false)
}

func overlayBootstrapSpec(original, desired map[string]any) {
	for key, value := range desired {
		if oldMap, ok := original[key].(map[string]any); ok {
			if desiredMap, ok := value.(map[string]any); ok {
				overlayBootstrapSpec(oldMap, desiredMap)
				continue
			}
		}
		original[key] = value
	}
}
