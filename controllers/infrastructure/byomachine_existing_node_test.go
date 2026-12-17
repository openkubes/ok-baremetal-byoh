// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"strings"
	"testing"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestExistingMachineWaitsForVerifiedHostAttachment(t *testing.T) {
	const namespace = "protected-workload"
	const providerID = "byoh://worker/existing"
	for _, identity := range []string{"machine provider ID", "infrastructure provider ID", "existing Node reference"} {
		t.Run(identity, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			if err := infrav1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := clusterv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace}}
			cluster.Spec.InfrastructureRef.Name = "workload-infra"
			cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
			infra := &infrav1.ByoCluster{ObjectMeta: metav1.ObjectMeta{Name: "workload-infra", Namespace: namespace}}
			machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: namespace, UID: "target-machine"}}
			machine.Spec.ClusterName = cluster.Name
			machine.Spec.Bootstrap.DataSecretName = ptr.To("historical-bootstrap")
			bm := &infrav1.ByoMachine{ObjectMeta: metav1.ObjectMeta{
				Name: "worker-infra", Namespace: namespace, UID: "target-infra",
				Labels: map[string]string{clusterv1.ClusterNameLabel: cluster.Name},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: machine.Name, UID: machine.UID,
				}},
			}}
			// Historical installer and bootstrap references must remain inert.
			bm.Spec.InstallerRef = &corev1.ObjectReference{Kind: "K8sInstallerConfig", Name: "historical-installer"}
			bm.Status.Ready = true
			switch identity {
			case "machine provider ID":
				machine.Spec.ProviderID = providerID
			case "infrastructure provider ID":
				bm.Spec.ProviderID = providerID
			case "existing Node reference":
				machine.Status.NodeRef.Name = "worker"
			}
			free := &infrav1.ByoHost{ObjectMeta: metav1.ObjectMeta{Name: "spare", Namespace: namespace}}
			stale := &infrav1.ByoHost{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: namespace}}
			stale.Spec.ByoMachineRef = &infrav1.ByoMachineReference{Name: bm.Name, UID: "source-infra"}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, infra, machine, bm, free, stale).
				WithIndex(&infrav1.ByoHost{}, byoHostByoMachineNameField, byoHostByoMachineName).
				WithStatusSubresource(bm).Build()
			r := &ByoMachineReconciler{Client: api}
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bm)}); err != nil {
				t.Fatal(err)
			}
			if err := api.Get(ctx, client.ObjectKeyFromObject(bm), bm); err != nil {
				t.Fatal(err)
			}
			if bm.Status.Ready || v1beta1conditions.GetReason(bm, infrav1.BYOHostReady) != infrav1.ExistingNodeNeedsAttachmentReason {
				t.Fatalf("expected the existing Machine to wait for reattachment, got %+v", bm.Status)
			}
			if err := api.Get(ctx, client.ObjectKeyFromObject(free), free); err != nil {
				t.Fatal(err)
			}
			if err := api.Get(ctx, client.ObjectKeyFromObject(stale), stale); err != nil {
				t.Fatal(err)
			}
			if free.Spec != (infrav1.ByoHostSpec{}) || stale.Spec.ByoMachineRef == nil ||
				stale.Spec.ByoMachineRef.UID != "source-infra" || stale.Spec.BootstrapSecret != nil || stale.Spec.ResetRequested {
				t.Fatal("existing Machine reconciliation changed a free or previously attached host")
			}
		})
	}
}

