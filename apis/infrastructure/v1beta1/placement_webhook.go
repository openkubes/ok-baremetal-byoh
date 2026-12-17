// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func placementAdmin(req *admission.Request) bool {
	return !isHost(req) && (slices.Contains(req.UserInfo.Groups, placementAdminGroup) ||
		slices.Contains(req.UserInfo.Groups, "system:masters"))
}

func (v *ByoHostValidator) placementNamespaceAdmission(req *admission.Request) admission.Response {
	ns, old := &corev1.Namespace{}, &corev1.Namespace{}
	if err := v.decoder.Decode(*req, ns); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if req.Operation == admissionv1.Update {
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}
	mode, present := ns.Labels[PlacementMode]
	oldMode, oldPresent := old.Labels[PlacementMode]
	if req.Operation == admissionv1.Create && present && (mode != PlacementModeEnabled || !placementAdmin(req)) {
		return admission.Denied("placement namespaces must be created by an authorized administrator")
	}
	if req.Operation == admissionv1.Update && (present != oldPresent || mode != oldMode) {
		return admission.Denied("placement mode is immutable for the life of the namespace")
	}
	return admission.Allowed("")
}

func placementFieldsChanged(old, next *ByoHost) bool {
	for _, key := range []string{PlacementGeneration, PlacementRole} {
		a, hasA := old.Labels[key]
		b, hasB := next.Labels[key]
		if a != b || hasA != hasB {
			return true
		}
	}
	a, hasA := old.Annotations[PlacementAuthorization]
	b, hasB := next.Annotations[PlacementAuthorization]
	return a != b || hasA != hasB
}

func placementDenial(message string) *admission.Response {
	response := admission.Denied(message)
	return &response
}

func (v *ByoHostValidator) validatePlacementUpdate(ctx context.Context, req *admission.Request, old, next *ByoHost) *admission.Response {
	changed := placementFieldsChanged(old, next)
	specChanged := !apiequality.Semantic.DeepEqual(old.Spec, next.Spec)
	if !changed && !specChanged {
		return nil
	}
	ns, err := PlacementNamespace(ctx, v.reader, req.Namespace)
	if err != nil {
		response := admission.Errored(http.StatusServiceUnavailable, err)
		return &response
	}
	claim := next.Spec.ByoMachineRef != nil && !apiequality.Semantic.DeepEqual(old.Spec.ByoMachineRef, next.Spec.ByoMachineRef)
	if changed {
		if response := verifyPlacementWrite(req, old, next, ns, claim); response != nil {
			return response
		}
	}
	if ns.Labels[PlacementMode] != PlacementModeEnabled && !placementPresent(old) && !placementPresent(next) {
		return nil
	}
	if old.Spec.ByoMachineRef != nil && HasExistingNodePlacement(old) {
		adoption, err := ReadAdoptedHostIdentity(old)
		if err != nil {
			return placementDenial(err.Error())
		}
		if changed || next.Spec.BootstrapSecret != nil || next.Spec.InstallationSecret != nil {
			return placementDenial("an attached existing Node must retain its adoption approval and cannot receive bootstrap or installer data")
		}
		if next.Spec.ResetRequested != old.Spec.ResetRequested || next.Spec.ByoMachineRef == nil {
			if err := verifyAdoptedHostDestroy(ctx, v.reader, adoption.PivotAuthority); err != nil {
				return placementDenial(err.Error())
			}
			machine := &ByoMachine{}
			ref := old.Spec.ByoMachineRef
			if err := v.reader.Get(ctx, client.ObjectKey{Namespace: old.Namespace, Name: ref.Name}, machine); err != nil ||
				machine.UID != ref.UID || machine.DeletionTimestamp.IsZero() {
				return placementDenial("adopted host reset or detach requires its attached ByoMachine to be deleting")
			}
		}
	}
	native := v.isNativePlacementWriter(req)
	// In-place upgrade has its own existing protected spec contract.
	before, after := old.Spec, next.Spec
	before.InPlaceUpgrade, after.InPlaceUpgrade = nil, nil
	if !native && !apiequality.Semantic.DeepEqual(before, after) {
		return placementDenial("only the native controller may update protected host claim fields")
	}
	if claim {
		return v.verifyPlacementClaim(ctx, old, next, ns)
	}
	return nil
}

func (v *ByoHostValidator) isNativePlacementWriter(req *admission.Request) bool {
	return !isHost(req) && req.SubResource == "" && v.claimUser != "" && req.UserInfo.Username == v.claimUser
}

func verifyPlacementWrite(req *admission.Request, old, next *ByoHost, ns *corev1.Namespace, claim bool) *admission.Response {
	if req.SubResource != "" || !placementAdmin(req) || claim || ns.Labels[PlacementMode] != PlacementModeEnabled {
		return placementDenial("placement changes require a separate administrator write in a placement namespace")
	}
	if placementPresent(next) {
		if old.Spec.ByoMachineRef != nil || next.Spec.ByoMachineRef != nil {
			return placementDenial("only a free host may be authorized for placement")
		}
		if _, err := decodePlacement(next, ns); err != nil {
			return placementDenial(err.Error())
		}
	}
	return nil
}

const placementSecretKind = "Secret"

func (v *ByoHostValidator) verifyPlacementClaim(ctx context.Context, old, next *ByoHost, ns *corev1.Namespace) *admission.Response {
	if old.Spec.ByoMachineRef != nil || old.UID == "" || old.UID != next.UID {
		return placementDenial("protected claims require a free host")
	}
	ref := next.Spec.ByoMachineRef
	bm := &ByoMachine{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: ref.Name}, bm); err != nil {
		return placementDenial(fmt.Sprintf("cannot verify claim consumer: %v", err))
	}
	if placement, err := decodePlacement(old, ns); err == nil && placement.Adoption != nil {
		if err := v.verifyExistingNodeClaim(ctx, old, next, ns, bm, placement); err != nil {
			return placementDenial(err.Error())
		}
		return nil
	}
	consumer, err := ResolvePlacementConsumer(ctx, v.reader, ns, bm)
	if err != nil {
		return placementDenial(fmt.Sprintf("cannot verify the live CAPI owner chain for the claim: %v", err))
	}
	if ref.UID != bm.UID || !consumer.Allows(old, ns) {
		return placementDenial("claim does not match the authorized host and live CAPI owner chain")
	}
	selector, err := metav1.LabelSelectorAsSelector(bm.Spec.Selector)
	if err != nil || !selector.Matches(labels.Set(old.Labels)) {
		return placementDenial("host does not match the live ByoMachine selector")
	}
	secret := next.Spec.BootstrapSecret
	if secret == nil || secret.Kind != placementSecretKind || secret.Namespace != ns.Name || secret.Name != consumer.BootstrapSecret {
		return placementDenial("bootstrap Secret differs from the verified Machine")
	}
	return nil
}
