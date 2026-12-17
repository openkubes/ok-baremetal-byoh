// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	PlacementModeEnabled   = "true"
	PlacementMode          = "byoh.infrastructure.cluster.x-k8s.io/placement-required"
	PlacementGeneration    = "byoh.infrastructure.cluster.x-k8s.io/placement-generation"
	PlacementRole          = "byoh.infrastructure.cluster.x-k8s.io/placement-role"
	PlacementAuthorization = "byoh.infrastructure.cluster.x-k8s.io/placement-authorization"
	// AdoptedNodeUID records the independently sealed workload Node identity
	// on an imported CAPI Machine. It does not authorize an attachment.
	AdoptedNodeUID      = "byoh.infrastructure.cluster.x-k8s.io/adopted-node-uid"
	placementAdminGroup = "byoh:placement-admins"
	controlPlaneRole    = "control-plane"
	workerRole          = "worker"
)

type Placement struct {
	HostUID      string                 `json:"hostUID"`
	NamespaceUID string                 `json:"namespaceUID"`
	ClusterUID   string                 `json:"clusterUID"`
	Role         string                 `json:"role"`
	Generation   string                 `json:"generation"`
	Adoption     *ExistingNodePlacement `json:"adoption,omitempty"`
}

func placementPresent(host *ByoHost) bool {
	_, auth := host.Annotations[PlacementAuthorization]
	_, role := host.Labels[PlacementRole]
	_, gen := host.Labels[PlacementGeneration]
	return auth || role || gen
}

// HasExistingNodePlacement identifies the adoption route. The placement
// webhook still verifies the complete authorization and live identities.
func HasExistingNodePlacement(host *ByoHost) bool {
	var placement Placement
	return json.Unmarshal([]byte(host.Annotations[PlacementAuthorization]), &placement) == nil && placement.Adoption != nil
}

func decodePlacement(host *ByoHost, ns *corev1.Namespace) (Placement, error) {
	var p Placement
	if ns.Labels[PlacementMode] != PlacementModeEnabled || !ns.DeletionTimestamp.IsZero() ||
		host.Namespace != ns.Name || !host.DeletionTimestamp.IsZero() {
		return p, fmt.Errorf("host is outside an active placement namespace")
	}
	raw := host.Annotations[PlacementAuthorization]
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return p, fmt.Errorf("invalid placement authorization")
	}
	// The encoding is canonical so unknown or duplicate keys cannot be interpreted differently.
	canonical, err := json.Marshal(p)
	if err != nil || string(canonical) != raw || !p.matchesHost(host, ns) {
		return p, fmt.Errorf("placement authorization differs from host identity or labels")
	}
	return p, nil
}

func (p *Placement) matchesHost(host *ByoHost, ns *corev1.Namespace) bool {
	return p.HostUID != "" && p.HostUID == string(host.UID) && p.NamespaceUID != "" &&
		p.NamespaceUID == string(ns.UID) && p.ClusterUID != "" && p.Generation != "" &&
		len(validation.IsValidLabelValue(p.Generation)) == 0 && p.Generation == host.Labels[PlacementGeneration] &&
		p.Role == host.Labels[PlacementRole] && validPlacementRole(p.Role)
}

func validPlacementRole(role string) bool { return role == workerRole || role == controlPlaneRole }

func PlacementNamespace(ctx context.Context, reader client.Reader, namespace string) (*corev1.Namespace, error) {
	ns := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return nil, err
	}
	return ns, nil
}

type PlacementConsumer struct {
	NamespaceUID, ClusterUID, Generation, Role, BootstrapSecret string
}

// HasExistingNodeIdentity reports whether the Machine already carries evidence
// of provisioning. A historical bootstrap reference does not make it fresh.
func HasExistingNodeIdentity(machine *capi.Machine, infrastructure *ByoMachine) bool {
	_, adopted := machine.Annotations[AdoptedNodeUID]
	return adopted || machine.Spec.ProviderID != "" || infrastructure.Spec.ProviderID != "" || machine.Status.NodeRef.IsDefined()
}

func (c *PlacementConsumer) Allows(host *ByoHost, ns *corev1.Namespace) bool {
	p, err := decodePlacement(host, ns)
	return err == nil && p.Adoption == nil && p.NamespaceUID == c.NamespaceUID && p.ClusterUID == c.ClusterUID &&
		p.Generation == c.Generation && p.Role == c.Role
}

func ownerGroup(ref *metav1.OwnerReference, group, kind string) bool {
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == group && ref.Kind == kind && ref.Name != "" && ref.UID != ""
}

func ownedBy(obj client.Object, group, kind string, parent client.Object) bool {
	count := 0
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == kind {
			if !ownerGroup(&ref, group, kind) || ref.Name != parent.GetName() || ref.UID != parent.GetUID() {
				return false
			}
			count++
		}
	}
	return count == 1
}