func TestAttachedExistingMachineCannotRewriteWorkloadNodeIdentity(t *testing.T) {
	const namespace = "protected-workload"
	const recorded = "byoh://worker/recorded"
	for _, test := range []struct {
		name, provider, seal          string
		uid                           types.UID
		adopted, ready, stale, failed bool
	}{
		{name: "legacy original", provider: recorded, uid: "sealed-node", ready: true},
		{name: "legacy different provider", provider: "byoh://worker/replacement", uid: "sealed-node", failed: true},
		{name: "legacy blank provider", uid: "sealed-node", failed: true},
		{name: "sealed original", provider: recorded, uid: "sealed-node", seal: "sealed-node", adopted: true, ready: true},
		{name: "sealed same-name replacement", provider: recorded, uid: "replacement-node", seal: "sealed-node", adopted: true, failed: true},
		{name: "invalid empty seal", provider: recorded, uid: "sealed-node", adopted: true, failed: true},
		{name: "sealed attachment exists only in the cache", provider: recorded, uid: "sealed-node", seal: "sealed-node", adopted: true, stale: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{infrav1.AddToScheme, clusterv1.AddToScheme, corev1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace}}
			cluster.Spec.InfrastructureRef.Name = "workload-infra"
			cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
			infra := &infrav1.ByoCluster{ObjectMeta: metav1.ObjectMeta{Name: "workload-infra", Namespace: namespace}}
			machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: namespace, UID: "target-machine"}}
			machine.Spec.ClusterName = cluster.Name
			machine.Spec.ProviderID = recorded
			machine.Status.NodeRef.Name = "worker"
			if test.adopted {
				machine.Annotations = map[string]string{infrav1.AdoptedNodeUID: test.seal}
			}
			bm := &infrav1.ByoMachine{ObjectMeta: metav1.ObjectMeta{
				Name: "worker-infra", Namespace: namespace, UID: "target-infra",
				Labels: map[string]string{clusterv1.ClusterNameLabel: cluster.Name},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: machine.Name, UID: machine.UID,
				}},
			}}
			bm.Spec.ProviderID = recorded
			bm.Spec.InstallerRef = &corev1.ObjectReference{Kind: "K8sInstallerConfig", Name: "historical-installer"}
			bm.Status.Ready = true
			host := &infrav1.ByoHost{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: namespace}}
			host.Spec.ByoMachineRef = &infrav1.ByoMachineReference{Name: bm.Name, UID: bm.UID}
			workloadNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: host.Name, Namespace: host.Namespace, UID: test.uid},
				Spec: corev1.NodeSpec{ProviderID: test.provider}}
			workload := fake.NewClientBuilder().WithScheme(scheme).WithObjects(workloadNode).Build()
			mgt := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, infra, machine, bm, host).
				WithIndex(&infrav1.ByoHost{}, byoHostByoMachineNameField, byoHostByoMachineName).
				WithStatusSubresource(bm).Build()
			var live client.Reader = mgt
			if test.stale {
				live = fake.NewClientBuilder().WithScheme(scheme).Build()
			}
			r := &ByoMachineReconciler{Client: mgt, PlacementReader: live, Recorder: events.NewFakeRecorder(8),
				ClusterCache: clustercache.NewFakeClusterCache(workload, client.ObjectKeyFromObject(cluster))}
			if err := workload.Get(ctx, client.ObjectKeyFromObject(workloadNode), workloadNode); err != nil {
				t.Fatal(err)
			}
			before := workloadNode.ResourceVersion
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bm)})
			if (err != nil) != test.failed {
				t.Fatalf("unexpected result for workload provider ID %q and Node UID %q: %v", test.provider, test.uid, err)
			}
			if err := mgt.Get(ctx, client.ObjectKeyFromObject(bm), bm); err != nil {
				t.Fatal(err)
			}
			if err := mgt.Get(ctx, client.ObjectKeyFromObject(host), host); err != nil {
				t.Fatal(err)
			}
			if err := workload.Get(ctx, client.ObjectKeyFromObject(workloadNode), workloadNode); err != nil {
				t.Fatal(err)
			}
			if bm.Spec.ProviderID != recorded || bm.Status.Ready != test.ready ||
				workloadNode.ResourceVersion != before || workloadNode.Spec.ProviderID != test.provider ||
				host.Spec.InstallationSecret != nil || host.Spec.BootstrapSecret != nil || host.Spec.ResetRequested {
				t.Fatal("existing attachment changed workload identity, bootstrap state, or readiness incorrectly")
			}
		})
	}
}

func TestExistingMachineRejectsAmbiguousHostAttachment(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := infrav1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	machine := &infrav1.ByoMachine{ObjectMeta: metav1.ObjectMeta{
		Name: "worker-infra", Namespace: "protected-workload", UID: "target-infra",
	}}
	first := &infrav1.ByoHost{ObjectMeta: metav1.ObjectMeta{Name: "worker-a", Namespace: machine.Namespace}}
	first.Spec.ByoMachineRef = &infrav1.ByoMachineReference{Name: machine.Name, UID: machine.UID}
	second := first.DeepCopy()
	second.Name = "worker-b"
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second).
		WithIndex(&infrav1.ByoHost{}, byoHostByoMachineNameField, byoHostByoMachineName).Build()
	r := &ByoMachineReconciler{Client: api}
	if host, err := r.FetchAttachedByoHost(context.Background(), machine); host != nil || err == nil ||
		!strings.Contains(err.Error(), "multiple ByoHost attachments") {
		t.Fatalf("expected ambiguous attachments to stop reconciliation, got host=%v err=%v", host, err)
	}
}
