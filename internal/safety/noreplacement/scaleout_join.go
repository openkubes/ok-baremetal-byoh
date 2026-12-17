// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func (a *scaleOutAdmission) joining(ctx context.Context, req *admission.Request, reg NamespaceRegistration, user string) (*scaleOutLive, error) {
	if user == "" || req.UserInfo.Username != user || req.SubResource != "" {
		return nil, errors.New("join requires the verified native controller principal")
	}
	return readScaleOutLive(ctx, a.reader, req.Namespace, reg, a.now(), true)
}

func (a *scaleOutAdmission) joinedClones(ctx context.Context, live *scaleOutLive) (*unstructured.Unstructured, *infrav1.ByoMachine, error) {
	bootstrap := scaleObject("bootstrap.cluster.x-k8s.io", "v1beta2", "KubeadmConfig")
	infra := &infrav1.ByoMachine{}
	key := client.ObjectKeyFromObject(live.machine)
	if err := a.reader.Get(ctx, key, bootstrap); err != nil {
		return nil, nil, err
	}
	if err := a.reader.Get(ctx, key, infra); err != nil {
		return nil, nil, err
	}
	if bootstrap.GetUID() != live.claim.BootstrapUID || infra.UID != live.claim.InfraUID ||
		!liveScaleParent(bootstrap, live.machine, "Machine") || !liveScaleParent(infra, live.machine, "Machine") {
		return nil, nil, errors.New("join prerequisite identity or ownership changed")
	}
	return bootstrap, infra, nil
}

func (a *scaleOutAdmission) machineJoin(ctx context.Context, req *admission.Request, reg NamespaceRegistration, old, next *clusterv1.Machine) Decision {
	live, err := a.joining(ctx, req, reg, a.capiUser)
	if err != nil {
		return deny(err.Error())
	}
	if old.ResourceVersion != live.machine.ResourceVersion || old.UID != live.machine.UID {
		return deny("Machine changed during join admission")
	}
	boot, infra, err := a.joinedClones(ctx, live)
	if err != nil {
		return deny(err.Error())
	}
	secret, _, _ := unstructured.NestedString(boot.Object, "status", "dataSecretName")
	var providerID string
	ref := live.host.Spec.ByoMachineRef
	if ref != nil && ref.UID == live.claim.InfraUID && ref.Name == live.claim.Name && scaleProviderID(infra.Spec.ProviderID, live.host.Name) {
		providerID = infra.Spec.ProviderID
	}
	return a.finish(live, verifyScaleOutMachineJoin(live.claim, old, next, &secret, providerID))
}

func (a *scaleOutAdmission) hostJoin(ctx context.Context, req *admission.Request, reg NamespaceRegistration, old, next *infrav1.ByoHost) Decision {
	live, err := a.joining(ctx, req, reg, a.byohUser)
	if err != nil {
		return deny(err.Error())
	}
	if old.UID != live.host.UID || old.Name != live.host.Name || old.Namespace != live.host.Namespace ||
		old.ResourceVersion != live.host.ResourceVersion || old.UID != next.UID || old.Name != next.Name ||
		old.Namespace != next.Namespace || next.DeletionTimestamp != nil {
		return deny("ByoHost differs from the reserved live scale host")
	}
	boot, infra, err := a.joinedClones(ctx, live)
	if err != nil {
		return deny(err.Error())
	}
	expected := old.Spec.DeepCopy()
	claimed := infrav1.ByoMachineReference{Name: live.claim.Name, UID: live.claim.InfraUID}
	secret, _, _ := unstructured.NestedString(boot.Object, "status", "dataSecretName")
	bootstrap := corev1.ObjectReference{Kind: "Secret", Namespace: old.Namespace, Name: secret}
	if secret == "" || live.machine.Spec.Bootstrap.DataSecretName == nil ||
		*live.machine.Spec.Bootstrap.DataSecretName != secret || old.Spec.ResetRequested || old.Spec.InPlaceUpgrade != nil {
		return deny("ByoHost lacks the verified native bootstrap reference")
	}
	switch {
	case old.Spec.ByoMachineRef == nil && old.Spec.BootstrapSecret == nil && old.Spec.InstallationSecret == nil:
		if infrav1.HasExistingNodeIdentity(live.machine, infra) {
			return deny("a provisioned Machine cannot claim a fresh scale-out host")
		}
		expected.ByoMachineRef, expected.BootstrapSecret = &claimed, &bootstrap
	case old.Spec.ByoMachineRef != nil && *old.Spec.ByoMachineRef == claimed &&
		old.Spec.BootstrapSecret != nil && *old.Spec.BootstrapSecret == bootstrap && old.Spec.InstallationSecret == nil:
		installer, err := a.joinInstaller(ctx, live, infra)
		if err != nil {
			return deny(err.Error())
		}
		ref := installer.Status.InstallationSecret
		// The native installer publishes namespace and name without Kind.
		// Require the request to copy that exact typed reference below.
		if !installer.Status.Ready || ref == nil || (ref.Kind != "" && ref.Kind != "Secret") || ref.Namespace != old.Namespace ||
			ref.Name != live.claim.Name+"-installation" {
			return deny("installer has not published the exact native installation reference")
		}
		expected.InstallationSecret = ref
	default:
		return deny("ByoHost update is outside the authorized attach or installation transition")
	}
	if !reflect.DeepEqual(*expected, next.Spec) || !reflect.DeepEqual(old.Labels, next.Labels) ||
		!reflect.DeepEqual(old.Annotations, next.Annotations) || !reflect.DeepEqual(old.OwnerReferences, next.OwnerReferences) ||
		!reflect.DeepEqual(old.Finalizers, next.Finalizers) {
		return deny("BYOH join update changes fields beyond the native attachment or installation reference")
	}
	return a.finish(live, allow())
}