func readController(ctx context.Context, reader client.Reader, obj client.Object, group, kind string) (*unstructured.Unstructured, error) {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || !ownerGroup(ref, group, kind) {
		return nil, fmt.Errorf("invalid %s controller reference", kind)
	}
	gv, _ := schema.ParseGroupVersion(ref.APIVersion)
	parent := &unstructured.Unstructured{}
	parent.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: gv.Version, Kind: kind})
	if err := reader.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: ref.Name}, parent); err != nil {
		return nil, err
	}
	if parent.GetUID() != ref.UID || parent.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("%s controller identity changed", kind)
	}
	return parent, nil
}

// ResolvePlacementConsumer reads the authoritative CAPI identities used in a protected claim.
func ResolvePlacementConsumer(ctx context.Context, reader client.Reader, ns *corev1.Namespace, bm *ByoMachine) (PlacementConsumer, error) {
	var c PlacementConsumer
	if bm.Namespace != ns.Name || !bm.DeletionTimestamp.IsZero() || !ns.DeletionTimestamp.IsZero() {
		return c, fmt.Errorf("consumer is outside the active placement namespace")
	}
	selector := bm.Spec.Selector
	if selector == nil || len(selector.MatchExpressions) != 0 {
		return c, fmt.Errorf("protected claims require a placement role and generation selector")
	}
	c.Generation, c.Role = selector.MatchLabels[PlacementGeneration], selector.MatchLabels[PlacementRole]
	if c.Generation == "" || !validPlacementRole(c.Role) {
		return c, fmt.Errorf("invalid consumer placement selector")
	}

	machine, err := readPlacementMachine(ctx, reader, bm)
	if err != nil {
		return c, err
	}
	if HasExistingNodeIdentity(machine, bm) {
		return c, fmt.Errorf("a provisioned Machine requires existing-Node adoption")
	}
	cluster := &capi.Cluster{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: bm.Namespace, Name: machine.Spec.ClusterName}, cluster); err != nil {
		return c, err
	}
	if !cluster.DeletionTimestamp.IsZero() || !cluster.Spec.Topology.IsDefined() ||
		bm.Labels[capi.ClusterNameLabel] != cluster.Name {
		return c, fmt.Errorf("consumer lacks a live managed topology Cluster")
	}
	if err := VerifyPlacementOwner(ctx, reader, machine, cluster, c.Role); err != nil {
		return c, err
	}
	c.NamespaceUID, c.ClusterUID, c.BootstrapSecret = string(ns.UID), string(cluster.UID), *machine.Spec.Bootstrap.DataSecretName
	return c, nil
}

const capiGroup = "cluster.x-k8s.io"
const cpGroup = "controlplane.cluster.x-k8s.io"

func readPlacementMachine(ctx context.Context, reader client.Reader, bm *ByoMachine) (*capi.Machine, error) {
	machine := &capi.Machine{}
	for _, ref := range bm.OwnerReferences {
		if ownerGroup(&ref, capiGroup, "Machine") {
			machine.Name = ref.Name
			break
		}
	}
	if machine.Name == "" {
		return nil, fmt.Errorf("consumer lacks a Machine owner")
	}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: bm.Namespace, Name: machine.Name}, machine); err != nil {
		return nil, err
	}
	infra := machine.Spec.InfrastructureRef
	if !ownedBy(bm, capiGroup, "Machine", machine) || !machine.DeletionTimestamp.IsZero() ||
		infra.Name != bm.Name || infra.Kind != "ByoMachine" || infra.APIGroup != GroupVersion.Group ||
		machine.Spec.ClusterName == "" || machine.Spec.Bootstrap.DataSecretName == nil ||
		*machine.Spec.Bootstrap.DataSecretName == "" {
		return nil, fmt.Errorf("consumer does not match the live Machine and its infrastructure reference")
	}
	return machine, nil
}

// VerifyPlacementOwner verifies the live control-plane or worker owners of a Machine.
func VerifyPlacementOwner(ctx context.Context, reader client.Reader, machine *capi.Machine, cluster *capi.Cluster, role string) error {
	if role == controlPlaneRole {
		parent, err := readController(ctx, reader, machine, cpGroup, "KubeadmControlPlane")
		if err != nil {
			return err
		}
		ref := cluster.Spec.ControlPlaneRef
		if ref.Name != parent.GetName() || ref.Kind != "KubeadmControlPlane" || ref.APIGroup != cpGroup ||
			!ownedBy(parent, capiGroup, "Cluster", cluster) {
			return fmt.Errorf("control-plane owner differs from Cluster topology")
		}
		return nil
	}
	ms, err := readController(ctx, reader, machine, capiGroup, "MachineSet")
	if err != nil {
		return err
	}
	md, err := readController(ctx, reader, ms, capiGroup, "MachineDeployment")
	if err != nil {
		return err
	}
	clusterName, found, err := unstructured.NestedString(md.Object, "spec", "clusterName")
	if err != nil || !found || clusterName != cluster.Name || !ownedBy(md, capiGroup, "Cluster", cluster) {
		return fmt.Errorf("worker owner differs from Cluster topology")
	}
	return nil
}
