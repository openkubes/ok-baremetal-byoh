// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"testing"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	controlplanev1 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const fixturePivotCoreActor = "system:serviceaccount:capi-system:capi-manager"

type bootstrapUpgradeFixture struct {
	guard         *ByoMachineAdmissionHandler
	before, after *unstructured.Unstructured
	machine       *clusterv1.Machine
	infra         *infrav1.ByoMachine
	slot, grant   *corev1.ConfigMap
	actor         string
	workerSet     *clusterv1.MachineSet
	reg           NamespaceRegistration
	stored        client.Client
}

func newBootstrapUpgradeFixture(t *testing.T, worker, cleanup bool) bootstrapUpgradeFixture {
	t.Helper()
	const namespace = "workload"
	f := bootstrapUpgradeFixture{reg: NamespaceRegistration{Protected: true, ClusterName: namespace, ClusterUID: "cluster-uid"},
		actor: pinnedPivotKCPUser}
	meta := func(name string, uid types.UID) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: name, UID: uid, ResourceVersion: "1"}
	}
	owner := func(version, kind, name string, uid types.UID) metav1.OwnerReference {
		return metav1.OwnerReference{APIVersion: version, Kind: kind, Name: name, UID: uid, Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true)}
	}
	kcp := &controlplanev1.KubeadmControlPlane{ObjectMeta: meta("control-plane", "kcp-uid")}
	kcp.OwnerReferences = []metav1.OwnerReference{owner(clusterv1.GroupVersion.String(), "Cluster", namespace, types.UID(f.reg.ClusterUID))}
	md := &clusterv1.MachineDeployment{ObjectMeta: meta("workers", "md-uid"), Spec: clusterv1.MachineDeploymentSpec{ClusterName: namespace}}
	f.workerSet = &clusterv1.MachineSet{ObjectMeta: meta("workers-2", "ms-uid"), Spec: clusterv1.MachineSetSpec{ClusterName: namespace}}
	f.workerSet.OwnerReferences = []metav1.OwnerReference{owner(clusterv1.GroupVersion.String(), "MachineDeployment", md.Name, md.UID)}
	f.workerSet.Spec.Template.Spec.Bootstrap.ConfigRef = clusterv1.ContractVersionedObjectReference{APIGroup: pivotBootstrapGroup, Kind: "KubeadmConfigTemplate", Name: "next-template"}
	f.machine = &clusterv1.Machine{ObjectMeta: meta("adopted", "machine-uid"), Spec: clusterv1.MachineSpec{
		ClusterName: namespace, Version: "v1.35.0", Bootstrap: clusterv1.Bootstrap{DataSecretName: ptr.To("historical-data"),
			ConfigRef: clusterv1.ContractVersionedObjectReference{APIGroup: pivotBootstrapGroup, Kind: pivotBootstrapKind, Name: "historical"}},
		InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: infrav1.GroupVersion.Group, Kind: "ByoMachine", Name: "original-infra"},
	}}
	f.machine.OwnerReferences = []metav1.OwnerReference{owner(controlplanev1.GroupVersion.String(), "KubeadmControlPlane", kcp.Name, kcp.UID)}
	f.machine.Annotations = map[string]string{infrav1.AdoptedNodeUID: "node-uid"}
	f.infra = &infrav1.ByoMachine{ObjectMeta: meta("original-infra", "infra-uid")}
	f.infra.OwnerReferences = []metav1.OwnerReference{owner(clusterv1.GroupVersion.String(), "Machine", f.machine.Name, f.machine.UID)}
	if cleanup {
		f.actor, f.machine.Spec.Version = fixturePivotCoreActor, "v1.35.1"
	} else {
		f.machine.Annotations[updateInProgressAnnotation] = ""
		f.infra.Annotations = map[string]string{updateInProgressAnnotation: ""}
	}
	data := validKCPGrantData()
	data[grantKeyTargetName], data[grantKeyTargetUID] = kcp.Name, string(kcp.UID)
	if worker {
		data = validMDGrantData()
		data[grantKeyTargetName], data[grantKeyTargetUID] = md.Name, string(md.UID)
		f.machine.OwnerReferences = []metav1.OwnerReference{owner(clusterv1.GroupVersion.String(), "MachineSet", f.workerSet.Name, f.workerSet.UID)}
		f.actor = fixturePivotCoreActor
	}
	data[grantKeyClusterUID], data[grantKeyMachineUID] = f.reg.ClusterUID, string(f.machine.UID)
	data[grantKeyFromVersion], data[grantKeyToVersion], data[GrantClaimKey] = "v1.35.0", "v1.35.1", "fixture-claim"
	f.grant = &corev1.ConfigMap{ObjectMeta: meta("okx-grant-test", "grant-uid"), Data: data}
	f.grant.Labels = map[string]string{GrantLabel: "true"}
	f.slot = &corev1.ConfigMap{ObjectMeta: meta("lifecycle-operation", "slot-uid"),
		Data: map[string]string{"phase": "idle", "managementUID": "management-uid", "epoch": "1"}}
	f.slot.Namespace = scaleOutSystemNamespace
	f.before = pivotBootstrapObject()
	f.before.SetName("historical")
	f.before.SetNamespace(namespace)
	f.before.SetUID("bootstrap-uid")
	f.before.SetResourceVersion("1")
	f.before.SetLabels(map[string]string{clusterv1.ClusterNameLabel: namespace})
	f.before.SetOwnerReferences([]metav1.OwnerReference{owner(clusterv1.GroupVersion.String(), "Machine", f.machine.Name, f.machine.UID)})
	annotations := map[string]string{clusterv1.PausedAnnotation: "", PivotBootstrapMachineAnnotation: f.machine.Name}
	if worker {
		annotations[clusterv1.TemplateClonedFromNameAnnotation] = "original-template"
		annotations[clusterv1.TemplateClonedFromGroupKindAnnotation] = "KubeadmConfigTemplate." + pivotBootstrapGroup
	}
	if cleanup {
		annotations[updateInProgressAnnotation] = ""
	}
	f.before.SetAnnotations(annotations)
	f.before.Object["spec"] = map[string]any{"format": "cloud-config"}
	f.after = f.before.DeepCopy()
	if cleanup {
		delete(annotations, updateInProgressAnnotation)
	} else {
		annotations[updateInProgressAnnotation] = ""
		if worker {
			annotations[clusterv1.TemplateClonedFromNameAnnotation] = "next-template"
		}
	}
	f.after.SetAnnotations(annotations)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clusterv1.AddToScheme, controlplanev1.AddToScheme, corev1.AddToScheme, infrav1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	f.stored = fake.NewClientBuilder().WithScheme(scheme).WithObjects(kcp, md, f.workerSet, f.machine, f.infra, f.before, f.slot, f.grant).Build()
	f.guard = &ByoMachineAdmissionHandler{scale: &scaleOutAdmission{capiUser: fixturePivotCoreActor},
		pivot: &pivotMachineAdmission{target: f.stored}, grants: KubernetesGrantReader{Reader: f.stored}}
	return f
}

