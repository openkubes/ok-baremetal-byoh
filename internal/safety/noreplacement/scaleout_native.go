// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// VerifyScaleOutReplicas checks the additive child update against independently
// verified live scope and baseline. It is not a general MachineDeployment or
// MachineSet update exception. The standalone admission handler must verify the
// native caller and that the parent topology has declared the same increase.
func VerifyScaleOutReplicas(grant ScaleOutGrant, scope ScaleOutScope, baseline []types.UID,
	old, next *unstructured.Unstructured, now time.Time) Decision {

	if grant.validate() != nil || !grant.validAt(now) || !grant.matches(scope) || !scaleBaselineMatches(grant, baseline) {
		return deny("scale-out grant, original scope or ready baseline is invalid")
	}
	if old == nil || next == nil || old.GetNamespace() == "" || old.GetKind() != next.GetKind() ||
		old.GetAPIVersion() != clusterAPIGroup+"/"+capiVersion || old.GetAPIVersion() != next.GetAPIVersion() ||
		old.GetUID() != next.GetUID() || old.GetName() != next.GetName() || old.GetNamespace() != next.GetNamespace() ||
		!old.GetDeletionTimestamp().IsZero() || !next.GetDeletionTimestamp().IsZero() ||
		!reflect.DeepEqual(old.GetOwnerReferences(), next.GetOwnerReferences()) ||
		!reflect.DeepEqual(old.GetLabels(), next.GetLabels()) ||
		!scaleReplicaAnnotationsMatch(grant, old, next) ||
		!reflect.DeepEqual(old.GetFinalizers(), next.GetFinalizers()) {
		return deny("scale-out child identity or ownership changed")
	}
	targetUID := grant.DeploymentUID
	switch old.GetKind() {
	case string(TargetMachineSet):
		targetUID = grant.SetUID
	case string(TargetMachineDeployment):
	default:
		return deny("protected scale-out applies only to the authorized worker deployment and set")
	}
	if old.GetUID() != targetUID {
		return deny("scale-out child is outside the authorized owner chain")
	}
	before, hasBefore, err := unstructured.NestedInt64(old.Object, "spec", "replicas")
	after, hasAfter, errAfter := unstructured.NestedInt64(next.Object, "spec", "replicas")
	if err != nil || errAfter != nil || !hasBefore || !hasAfter || before != int64(grant.Current) || after != int64(grant.Target) {
		return deny("only the exact authorized replica increase may proceed")
	}
	expected := old.DeepCopy()
	if err := unstructured.SetNestedField(expected.Object, after, "spec", "replicas"); err != nil ||
		!reflect.DeepEqual(expected.Object["spec"], next.Object["spec"]) {
		return deny("scale-out may change only child replicas")
	}
	return allow()
}

func scaleReplicaAnnotationsMatch(grant ScaleOutGrant, old, next *unstructured.Unstructured) bool {
	before, after := old.GetAnnotations(), next.GetAnnotations()
	if reflect.DeepEqual(before, after) {
		return true
	}
	if old.GetKind() != string(TargetMachineSet) {
		return false
	}
	// CAPI's native MachineDeployment controller updates both counts when
	// scaling a MachineSet. The protected path permits only zero surge.
	current, target := strconv.Itoa(int(grant.Current)), strconv.Itoa(int(grant.Target))
	for _, key := range []string{clusterv1.DesiredReplicasAnnotation, clusterv1.MaxReplicasAnnotation} {
		if before[key] != current || after[key] != target {
			return false
		}
		before[key] = target
	}
	return reflect.DeepEqual(before, after)
}

func scaleBaselineMatches(grant ScaleOutGrant, live []types.UID) bool {
	actual := map[types.UID]bool{}
	if len(live) != len(grant.BaselineMachines) {
		return false
	}
	for _, uid := range live {
		if uid == "" || actual[uid] {
			return false
		}
		actual[uid] = true
	}
	for _, uid := range grant.BaselineMachines {
		if !actual[uid] {
			return false
		}
	}
	return true
}

