// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const scaleOutSystemNamespace = "okx-lifecycle-system"

var scaleAssetFingerprint = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

// This is the verified, additive phase before the Machine exists. Reconciliation
// of an admitted Machine needs its own narrower, claim-bound live checks.
type scaleOutLive struct {
	grant    ScaleOutGrant
	scope    ScaleOutScope
	record   *corev1.ConfigMap
	cluster  *clusterv1.Cluster
	deploy   *clusterv1.MachineDeployment
	set      *clusterv1.MachineSet
	host     *infrav1.ByoHost
	baseline []types.UID
	machine  *clusterv1.Machine
	claim    ScaleOutClaim
}

func readScaleOutLive(ctx context.Context, reader client.Reader, namespace string, registration NamespaceRegistration, now time.Time, joining bool) (*scaleOutLive, error) {
	var slot, cm corev1.ConfigMap
	if err := reader.Get(ctx, client.ObjectKey{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation"}, &slot); err != nil {
		return nil, err
	}
	operation := slot.Data["runID"]
	if slot.UID == "" || !slot.DeletionTimestamp.IsZero() || slot.Data["phase"] != "active" ||
		slot.Data["operation"] != "protected-scale" || !scaleOutRunID.MatchString(operation) {
		return nil, errors.New("no active protected scale operation")
	}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: scaleOutGrantPrefix + operation}, &cm); err != nil {
		return nil, err
	}
	grant, err := ParseScaleOutGrant(cm.Data[ScaleOutGrantKey])
	if err != nil || cm.UID == "" || cm.ResourceVersion == "" || !cm.DeletionTimestamp.IsZero() ||
		cm.Labels[GrantLabel] != labelValueTrue || !grant.validAt(now) ||
		grant.OperationID != operation || grant.PlanSHA256 != slot.Data["planSHA256"] || grant.SlotUID != slot.UID || len(cm.Data) < 1 || len(cm.Data) > 2 ||
		(len(cm.Data) == 2 && !validScaleOutClaim(cm.Data[GrantClaimKey])) ||
		grant.ClusterUID != types.UID(registration.ClusterUID) || grant.ManagementUID != types.UID(slot.Data["managementUID"]) {
		return nil, errors.New("scale grant does not match the live operation and registry")
	}
	var ns, mgmt corev1.Namespace
	var cluster clusterv1.Cluster
	var deploys clusterv1.MachineDeploymentList
	var sets clusterv1.MachineSetList
	var assets corev1.ConfigMapList
	for _, read := range []struct {
		key client.ObjectKey
		obj client.Object
	}{
		{client.ObjectKey{Name: namespace}, &ns},
		{client.ObjectKey{Name: "kube-system"}, &mgmt},
		{client.ObjectKey{Namespace: namespace, Name: registration.ClusterName}, &cluster},
	} {
		if err := reader.Get(ctx, read.key, read.obj); err != nil {
			return nil, err
		}
	}
	for _, read := range []struct {
		namespace string
		list      client.ObjectList
	}{
		{namespace, &deploys}, {namespace, &sets}, {scaleOutSystemNamespace, &assets},
	} {
		if err := reader.List(ctx, read.list, client.InNamespace(read.namespace)); err != nil {
			return nil, err
		}
	}
	if !ns.DeletionTimestamp.IsZero() || !mgmt.DeletionTimestamp.IsZero() || !cluster.DeletionTimestamp.IsZero() ||
		!registration.Protected || ns.Labels[ProtectedNamespaceLabel] != labelValueTrue ||
		ns.UID != grant.NamespaceUID || mgmt.UID != grant.ManagementUID || cluster.UID != grant.ClusterUID ||
		!cluster.Spec.Topology.IsDefined() || cluster.Labels["ok-lab.kubernauts.io/provision-run"] != grant.Generation ||
		!scaleOutReservation(assets.Items, grant) {
		return nil, errors.New("scale namespace, management, Cluster or reservation identity changed")
	}
	var md *clusterv1.MachineDeployment
	for i := range deploys.Items {
		d := &deploys.Items[i]
		if d.UID == grant.DeploymentUID && liveScaleParent(d, &cluster, "Cluster") && d.Spec.ClusterName == cluster.Name {
			md = d
		}
	}
	if md == nil || md.Spec.Replicas == nil {
		return nil, errors.New("scale deployment is outside the verified Cluster")
	}
	var ms *clusterv1.MachineSet
	for i := range sets.Items {
		s := &sets.Items[i]
		if ref := metav1.GetControllerOf(s); ref != nil && ref.UID == md.UID {
			if ms != nil || s.UID != grant.SetUID || !liveScaleParent(s, md, "MachineDeployment") ||
				s.DeletionTimestamp != nil || s.Spec.ClusterName != cluster.Name || s.Spec.Replicas == nil {
				return nil, errors.New("scale requires a single live MachineSet in the authorized deployment")
			}
			ms = s
		}
	}
	if ms == nil {
		return nil, errors.New("original MachineSet is absent")
	}
	group := md.Labels[clusterv1.ClusterTopologyMachineDeploymentNameLabel]
	replicas := int32(-1)
	for _, worker := range cluster.Spec.Topology.Workers.MachineDeployments {
		if worker.Name == group && group != "" && worker.Replicas != nil {
			replicas = *worker.Replicas
		}
	}
	if replicas != grant.Target || *md.Spec.Replicas < grant.Current || *md.Spec.Replicas > replicas ||
		*ms.Spec.Replicas < grant.Current || *ms.Spec.Replicas > *md.Spec.Replicas {
		return nil, errors.New("live native replica intent differs from the grant")
	}
	var claim ScaleOutClaim
	var machine *clusterv1.Machine
	if joining {
		if !validScaleOutClaim(cm.Data[GrantClaimKey]) || json.Unmarshal([]byte(cm.Data[GrantClaimKey]), &claim) != nil ||
			*md.Spec.Replicas != grant.Target || *ms.Spec.Replicas != grant.Target {
			return nil, errors.New("join requires the original consumed grant and native replica target")
		}
		machine = &clusterv1.Machine{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: claim.Name}, machine); err != nil {
			return nil, err
		}
		if machine.UID != claim.MachineUID || !liveScaleParent(machine, ms, "MachineSet") ||
			machine.Spec.ClusterName != cluster.Name || !scaleOutOwner(machine.OwnerReferences, ms, true) {
			return nil, errors.New("persisted Machine differs from the original claim")
		}
	}
	baseline, host, err := scaleOutCohort(ctx, reader, &ns, ms, grant, claim)
	if err != nil {
		return nil, err
	}
	scope := ScaleOutScope{operation, mgmt.UID, ns.UID, cluster.UID, md.UID, ms.UID,
		slot.UID, grant.ReservationUID, host.Name, host.UID, host.Labels[infrav1.PlacementGeneration]}
	if !grant.matches(scope) {
		return nil, errors.New("scale scope does not match the granted host and generation")
	}
	return &scaleOutLive{grant: grant, scope: scope, record: &cm, cluster: &cluster,
		deploy: md, set: ms, host: host, baseline: baseline, machine: machine, claim: claim}, nil
}

