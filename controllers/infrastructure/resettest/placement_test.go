// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package resettest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	byoh "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	"github.com/openkubes/ok-baremetal-byoh/test/builder"
)

//nolint:funlen // Run the two independent scopes and races against the same disposable API server.
func TestPlacementNativeClaimAndFencing(t *testing.T) {
	s := start(t, true)
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(20 * time.Second)
	const name = "test-host"
	for _, namespaceName := range []string{"placement-a", "placement-b"} {
		gen := namespaceName + "-first"
		role, invalidRole := "worker", "control-plane"
		if namespaceName == "placement-b" {
			role, invalidRole = invalidRole, role
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName, Labels: map[string]string{byoh.PlacementMode: byoh.PlacementModeEnabled}}}
		g.Eventually(func() error { return s.admin.Create(s.ctx, ns) }).Should(Succeed())
		withoutMode := ns.DeepCopy()
		delete(withoutMode.Labels, byoh.PlacementMode)
		g.Expect(s.admin.Update(s.ctx, withoutMode)).To(MatchError(ContainSubstring("placement mode is immutable")))
		for _, subresource := range []string{"status", "finalize"} {
			withoutMode := ns.DeepCopy()
			delete(withoutMode.Labels, byoh.PlacementMode)
			err := s.admin.SubResource(subresource).Update(s.ctx, withoutMode)
			if err != nil {
				g.Expect(err).To(MatchError(ContainSubstring("placement mode is immutable")))
			}
			g.Expect(s.admin.Get(s.ctx, client.ObjectKeyFromObject(ns), ns)).To(Succeed())
			g.Expect(ns.Labels[byoh.PlacementMode]).To(Equal(byoh.PlacementModeEnabled))
		}

		infra := builder.ByoCluster(ns.Name, "workload").Build()
		g.Expect(s.admin.Create(s.ctx, infra)).To(Succeed())
		cluster := builder.Cluster(ns.Name, "workload").WithInfrastructureRef(infra).Build()
		cluster.Spec.Topology = capi.Topology{Version: "v1.36.7", ClassRef: capi.ClusterClassRef{Name: "class"}}
		g.Expect(s.admin.Create(s.ctx, cluster)).To(Succeed())
		s.reconciler.ClusterCache = clustercache.NewFakeClusterCache(s.admin, client.ObjectKeyFromObject(cluster))
		cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
		g.Expect(s.admin.Status().Update(s.ctx, cluster)).To(Succeed())

		owner := func(kind, name string, uid string, controller bool) metav1.OwnerReference {
			ref := metav1.OwnerReference{APIVersion: capi.GroupVersion.String(), Kind: kind, Name: name, Controller: ptr.To(controller)}
			switch kind {
			case "Cluster":
				ref.UID = cluster.UID
			default:
				ref.UID = types.UID(uid)
			}
			return ref
		}
		setup := func(suffix string) *byoh.ByoMachine {
			key := "machine-" + suffix
			infraTemplate := capi.ContractVersionedObjectReference{APIGroup: byoh.GroupVersion.Group, Kind: "ByoMachineTemplate", Name: "template"}
			var parent metav1.OwnerReference
			if role == "control-plane" {
				const group = "controlplane.cluster.x-k8s.io"
				kcp := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": group + "/v1beta2", "kind": "KubeadmControlPlane",
					"spec": map[string]any{"version": "v1.36.7", "machineTemplate": map[string]any{
						"spec": map[string]any{"infrastructureRef": map[string]any{
							"apiGroup": infraTemplate.APIGroup, "kind": infraTemplate.Kind, "name": infraTemplate.Name,
						}},
					}},
				}}
				kcp.SetName("control-plane")
				kcp.SetNamespace(ns.Name)
				kcp.SetOwnerReferences([]metav1.OwnerReference{owner("Cluster", cluster.Name, "", false)})
				g.Expect(s.admin.Create(s.ctx, kcp)).To(Succeed())
				cluster.Spec.ControlPlaneRef = capi.ContractVersionedObjectReference{APIGroup: group, Kind: kcp.GetKind(), Name: kcp.GetName()}
				g.Expect(s.admin.Update(s.ctx, cluster)).To(Succeed())
				parent = metav1.OwnerReference{APIVersion: kcp.GetAPIVersion(), Kind: kcp.GetKind(), Name: kcp.GetName(),
					UID: kcp.GetUID(), Controller: ptr.To(true)}
			} else {
				sel := metav1.LabelSelector{MatchLabels: map[string]string{"group": key}}
				template := capi.MachineTemplateSpec{Spec: capi.MachineSpec{
					ClusterName: cluster.Name, Bootstrap: capi.Bootstrap{DataSecretName: ptr.To("bootstrap")},
					InfrastructureRef: infraTemplate,
				}}
				template.Labels = sel.MatchLabels
				md := &capi.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Name: key, Namespace: ns.Name,
					OwnerReferences: []metav1.OwnerReference{owner("Cluster", cluster.Name, "", false)}},
					Spec: capi.MachineDeploymentSpec{ClusterName: cluster.Name, Selector: sel, Template: template}}
				g.Expect(s.admin.Create(s.ctx, md)).To(Succeed())
				ms := &capi.MachineSet{ObjectMeta: metav1.ObjectMeta{Name: key, Namespace: ns.Name,
					OwnerReferences: []metav1.OwnerReference{owner("MachineDeployment", md.Name, string(md.UID), true)}},
					Spec: capi.MachineSetSpec{ClusterName: cluster.Name, Selector: sel, Template: template}}
				g.Expect(s.admin.Create(s.ctx, ms)).To(Succeed())
				parent = owner("MachineSet", ms.Name, string(ms.UID), true)
			}
			machine := builder.Machine(ns.Name, key).WithClusterName(cluster.Name).WithBootstrapDataSecret("bootstrap").Build()
			machine.Name = key
			machine.OwnerReferences = []metav1.OwnerReference{parent}
			machine.Spec.InfrastructureRef = capi.ContractVersionedObjectReference{APIGroup: byoh.GroupVersion.Group, Kind: "ByoMachine", Name: key}
			g.Expect(s.admin.Create(s.ctx, machine)).To(Succeed())
			bm := builder.ByoMachine(ns.Name, key).WithOwnerMachine(machine).WithClusterLabel(cluster.Name).WithLabelSelector(
				map[string]string{byoh.PlacementGeneration: gen, byoh.PlacementRole: role}).Build()
			bm.Name = key
			g.Expect(s.admin.Create(s.ctx, bm)).To(Succeed())
			return bm
		}
		bm := setup("first")
		agentConfig := rest.CopyConfig(s.config)
		agentConfig.Impersonate = rest.ImpersonationConfig{UserName: byoh.HostUsername(ns.Name, name),
			Groups: []string{"system:masters", byoh.HostsGroup}}
		agent, clientErr := client.New(agentConfig, client.Options{Scheme: s.admin.Scheme()})
		g.Expect(clientErr).NotTo(HaveOccurred())
		spoof := builder.ByoHost(ns.Name, name).WithLabels(bm.Spec.Selector.MatchLabels).Build()
		spoof.Name = name
		g.Expect(agent.Create(s.ctx, spoof)).To(MatchError(ContainSubstring("registered host UID")))
		host := builder.ByoHost(ns.Name, name).Build()
		host.Name = name
		g.Expect(agent.Create(s.ctx, host)).To(Succeed())

		authorize := func(role, generation string) {
			g.Expect(s.admin.Get(s.ctx, client.ObjectKeyFromObject(host), host)).To(Succeed())
			p, err := json.Marshal(byoh.Placement{HostUID: string(host.UID), NamespaceUID: string(ns.UID),
				ClusterUID: string(cluster.UID), Role: role, Generation: generation})
			g.Expect(err).NotTo(HaveOccurred())
			host.Labels = map[string]string{byoh.PlacementRole: role, byoh.PlacementGeneration: generation}
			host.Annotations = map[string]string{byoh.PlacementAuthorization: string(p)}
			g.Expect(s.admin.Update(s.ctx, host)).To(Succeed())
		}
		authorize(invalidRole, gen)
		claim := func() error {
			current := &byoh.ByoHost{}
			if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(host), current); err != nil {
				return err
			}
			current.Spec.ByoMachineRef = &byoh.ByoMachineReference{Name: bm.Name, UID: bm.UID}
			current.Spec.BootstrapSecret = &corev1.ObjectReference{Kind: "Secret", Namespace: ns.Name, Name: "bootstrap"}
			return s.admin.Update(s.ctx, current)
		}
		g.Expect(claim()).To(MatchError(ContainSubstring("authorized host")))
		authorize(role, "stale")
		g.Expect(claim()).To(MatchError(ContainSubstring("authorized host")))
		authorize(role, gen)
		owned := append([]metav1.OwnerReference(nil), bm.OwnerReferences...)
		bm.OwnerReferences[0].UID = "wrong-machine-uid"
		g.Expect(s.admin.Update(s.ctx, bm)).To(Succeed())
		g.Expect(claim()).To(MatchError(ContainSubstring("live CAPI owner chain")))
		bm.OwnerReferences = owned
		g.Expect(s.admin.Update(s.ctx, bm)).To(Succeed())

		// The same valid reservation and historical bootstrap Secret reference
		// must stop working as soon as either resource reports an existing Node.
		machine := &capi.Machine{}
		g.Expect(s.admin.Get(s.ctx, client.ObjectKeyFromObject(bm), machine)).To(Succeed())
		providerID := "byoh://" + host.Name + "/existing"
		machine.Spec.ProviderID = providerID
		g.Expect(s.admin.Update(s.ctx, machine)).To(Succeed())
		g.Expect(claim()).To(MatchError(ContainSubstring("requires existing-Node adoption")))
		machine.Spec.ProviderID = ""
		g.Expect(s.admin.Update(s.ctx, machine)).To(Succeed())
		machine.Status.NodeRef.Name = host.Name
		g.Expect(s.admin.Status().Update(s.ctx, machine)).To(Succeed())
		g.Expect(claim()).To(MatchError(ContainSubstring("requires existing-Node adoption")))
		machine.Status.NodeRef.Name = ""
		g.Expect(s.admin.Status().Update(s.ctx, machine)).To(Succeed())
		bm.Spec.ProviderID = providerID
		g.Expect(s.admin.Update(s.ctx, bm)).To(Succeed())
		g.Expect(claim()).To(MatchError(ContainSubstring("requires existing-Node adoption")))
		bm.Spec.ProviderID = ""
		g.Expect(s.admin.Update(s.ctx, bm)).To(Succeed())
		unclaimed := &byoh.ByoHost{}
		g.Expect(s.admin.Get(s.ctx, client.ObjectKeyFromObject(host), unclaimed)).To(Succeed())
		g.Expect(unclaimed.Spec.ByoMachineRef).To(BeNil())
		g.Expect(unclaimed.Spec.BootstrapSecret).To(BeNil())

		grant := host.Annotations[byoh.PlacementAuthorization]
		var foreign byoh.Placement
		g.Expect(json.Unmarshal([]byte(grant), &foreign)).To(Succeed())
		foreign.NamespaceUID = "other-namespace-uid"
		raw, err := json.Marshal(foreign)
		g.Expect(err).NotTo(HaveOccurred())
		wrongNamespace := host.DeepCopy()
		wrongNamespace.Annotations[byoh.PlacementAuthorization] = string(raw)
		g.Expect(s.admin.Update(s.ctx, wrongNamespace)).To(MatchError(ContainSubstring("differs from host identity")))
		change := host.DeepCopy()
		delete(change.Annotations, byoh.PlacementAuthorization)
		g.Expect(agent.Update(s.ctx, change)).To(MatchError(ContainSubstring("administrator write")))

		if namespaceName == "placement-a" {
			raced := false
			// Pause the native claim just before submission, then remove authorization on the same host.
			wrapped := interceptor.NewClient(s.watch, interceptor.Funcs{
				List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					return s.cached.List(ctx, list, opts...)
				},
				Patch: func(ctx context.Context, live client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*byoh.ByoHost); ok && !raced {
						raced = true
						current := &byoh.ByoHost{}
						g.Expect(live.Get(ctx, client.ObjectKeyFromObject(host), current)).To(Succeed())
						current.Labels, current.Annotations = nil, nil
						g.Expect(live.Update(ctx, current)).To(Succeed())
						err := live.Patch(ctx, obj, patch, opts...)
						g.Expect(err).To(HaveOccurred())
						return err
					}
					return live.Patch(ctx, obj, patch, opts...)
				},
			})
			r := *s.reconciler
			r.Client = wrapped
			g.Eventually(func() error {
				_, err := r.Reconcile(s.ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(bm)})
				if !raced {
					return fmt.Errorf("never attempted claim: %v", err)
				}
				return nil
			}).Should(Succeed())
			g.Expect(claim()).To(MatchError(ContainSubstring("authorized host")))
			authorize(role, gen)
			g.Expect(s.admin.Get(s.ctx, client.ObjectKeyFromObject(host), host)).To(Succeed())
			previous := host.DeepCopy()
			g.Expect(s.admin.Delete(s.ctx, host)).To(Succeed())
			host = builder.ByoHost(ns.Name, name).Build()
			host.Name = name
			g.Eventually(func() error { return agent.Create(s.ctx, host) }).Should(Succeed())
			g.Expect(host.UID).NotTo(Equal(previous.UID))
			host.Labels, host.Annotations = previous.Labels, previous.Annotations
			g.Expect(s.admin.Update(s.ctx, host)).To(MatchError(ContainSubstring("differs from host identity")))
			g.Expect(claim()).To(MatchError(ContainSubstring("authorized host")))
			authorize(role, gen)
		}
		g.Eventually(func() bool {
			_, _ = s.reconciler.Reconcile(s.ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(bm)})
			var current byoh.ByoHost
			return s.admin.Get(s.ctx, client.ObjectKeyFromObject(host), &current) == nil &&
				current.Spec.ByoMachineRef != nil && current.Spec.ByoMachineRef.UID == bm.UID
		}).Should(BeTrue())
		if role == "worker" {
			original := bm
			bm = setup("competing")
			g.Expect(claim()).To(MatchError(ContainSubstring("a free host")))
			g.Expect(s.admin.Get(s.ctx, client.ObjectKeyFromObject(host), host)).To(Succeed())
			g.Expect(host.Spec.ByoMachineRef.UID).To(Equal(original.UID))
		}
	}
}