// ScaleOutClaimForMachine derives the claim from the validating admission request
// and the live objects. The caller must independently verify the live grant
// scope, the approved clone templates and the lifecycle fence before writing.
func ScaleOutClaimForMachine(req admission.Request, capiUser string, scope ScaleOutScope,
	set *clusterv1.MachineSet, bootstrap, infra *unstructured.Unstructured,
) (ScaleOutClaim, error) {
	if req.Operation != admissionv1.Create || !validMachineResource(&req) || req.SubResource != "" || len(req.OldObject.Raw) != 0 ||
		req.Namespace == "" || req.Name == "" || req.UID == "" || capiUser == "" || req.UserInfo.Username != capiUser {
		return ScaleOutClaim{}, errors.New("scale-out requires a native CAPI Machine CREATE")
	}
	var machine clusterv1.Machine
	if err := json.Unmarshal(req.Object.Raw, &machine); err != nil {
		return ScaleOutClaim{}, errors.New("invalid scale-out Machine")
	}
	if set == nil || set.UID == "" || set.UID != scope.SetUID || set.DeletionTimestamp != nil ||
		set.Namespace != req.Namespace || machine.Name != req.Name || machine.Namespace != req.Namespace ||
		machine.UID == "" || machine.DeletionTimestamp != nil || machine.Spec.ClusterName == "" ||
		machine.Spec.ClusterName != set.Spec.ClusterName || !scaleOutOwner(machine.OwnerReferences, set, true) ||
		machine.Spec.Bootstrap.DataSecretName != nil ||
		!scaleOutClone(bootstrap, req.Name, set, machine.Spec.Bootstrap.ConfigRef, "bootstrap.cluster.x-k8s.io", "KubeadmConfig") ||
		!scaleOutClone(infra, req.Name, set, machine.Spec.InfrastructureRef, "infrastructure.cluster.x-k8s.io", "ByoMachine") {
		return ScaleOutClaim{}, errors.New("scale-out Machine or prerequisite identity differs from the native owner chain")
	}
	expected := set.Spec.Template.Spec.DeepCopy()
	expected.ClusterName = set.Spec.ClusterName
	expected.InfrastructureRef = machine.Spec.InfrastructureRef
	expected.Bootstrap.ConfigRef = machine.Spec.Bootstrap.ConfigRef
	// CAPI v1.14.4 defaults this field on Machine admission, not on the
	// MachineSet template. An explicit template value still has to match.
	if expected.Deletion.NodeDeletionTimeoutSeconds == nil && machine.Spec.Deletion.NodeDeletionTimeoutSeconds != nil {
		expected.Deletion.NodeDeletionTimeoutSeconds = ptr.To(int32(10))
	}
	if !reflect.DeepEqual(*expected, machine.Spec) {
		return ScaleOutClaim{}, errors.New("scale-out Machine spec diverges from the native MachineSet template")
	}

	digest := sha256.Sum256(req.Object.Raw)
	claim := ScaleOutClaim{
		Name: machine.Name, MachineUID: machine.UID, AdmissionUID: req.UID, BootstrapUID: bootstrap.GetUID(),
		InfraUID: infra.GetUID(), RequestSHA256: hex.EncodeToString(digest[:]),
	}
	if !claim.valid() {
		return ScaleOutClaim{}, errors.New("scale-out Machine claim identity is incomplete")
	}
	return claim, nil
}

func scaleOutOwner(owners []metav1.OwnerReference, set *clusterv1.MachineSet, controller bool) bool {
	if len(owners) != 1 {
		return false
	}
	owner := owners[0]
	return owner.Kind == "MachineSet" && owner.APIVersion == clusterv1.GroupVersion.String() &&
		owner.Name == set.Name && owner.UID == set.UID && (owner.Controller != nil && *owner.Controller) == controller
}

func scaleOutClone(clone *unstructured.Unstructured, name string, set *clusterv1.MachineSet,
	ref clusterv1.ContractVersionedObjectReference, group, kind string,
) bool {
	return clone != nil && clone.GetUID() != "" && clone.GetResourceVersion() != "" &&
		clone.GetDeletionTimestamp().IsZero() && clone.GetNamespace() == set.Namespace &&
		clone.GetName() == name && clone.GetKind() == kind && clone.GroupVersionKind().Group == group &&
		ref.APIGroup == group && ref.Kind == kind && ref.Name == name &&
		scaleOutOwner(clone.GetOwnerReferences(), set, false)
}

