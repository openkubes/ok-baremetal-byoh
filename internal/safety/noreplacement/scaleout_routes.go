// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var scaleControllerUser = regexp.MustCompile(`^system:serviceaccount:[a-z0-9][a-z0-9-]*:[a-z0-9][a-z0-9-]*$`)

// SetProtectedScale is only called by the standalone Guard. The four
// principals are separate and must be configured together. Patch permission
// is supplied per operation on the single grant, never in the Guard's ClusterRole.
func (g *InPlaceGuards) SetProtectedScale(reader client.Reader, writer client.Writer, capiUser, byohUser, bootstrapUser, claimUser string) error {
	if capiUser == "" && byohUser == "" && bootstrapUser == "" && claimUser == "" {
		return nil
	}
	if reader == nil || writer == nil || !scaleControllerUser.MatchString(capiUser) ||
		!scaleControllerUser.MatchString(byohUser) || !scaleControllerUser.MatchString(claimUser) ||
		!scaleControllerUser.MatchString(bootstrapUser) || bootstrapUser == claimUser || bootstrapUser == capiUser ||
		bootstrapUser == byohUser || g.Grant.actors.resolve(bootstrapUser) != ActorOther ||
		capiUser == byohUser || byohUser == claimUser || capiUser == claimUser ||
		g.Grant.actors.resolve(claimUser) != ActorOther ||
		g.Grant.actors.resolve(capiUser) != ActorOther || g.Grant.actors.resolve(byohUser) != ActorOther {
		return fmt.Errorf("scale requires four distinct native principals outside the operator grant roles")
	}
	scale := &scaleOutAdmission{reader: reader, claimWriter: writer, capiUser: capiUser, byohUser: byohUser, bootstrapUser: bootstrapUser}
	g.Machine.scale, g.MachineSet.scale, g.ByoMachine.scale, g.Intent.scale = scale, scale, scale, scale
	g.Grant.scaleOutClaimUser = claimUser
	return nil
}

func (a *scaleOutAdmission) aux(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	if req.SubResource == "status" && req.Operation == admissionv1.Update &&
		req.Resource.Group == "bootstrap.cluster.x-k8s.io" && req.Resource.Version == "v1beta2" &&
		req.Resource.Resource == "kubeadmconfigs" {
		return a.bootstrapPublished(ctx, req, reg)
	}
	if req.SubResource != "" {
		return deny("unsupported join subresource")
	}
	switch {
	case req.Resource.Group == infrav1.GroupVersion.Group && req.Resource.Version == infrav1.GroupVersion.Version &&
		req.Resource.Resource == "byohosts" && req.Operation == admissionv1.Update:
		old, next, err := decodeScaleHosts(req)
		if err != nil {
			return deny(err.Error())
		}
		if reflect.DeepEqual(old.Spec.ByoMachineRef, next.Spec.ByoMachineRef) &&
			reflect.DeepEqual(old.Spec.BootstrapSecret, next.Spec.BootstrapSecret) &&
			reflect.DeepEqual(old.Spec.InstallationSecret, next.Spec.InstallationSecret) &&
			old.Spec.ResetRequested == next.Spec.ResetRequested {
			return allow()
		}
		return a.hostJoin(ctx, req, reg, old, next)
	case req.Resource.Group == "bootstrap.cluster.x-k8s.io" && req.Resource.Version == "v1beta2" &&
		req.Resource.Resource == "kubeadmconfigs":
		switch req.Operation {
		case admissionv1.Create:
			return a.cloneCreate(ctx, req, reg)
		case admissionv1.Update:
			return a.bootstrapOwnerUpdate(ctx, req, reg)
		default:
			return deny("protected prerequisite deletion requires decommission")
		}
	case req.Resource.Group == infrav1.GroupVersion.Group && req.Resource.Version == infrav1.GroupVersion.Version &&
		req.Resource.Resource == "k8sinstallerconfigs":
		switch req.Operation {
		case admissionv1.Create:
			return a.installerCreate(ctx, req, reg)
		case admissionv1.Update:
			return a.installerUpdate(ctx, req, reg)
		default:
			return deny("protected installer deletion requires decommission")
		}
	default:
		return deny("unsupported protected scale prerequisite")
	}
}

func stableClone(req *admission.Request) Decision {
	old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if old.UnmarshalJSON(req.OldObject.Raw) != nil || next.UnmarshalJSON(req.Object.Raw) != nil ||
		old.GetName() != req.Name || old.GetNamespace() != req.Namespace {
		return deny("invalid protected prerequisite update")
	}
	old.SetManagedFields(nil)
	next.SetManagedFields(nil)
	if !reflect.DeepEqual(old.Object, next.Object) {
		return deny("protected prerequisite update changes its original identity or content")
	}
	return allow()
}