func (f bootstrapUpgradeFixture) decision(t *testing.T, dryRun bool) Decision {
	t.Helper()
	old, err := f.before.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	next, err := f.after.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	decision, handled := f.guard.pivotBootstrap(context.Background(), &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Update, Resource: metav1.GroupVersionResource{Group: pivotBootstrapGroup, Version: "v1beta2", Resource: "kubeadmconfigs"},
		Name: f.before.GetName(), Namespace: f.before.GetNamespace(), OldObject: runtime.RawExtension{Raw: old}, Object: runtime.RawExtension{Raw: next},
		UserInfo: authenticationv1.UserInfo{Username: f.actor}, DryRun: ptr.To(dryRun),
	}}, f.reg)
	if !handled {
		t.Fatal("historical bootstrap update escaped the protected route")
	}
	return decision
}

func TestHistoricalBootstrapUpgradeHandshake(t *testing.T) {
	for _, test := range []struct {
		name            string
		worker, cleanup bool
	}{
		{name: "KCP marker"}, {name: "Machine cleanup of KCP marker", cleanup: true},
		{name: "MachineSet marker and template provenance", worker: true}, {name: "Machine cleanup of worker marker", worker: true, cleanup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBootstrapUpgradeFixture(t, test.worker, test.cleanup)
			for _, dryRun := range []bool{false, true} {
				if d := f.decision(t, dryRun); !d.Allowed {
					t.Fatalf("authorized handshake refused with dryRun=%v: %s", dryRun, d.Reason)
				}
			}
		})
	}
}