func (a *scaleOutAdmission) joinInstaller(ctx context.Context, live *scaleOutLive, infra *infrav1.ByoMachine) (*infrav1.K8sInstallerConfig, error) {
	installer := &infrav1.K8sInstallerConfig{}
	if err := a.reader.Get(ctx, client.ObjectKeyFromObject(live.machine), installer); err != nil {
		return nil, err
	}
	if installer.DeletionTimestamp != nil || infra.Spec.InstallerRef == nil ||
		!liveScaleParentInfra(installer, infra) {
		return nil, errors.New("installer does not belong to the claimed infrastructure")
	}
	return installer, nil
}

func liveScaleParentInfra(installer *infrav1.K8sInstallerConfig, infra *infrav1.ByoMachine) bool {
	refs := installer.OwnerReferences
	return len(refs) == 1 && refs[0].UID == infra.UID && refs[0].Name == infra.Name &&
		refs[0].APIVersion == infrav1.GroupVersion.String() && refs[0].Kind == "ByoMachine" &&
		refs[0].Controller != nil && *refs[0].Controller
}

func scaleProviderID(id, host string) bool {
	suffix, ok := strings.CutPrefix(id, "byoh://"+host+"/")
	return ok && suffix != "" && !strings.Contains(suffix, "/")
}

func (a *scaleOutAdmission) infraJoin(ctx context.Context, req *admission.Request, reg NamespaceRegistration,
	old, next *unstructured.Unstructured,
) Decision {
	if req.UserInfo.Username == a.capiUser {
		live, err := a.joining(ctx, req, reg, a.capiUser)
		if err != nil {
			return deny(err.Error())
		}
		return a.finish(live, verifyScaleOutCloneOwner(live.claim, live.set, live.machine, old, next))
	}
	live, err := a.joining(ctx, req, reg, a.byohUser)
	if err != nil {
		return deny(err.Error())
	}
	if old.GetUID() != live.claim.InfraUID || old.GetName() != live.claim.Name ||
		!liveScaleParent(old, live.machine, "Machine") {
		return deny("infrastructure join requires the claimed live ByoMachine")
	}
	expected := old.DeepCopy()
	if len(old.GetFinalizers()) == 0 && reflect.DeepEqual(next.GetFinalizers(), []string{infrav1.MachineFinalizer}) {
		expected.SetFinalizers(next.GetFinalizers())
	}
	oldID, _, _ := unstructured.NestedString(old.Object, "spec", "providerID")
	id, _, _ := unstructured.NestedString(next.Object, "spec", "providerID")
	ref := live.host.Spec.ByoMachineRef
	if oldID == "" && id != "" && scaleProviderID(id, live.host.Name) &&
		ref != nil && ref.UID == live.claim.InfraUID && ref.Name == live.claim.Name {
		// The CRD storage strategy increments generation for a spec change
		// before invoking validating admission.
		if next.GetGeneration() == old.GetGeneration()+1 {
			expected.SetGeneration(next.GetGeneration())
		}
		if err := unstructured.SetNestedField(expected.Object, id, "spec", "providerID"); err != nil {
			return deny("could not validate the native provider ID transition")
		}
	}
	actual := next.DeepCopy()
	for _, u := range []*unstructured.Unstructured{expected, actual} {
		u.SetManagedFields(nil)
	}
	if !reflect.DeepEqual(expected.Object, actual.Object) {
		return deny("native ByoMachine join may only set its finalizer or original host provider ID")
	}
	return a.finish(live, allow())
}

func decodeScaleHosts(req *admission.Request) (*infrav1.ByoHost, *infrav1.ByoHost, error) {
	var old, next infrav1.ByoHost
	if err := json.Unmarshal(req.OldObject.Raw, &old); err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(req.Object.Raw, &next); err != nil {
		return nil, nil, err
	}
	if old.Name != req.Name || old.Namespace != req.Namespace {
		return nil, nil, errors.New("ByoHost admission identity differs")
	}
	return &old, &next, nil
}