func (a *scaleOutAdmission) bootstrapOwnerUpdate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	if decision := stableClone(req); decision.Allowed {
		return decision
	}
	if req.UserInfo.Username == a.bootstrapUser && a.bootstrapUser != "" {
		return a.bootstrapDiscovery(ctx, req, reg)
	}
	live, err := a.joining(ctx, req, reg, a.capiUser)
	if err != nil {
		return deny(err.Error())
	}
	old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if old.UnmarshalJSON(req.OldObject.Raw) != nil || next.UnmarshalJSON(req.Object.Raw) != nil {
		return deny("invalid native bootstrap owner handoff")
	}
	return a.finish(live, verifyScaleOutCloneOwner(live.claim, live.set, live.machine, old, next))
}

func (a *scaleOutAdmission) installerCreate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	live, err := a.joining(ctx, req, reg, a.byohUser)
	if err != nil {
		return deny(err.Error())
	}
	var next infrav1.K8sInstallerConfig
	u := &unstructured.Unstructured{}
	if u.UnmarshalJSON(req.Object.Raw) != nil || runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &next) != nil ||
		next.Name != req.Name || next.Namespace != req.Namespace || next.Name != live.claim.Name || next.DeletionTimestamp != nil {
		return deny("installer CREATE differs from the admitted Machine")
	}
	b := &infrav1.ByoMachine{}
	if err := a.reader.Get(ctx, client.ObjectKeyFromObject(&next), b); err != nil {
		return deny(err.Error())
	}
	ref := b.Spec.InstallerRef
	if b.UID != live.claim.InfraUID || !liveScaleParent(b, live.machine, "Machine") || !liveScaleParentInfra(&next, b) ||
		ref == nil || ref.Kind != "K8sInstallerConfigTemplate" || ref.APIVersion != infrav1.GroupVersion.String() ||
		ref.Namespace != req.Namespace {
		return deny("installer template or ownership differs from the claimed ByoMachine")
	}
	template := scaleObject(infrav1.GroupVersion.Group, infrav1.GroupVersion.Version, ref.Kind)
	if err := a.reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, template); err != nil {
		return deny(err.Error())
	}
	spec, ok, err := unstructured.NestedMap(template.Object, "spec", "template", "spec")
	version, _, _ := strings.Cut(live.machine.Spec.Version, "+")
	if err != nil || !ok || !template.GetDeletionTimestamp().IsZero() || !reflect.DeepEqual(spec, u.Object["spec"]) ||
		next.Labels[clusterv1.ClusterNameLabel] != live.cluster.Name || next.Annotations[infrav1.K8sVersionAnnotation] != version {
		return deny("installer CREATE diverges from its native verified template and version")
	}
	return a.finish(live, allow())
}

func (a *scaleOutAdmission) installerUpdate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	if decision := stableClone(req); decision.Allowed {
		return decision
	}
	live, err := a.joining(ctx, req, reg, a.byohUser)
	if err != nil {
		return deny(err.Error())
	}
	infra := &infrav1.ByoMachine{}
	if err := a.reader.Get(ctx, client.ObjectKeyFromObject(live.machine), infra); err != nil ||
		infra.UID != live.claim.InfraUID || !liveScaleParent(infra, live.machine, "Machine") {
		return deny("installer update lacks the original claimed ByoMachine")
	}
	installer, err := a.joinInstaller(ctx, live, infra)
	if err != nil {
		return deny(err.Error())
	}
	old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	if old.UnmarshalJSON(req.OldObject.Raw) != nil || next.UnmarshalJSON(req.Object.Raw) != nil ||
		req.Name != installer.Name || old.GetName() != installer.Name || old.GetNamespace() != installer.Namespace ||
		old.GetUID() != installer.UID || old.GetResourceVersion() != installer.ResourceVersion || len(old.GetFinalizers()) != 0 {
		return deny("installer finalizer update differs from original live installer")
	}
	old.SetFinalizers([]string{infrav1.K8sInstallerConfigFinalizer})
	old.SetManagedFields(nil)
	next.SetManagedFields(nil)
	if !reflect.DeepEqual(old.Object, next.Object) {
		return deny("native installer update may only add the pinned finalizer")
	}
	return a.finish(live, allow())
}