func liveScaleParent(child, parent client.Object, kind string) bool {
	for _, ref := range child.GetOwnerReferences() {
		if ref.Kind == kind {
			return ref.APIVersion == clusterv1.GroupVersion.String() && ref.UID == parent.GetUID() &&
				ref.Name == parent.GetName() && child.GetDeletionTimestamp().IsZero()
		}
	}
	return false
}

func scaleOutReservation(assets []corev1.ConfigMap, grant ScaleOutGrant) bool {
	var reservation, authority *corev1.ConfigMap
	for i := range assets {
		asset := &assets[i]
		if asset.UID == grant.ReservationUID {
			reservation = asset
		}
		if asset.Name == "reservation-authority" {
			authority = asset
		}
	}
	if reservation == nil || authority == nil || authority.UID == "" || authority.Immutable == nil || !*authority.Immutable ||
		!authority.DeletionTimestamp.IsZero() || authority.Data["managementUID"] != string(grant.ManagementUID) ||
		len(authority.Data) != 2 || !scaleOutRequestDigest.MatchString(authority.Data["authoritySHA256"]) {
		return false
	}
	assetID := reservation.Data["assetID"]
	key := sha256.Sum256([]byte(assetID))
	return assetID != "" && reservation.Name == "asset-"+hex.EncodeToString(key[:]) &&
		reservation.Immutable != nil && *reservation.Immutable && reservation.DeletionTimestamp.IsZero() &&
		reservation.Data["managementUID"] == string(grant.ManagementUID) &&
		reservation.Data["namespaceUID"] == string(grant.NamespaceUID) &&
		reservation.Data["clusterUID"] == string(grant.ClusterUID) &&
		reservation.Data["authorityUID"] == string(authority.UID) &&
		reservation.Data["authoritySHA256"] == authority.Data["authoritySHA256"] &&
		validScaleAssetBinding(reservation.Data["assetBinding"])
}

