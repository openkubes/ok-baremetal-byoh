// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"errors"
	"reflect"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	kubeadmToken = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)
	kubeadmCA    = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

func (a *scaleOutAdmission) bootstrapDiscovery(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	if req.SubResource != "" {
		return deny("discovery is a spec update")
	}
	live, old, next, err := a.claimedBootstrap(ctx, req, reg)
	if err != nil {
		return deny(err.Error())
	}
	return a.finish(live, verifyScaleDiscovery(old, next, live.cluster.Spec.ControlPlaneEndpoint.String()))
}

func (a *scaleOutAdmission) bootstrapPublished(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if old.UnmarshalJSON(req.OldObject.Raw) != nil || next.UnmarshalJSON(req.Object.Raw) != nil {
		return deny("invalid bootstrap status update")
	}
	previous, _, oldErr := unstructured.NestedString(old.Object, "status", "dataSecretName")
	requested, _, nextErr := unstructured.NestedString(next.Object, "status", "dataSecretName")
	if oldErr != nil || nextErr != nil {
		return deny("invalid bootstrap data Secret reference")
	}
	if previous == requested {
		return allow()
	}
	live, stored, _, err := a.claimedBootstrap(ctx, req, reg)
	if err != nil {
		return deny(err.Error())
	}
	if previous != "" || requested != live.claim.Name {
		return deny("native bootstrap cannot replace or redirect the published data Secret")
	}
	// The pinned reconciler patches status even when the spec patch fails.
	// Keep the generated data out of the Machine's join path until discovery is persisted.
	return a.finish(live, verifyScaleDiscovery(stored, stored, live.cluster.Spec.ControlPlaneEndpoint.String()))
}

func (a *scaleOutAdmission) claimedBootstrap(ctx context.Context, req *admission.Request, reg NamespaceRegistration) (
	*scaleOutLive, *unstructured.Unstructured, *unstructured.Unstructured, error,
) {
	if a.bootstrapUser == "" || req.UserInfo.Username != a.bootstrapUser {
		return nil, nil, nil, errors.New("bootstrap requires the verified native controller principal")
	}
	live, err := readScaleOutLive(ctx, a.reader, req.Namespace, reg, a.now(), true)
	if err != nil {
		return nil, nil, nil, err
	}
	old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if old.UnmarshalJSON(req.OldObject.Raw) != nil || next.UnmarshalJSON(req.Object.Raw) != nil ||
		req.Name != live.claim.Name || old.GetName() != live.claim.Name ||
		old.GetNamespace() != req.Namespace || old.GetUID() != live.claim.BootstrapUID ||
		!liveScaleParent(old, live.machine, "Machine") {
		return nil, nil, nil, errors.New("native discovery is outside the claimed bootstrap and Machine identity")
	}
	ref := live.machine.Spec.Bootstrap.ConfigRef
	if ref.Name != req.Name || ref.Kind != "KubeadmConfig" || ref.APIGroup != "bootstrap.cluster.x-k8s.io" ||
		!live.cluster.Spec.ControlPlaneEndpoint.IsValid() {
		return nil, nil, nil, errors.New("native discovery has no verified workload endpoint or bootstrap reference")
	}
	stored := scaleObject(ref.APIGroup, "v1beta2", ref.Kind)
	if err := a.reader.Get(ctx, client.ObjectKeyFromObject(old), stored); err != nil ||
		stored.GetUID() != old.GetUID() || stored.GetResourceVersion() != old.GetResourceVersion() ||
		!liveScaleParent(stored, live.machine, "Machine") {
		return nil, nil, nil, errors.New("native discovery bootstrap identity or version changed")
	}
	return live, stored, next, nil
}

func verifyScaleDiscovery(old, next *unstructured.Unstructured, endpoint string) Decision {
	path := []string{"spec", "joinConfiguration", "discovery", "bootstrapToken"}
	previous, _, oldErr := unstructured.NestedMap(old.Object, path...)
	want, found, err := unstructured.NestedMap(next.Object, path...)
	if oldErr != nil || err != nil || !found {
		return deny("invalid native bootstrap discovery")
	}
	for key, value := range want {
		if reflect.DeepEqual(previous[key], value) {
			continue
		}
		switch key {
		case "apiServerEndpoint", "token":
			if previous[key] != nil && previous[key] != "" {
				return deny("native discovery may not replace an existing endpoint or token")
			}
		case "caCertHashes":
			if hashes, exists := previous[key].([]any); exists && len(hashes) != 0 {
				return deny("native discovery may not replace existing CA pins")
			}
		default:
			return deny("native discovery attempts to change an unauthorized field")
		}
	}
	for key := range previous {
		if _, ok := want[key]; !ok {
			return deny("native discovery may not remove existing fields")
		}
	}
	token, _ := want["token"].(string)
	hashes, _ := want["caCertHashes"].([]any)
	if endpoint == "" || want["apiServerEndpoint"] != endpoint || !kubeadmToken.MatchString(token) || len(hashes) == 0 ||
		(want["unsafeSkipCAVerification"] != nil && want["unsafeSkipCAVerification"] != false) {
		return deny("native discovery requires the live endpoint, a bounded-format token and CA pins")
	}
	for _, entry := range hashes {
		hash, ok := entry.(string)
		if !ok || !kubeadmCA.MatchString(hash) {
			return deny("invalid native bootstrap CA pin")
		}
	}
	if _, found, err := unstructured.NestedFieldNoCopy(next.Object, "spec", "joinConfiguration", "discovery", "file"); found || err != nil {
		return deny("file discovery is outside the protected worker contract")
	}
	expected := old.DeepCopy()
	if err := unstructured.SetNestedMap(expected.Object, want, path...); err != nil {
		return deny("cannot construct the exact native discovery transition")
	}
	// The CRD storage strategy increments generation for spec changes.
	if next.GetGeneration() == old.GetGeneration()+1 {
		expected.SetGeneration(next.GetGeneration())
	}
	actual := next.DeepCopy()
	expected.SetManagedFields(nil)
	actual.SetManagedFields(nil)
	if !reflect.DeepEqual(expected.Object, actual.Object) {
		return deny("native bootstrap update changes content beyond discovery")
	}
	return allow()
}
