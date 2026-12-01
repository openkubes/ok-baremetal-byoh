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

func (v *ByoHostValidator) PlacementNamespaceAdmission(_ context.Context, req admission.Request) admission.Response {
	ns, old := &corev1.Namespace{}, &corev1.Namespace{}
	if err := v.decoder.Decode(req, ns); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if req.Operation == admissionv1.Update {
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}
	mode, present := ns.Labels[PlacementMode]
	oldMode, oldPresent := old.Labels[PlacementMode]
	if req.Operation == admissionv1.Create && present && (mode != "true" || !placementAdmin(&req)) {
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

func (v *ByoHostValidator) validatePlacementUpdate(ctx context.Context, req *admission.Request, old, next *ByoHost) *admission.Response {
	changed := placementFieldsChanged(old, next)
	// Retaining or releasing an existing reference is not a new claim.
	claim := next.Spec.ByoMachineRef != nil && !apiequality.Semantic.DeepEqual(old.Spec.ByoMachineRef, next.Spec.ByoMachineRef)
	specChanged := !apiequality.Semantic.DeepEqual(old.Spec, next.Spec)
	if !changed && !specChanged {
		return nil
	}
	deny := func(message string) *admission.Response {
		res := admission.Denied(message)
		return &res
	}
	ns, err := PlacementNamespace(ctx, v.reader, req.Namespace)
	if err != nil {
		res := admission.Errored(http.StatusServiceUnavailable, err)
		return &res
	}
	if changed {
		if req.SubResource != "" || !placementAdmin(req) || claim || ns.Labels[PlacementMode] != "true" {
			return deny("placement changes require a separate administrator write in a placement namespace")
		}
		if placementPresent(next) {
			if old.Spec.ByoMachineRef != nil || next.Spec.ByoMachineRef != nil {
				return deny("only a free host may be authorized for placement")
			}
			if _, err := decodePlacement(next, ns); err != nil {
				return deny(err.Error())
			}
		}
	}
	if ns.Labels[PlacementMode] != "true" && !placementPresent(old) && !placementPresent(next) {
		return nil
	}
	if specChanged && (isHost(req) || req.SubResource != "" || v.claimUser == "" || req.UserInfo.Username != v.claimUser) {
		// In-place upgrade has its own existing protected spec contract.
		before, after := old.Spec, next.Spec
		before.InPlaceUpgrade, after.InPlaceUpgrade = nil, nil
		if !apiequality.Semantic.DeepEqual(before, after) {
			return deny("only the native controller may update protected host claim fields")
		}
	}
	if !claim {
		return nil
	}
	if isHost(req) || req.SubResource != "" || v.claimUser == "" || req.UserInfo.Username != v.claimUser ||
		old.Spec.ByoMachineRef != nil || old.UID == "" || old.UID != next.UID {
		return deny("protected claims require the native controller and a free host")
	}
	ref := next.Spec.ByoMachineRef
	bm := &ByoMachine{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: ref.Name}, bm); err != nil {
		return deny(fmt.Sprintf("cannot verify claim consumer: %v", err))
	}
	consumer, err := ResolvePlacementConsumer(ctx, v.reader, ns, bm)
	if err != nil || ref.UID != bm.UID || !consumer.Allows(old, ns) {
		return deny("claim does not match the authorized host and live CAPI owner chain")
	}
	selector, err := metav1.LabelSelectorAsSelector(bm.Spec.Selector)
	if err != nil || !selector.Matches(labels.Set(old.Labels)) {
		return deny("host does not match the live ByoMachine selector")
	}
	secret := next.Spec.BootstrapSecret
	if secret == nil || secret.Kind != "Secret" || secret.Namespace != ns.Name || secret.Name != consumer.BootstrapSecret {
		return deny("bootstrap Secret differs from the verified Machine")
	}
	return nil
}