func scaleOutCohort(ctx context.Context, reader client.Reader, ns *corev1.Namespace, set *clusterv1.MachineSet, grant ScaleOutGrant, claim ScaleOutClaim) ([]types.UID, *infrav1.ByoHost, error) {
	var machines clusterv1.MachineList
	var hosts infrav1.ByoHostList
	if err := reader.List(ctx, &machines, client.InNamespace(ns.Name)); err != nil {
		return nil, nil, err
	}
	if err := reader.List(ctx, &hosts, client.InNamespace(ns.Name)); err != nil {
		return nil, nil, err
	}
	var baseline []types.UID
	for _, machine := range machines.Items {
		if ref := metav1.GetControllerOf(&machine); ref != nil && ref.UID == set.UID {
			if claim.MachineUID != "" && machine.UID == claim.MachineUID {
				continue
			}
			if !liveScaleParent(&machine, set, "MachineSet") || machine.Status.NodeRef.Name == "" || !scaleMachineReady(&machine) {
				return nil, nil, errors.New("scale baseline contains an unresolved Machine")
			}
			baseline = append(baseline, machine.UID)
		}
	}
	if !scaleBaselineMatches(grant, baseline) {
		return nil, nil, errors.New("scale baseline Machine identities differ")
	}
	consumer := infrav1.PlacementConsumer{
		NamespaceUID: string(ns.UID), ClusterUID: string(grant.ClusterUID), Role: "worker", Generation: grant.Generation,
	}
	var target *infrav1.ByoHost
	for i := range hosts.Items {
		host := &hosts.Items[i]
		if !consumer.Allows(host, ns) {
			continue
		}
		if ref := host.Spec.ByoMachineRef; ref != nil {
			if claim.InfraUID == "" || ref.UID != claim.InfraUID || ref.Name != claim.Name {
				if host.UID == grant.HostUID {
					return nil, nil, errors.New("approved host is attached outside the scale claim")
				}
				continue
			}
		}
		if target != nil || host.UID != grant.HostUID || host.Name != grant.HostName {
			return nil, nil, errors.New("unapproved eligible host in the scale cohort")
		}
		target = host
	}
	if target == nil {
		return nil, nil, errors.New("approved scale host is unavailable")
	}
	return baseline, target, nil
}

func scaleMachineReady(machine *clusterv1.Machine) bool {
	for _, condition := range machine.Status.Conditions {
		if condition.Type == "Ready" {
			return condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == machine.Generation
		}
	}
	return false
}

// The operator scope binds the attested physical asset to this host UID
// before issuance. ByoHost does not expose a trusted machine-id field.
func validScaleAssetBinding(raw string) bool {
	var asset struct {
		MachineID      string `json:"machineID"`
		SSHFingerprint string `json:"sshFingerprint"`
	}
	if json.Unmarshal([]byte(raw), &asset) != nil {
		return false
	}
	return scaleOutRunID.MatchString(asset.MachineID) && scaleAssetFingerprint.MatchString(asset.SSHFingerprint)
}