// verifyScaleOutCloneOwner permits the native owner handoff on a claimed
// prerequisite. Bootstrap and BYOH must still verify the live references when
// consuming the prerequisite. This exception is not available during CREATE
// or DELETE and leaves all other object content unchanged.
func verifyScaleOutCloneOwner(claim ScaleOutClaim, set *clusterv1.MachineSet, machine *clusterv1.Machine,
	old, next *unstructured.Unstructured,
) Decision {
	if !claim.valid() || set == nil || machine == nil || old == nil || next == nil ||
		!machine.DeletionTimestamp.IsZero() || machine.UID != claim.MachineUID || machine.Name != claim.Name ||
		machine.Namespace != set.Namespace || !scaleOutOwner(machine.OwnerReferences, set, true) ||
		old.GetNamespace() != machine.Namespace || !old.GetDeletionTimestamp().IsZero() || old.GetName() != claim.Name ||
		!scaleOutOwner(old.GetOwnerReferences(), set, false) {
		return deny("native clone handoff does not match the admitted Machine")
	}
	ref, uid := machine.Spec.InfrastructureRef, claim.InfraUID
	if old.GetKind() == "KubeadmConfig" {
		ref, uid = machine.Spec.Bootstrap.ConfigRef, claim.BootstrapUID
	}
	if old.GetUID() != uid || ref.Kind != old.GetKind() || ref.APIGroup != old.GroupVersionKind().Group || ref.Name != old.GetName() {
		return deny("native clone handoff changed the admitted prerequisite reference")
	}
	controller, blockOwnerDeletion := true, true
	expected := old.DeepCopy()
	expected.SetOwnerReferences([]metav1.OwnerReference{{
		Name: machine.Name, UID: machine.UID, APIVersion: clusterv1.GroupVersion.String(),
		Kind: "Machine", Controller: &controller, BlockOwnerDeletion: &blockOwnerDeletion,
	}})
	// Managed fields are populated before validating admission. They are
	// bookkeeping and are outside the authorized owner reference transition.
	expected.SetManagedFields(nil)
	actual := next.DeepCopy()
	actual.SetManagedFields(nil)
	if !reflect.DeepEqual(expected.Object, actual.Object) {
		return deny("native clone handoff may change only the owner reference")
	}
	return allow()
}

func verifyScaleOutMachineJoin(claim ScaleOutClaim, old, next *clusterv1.Machine, bootstrapSecret *string, providerID string) Decision {
	if !claim.valid() || old == nil || next == nil || old.UID != claim.MachineUID || old.Name != claim.Name ||
		!old.DeletionTimestamp.IsZero() || !next.DeletionTimestamp.IsZero() {
		return deny("native join update does not match the admitted Machine")
	}
	expected := old.DeepCopy()
	whenBootstrap := old.Spec.Bootstrap.DataSecretName == nil && next.Spec.Bootstrap.DataSecretName != nil
	whenProvider := old.Spec.ProviderID == "" && next.Spec.ProviderID != ""
	if !whenBootstrap && !whenProvider {
		return deny("native join must add a verified bootstrap reference or provider ID")
	}
	if whenBootstrap {
		if bootstrapSecret == nil || *bootstrapSecret == "" || *next.Spec.Bootstrap.DataSecretName != *bootstrapSecret {
			return deny("Machine bootstrap Secret differs from the admitted prerequisite")
		}
		expected.Spec.Bootstrap.DataSecretName = bootstrapSecret
	}
	if whenProvider {
		if providerID == "" || next.Spec.ProviderID != providerID {
			return deny("Machine provider ID differs from the admitted infrastructure")
		}
		expected.Spec.ProviderID = providerID
	}
	return EvaluateMachineUpdate(Scope{Protected: true, Verified: true}, expected, next)
}