func TestHistoricalBootstrapUpgradeRejectsDifferentIntent(t *testing.T) {
	for _, test := range []struct {
		name    string
		mutate  func(*bootstrapUpgradeFixture) client.Object
		worker  bool
		cleanup bool
	}{
		{name: "foreign actor", mutate: func(f *bootstrapUpgradeFixture) client.Object { f.actor = "fixture-admin"; return nil }},
		{name: "core actor cannot start KCP", mutate: func(f *bootstrapUpgradeFixture) client.Object { f.actor = fixturePivotCoreActor; return nil }},
		{name: "KCP actor cannot clean up", cleanup: true, mutate: func(f *bootstrapUpgradeFixture) client.Object { f.actor = pinnedPivotKCPUser; return nil }},
		{name: "unclaimed grant", mutate: func(f *bootstrapUpgradeFixture) client.Object { delete(f.grant.Data, GrantClaimKey); return f.grant }},
		{name: "expired grant", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.grant.Data[grantKeyNotAfter] = time.Now().Add(-time.Minute).Format(time.RFC3339)
			return f.grant
		}},
		{name: "wrong Machine grant", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.grant.Data[grantKeyMachineUID] = "other"
			return f.grant
		}},
		{name: "missing infrastructure transition", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.grant.Data[grantKeyTransitions] = TransitionKCPSetInProgress
			return f.grant
		}},
		{name: "active transfer", mutate: func(f *bootstrapUpgradeFixture) client.Object { f.slot.Data["phase"] = "active"; return f.slot }},
		{name: "Machine marker missing", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			delete(f.machine.Annotations, updateInProgressAnnotation)
			return f.machine
		}},
		{name: "infra marker missing", mutate: func(f *bootstrapUpgradeFixture) client.Object { f.infra.Annotations = nil; return f.infra }},
		{name: "infra marker still present on cleanup", cleanup: true, mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.infra.Annotations = map[string]string{updateInProgressAnnotation: ""}
			return f.infra
		}},
		{name: "foreign infra owner", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.infra.OwnerReferences[0].UID = "other"
			return f.infra
		}},
		{name: "foreign worker template", worker: true, mutate: func(f *bootstrapUpgradeFixture) client.Object {
			annotations := f.after.GetAnnotations()
			annotations[clusterv1.TemplateClonedFromNameAnnotation] = "other"
			f.after.SetAnnotations(annotations)
			return nil
		}},
		{name: "new bootstrap spec", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.after.Object["spec"] = map[string]any{"format": "ignition"}
			return nil
		}},
		{name: "rearm bootstrap", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			f.after.Object["status"] = map[string]any{"dataSecretName": "new"}
			return nil
		}},
		{name: "unpause", mutate: func(f *bootstrapUpgradeFixture) client.Object {
			annotations := f.after.GetAnnotations()
			delete(annotations, clusterv1.PausedAnnotation)
			f.after.SetAnnotations(annotations)
			return nil
		}},
		{name: "replace owner", mutate: func(f *bootstrapUpgradeFixture) client.Object { f.after.SetOwnerReferences(nil); return nil }},
		{name: "replace object", mutate: func(f *bootstrapUpgradeFixture) client.Object { f.after.SetUID("replacement"); return nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newBootstrapUpgradeFixture(t, test.worker, test.cleanup)
			if changed := test.mutate(&f); changed != nil {
				if err := f.stored.Update(context.Background(), changed); err != nil {
					t.Fatal(err)
				}
			}
			if f.decision(t, true).Allowed {
				t.Fatal("the protected bootstrap change was authorized")
			}
		})
	}
}
