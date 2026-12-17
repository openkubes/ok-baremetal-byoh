// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	ProtectedPivotEnabledEnv = "BYOH_PROTECTED_PIVOT_ENABLED"
	PivotGrantPrefix         = GrantObjectNamePrefix + "pivot-"
	PivotGrantKey            = "pivot"
	pivotGrantMaxValidity    = 30 * time.Minute
)

// PivotGrantValidity limits approval to a short staging window. A completed
// attachment remains bound to its durable lifecycle authority.
type PivotGrantValidity struct {
	NotBefore time.Time `json:"notBefore"`
	NotAfter  time.Time `json:"notAfter"`
}

func (v PivotGrantValidity) validAt(now time.Time) bool {
	return !v.NotBefore.IsZero() && v.NotAfter.After(v.NotBefore) && v.NotAfter.Sub(v.NotBefore) <= pivotGrantMaxValidity &&
		!now.Before(v.NotBefore) && now.Before(v.NotAfter)
}

// PivotGrantName binds the approval name to one run and Machine without
// copying the potentially long Machine name into a second DNS name.
func PivotGrantName(runID, machineName string) string {
	digest := sha256.Sum256([]byte(machineName))
	return PivotGrantPrefix + runID + "-" + hex.EncodeToString(digest[:])
}

// PivotMachineGrant approves the creation of one exact existing Machine
// projection. It is issued separately from the account allowed to import it.
type PivotMachineGrant struct {
	infrav1.PivotAuthority
	PivotGrantValidity
	Namespace            string `json:"namespace"`
	NamespaceUID         string `json:"namespaceUID"`
	ClusterUID           string `json:"clusterUID"`
	MachineName          string `json:"machineName"`
	MachineSHA256        string `json:"machineSHA256"`
	InfrastructureSHA256 string `json:"infrastructureSHA256"`
	BootstrapName        string `json:"bootstrapName"`
	BootstrapSHA256      string `json:"bootstrapSHA256"`
	NodeName             string `json:"nodeName"`
	NodeUID              string `json:"nodeUID"`
	NodeMachineID        string `json:"nodeMachineID"`
	Role                 string `json:"role"`
}

func parsePivotMachineGrant(raw string) (PivotMachineGrant, error) {
	var g PivotMachineGrant
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		return g, errors.New("invalid protected Machine adoption grant")
	}
	canonical, err := json.Marshal(g)
	if err != nil || string(canonical) != raw || !g.PivotAuthority.Valid() ||
		len(validation.IsDNS1123Label(g.Namespace)) != 0 || !scaleOutRunID.MatchString(g.RunID) ||
		g.NamespaceUID == "" || g.ClusterUID == "" || len(validation.IsDNS1123Subdomain(g.MachineName)) != 0 ||
		!scaleOutRequestDigest.MatchString(g.MachineSHA256) || !scaleOutRequestDigest.MatchString(g.InfrastructureSHA256) ||
		len(validation.IsDNS1123Subdomain(g.BootstrapName)) != 0 || !scaleOutRequestDigest.MatchString(g.BootstrapSHA256) ||
		len(validation.IsDNS1123Subdomain(g.NodeName)) != 0 ||
		g.NodeUID == "" || g.NodeMachineID == "" || (g.Role != "worker" && g.Role != "control-plane") {
		return g, errors.New("protected Machine adoption grant is incomplete or non-canonical")
	}
	return g, nil
}

// PivotMachineProjectionDigest hashes the fields controllable by the importer
// that affect a pre-existing Machine. API-assigned fields are excluded.
func PivotMachineProjectionDigest(machine *clusterv1.Machine) (string, error) {
	projection := struct {
		Name, Namespace     string
		Labels, Annotations map[string]string
		Owners              []metav1.OwnerReference
		Finalizers          []string
		Spec                clusterv1.MachineSpec
	}{machine.Name, machine.Namespace, machine.Labels, machine.Annotations, machine.OwnerReferences, machine.Finalizers, machine.Spec}
	if machine.GenerateName != "" || !machine.DeletionTimestamp.IsZero() {
		return "", errors.New("an adopted Machine requires a fixed name and live identity")
	}
	return pivotProjectionDigest(projection)
}

// PivotInfrastructureProjectionDigest hashes the exact infrastructure request
// without the controller reference. Admission separately binds that reference
// to the actual, newly assigned UID of the admitted target Machine.
func PivotInfrastructureProjectionDigest(machine *infrav1.ByoMachine) (string, error) {
	if machine.GenerateName != "" || !machine.DeletionTimestamp.IsZero() {
		return "", errors.New("adopted infrastructure requires a fixed name and live identity")
	}
	projection := struct {
		Name, Namespace     string
		Labels, Annotations map[string]string
		Finalizers          []string
		Spec                infrav1.ByoMachineSpec
	}{machine.Name, machine.Namespace, machine.Labels, machine.Annotations, machine.Finalizers, machine.Spec}
	return pivotProjectionDigest(projection)
}

func pivotProjectionDigest(projection any) (string, error) {
	data, err := json.Marshal(projection)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func evaluatePivotGrant(op Operation, actor GrantActor, enabled bool, namespace, name string, cm *corev1.ConfigMap, now time.Time) Decision {
	if op != Create || actor != ActorApprover || !enabled {
		return deny("only the configured approver may issue an immutable protected Machine adoption grant")
	}
	if !immutablePivotGrantConfigMap(namespace, name, cm) {
		return deny("protected Machine adoption requires the exact immutable grant ConfigMap")
	}
	g, err := parsePivotMachineGrant(cm.Data[PivotGrantKey])
	if err != nil || g.Namespace != namespace || name != PivotGrantName(g.RunID, g.MachineName) {
		return deny("protected Machine adoption grant differs from its fixed scope or name")
	}
	if !g.validAt(now) {
		return deny("protected Machine adoption grant is outside its permitted validity window")
	}
	return allow()
}

func immutablePivotGrantConfigMap(namespace, name string, cm *corev1.ConfigMap) bool {
	return cm != nil && cm.Immutable != nil && *cm.Immutable && len(cm.Data) == 1 && len(cm.BinaryData) == 0 &&
		cm.Namespace == namespace && cm.Name == name && cm.Labels[GrantLabel] == labelValueTrue &&
		len(cm.OwnerReferences) == 0 && len(cm.Finalizers) == 0
}

type pivotMachineAdmission struct {
	target   client.Reader
	workload func(context.Context, client.ObjectKey) (client.Reader, error)
	importer string
	hosts    *infrav1.ByoHostValidator
}

// SetProtectedPivot configures the exact import principal and authenticated
// live workload lookup. With no configured reader the default Guard denies
// protected Machine creation as before.
func (g *InPlaceGuards) SetProtectedPivot(target client.Reader, workload func(context.Context, client.ObjectKey) (client.Reader, error), importer, hostWriter string) error {
	if g == nil || g.Machine == nil || g.ByoMachine == nil || g.Intent == nil || g.Grant == nil {
		return errors.New("protected pivot requires the configured Machine, infrastructure, intent and grant Guard handlers")
	}
	if target == nil || workload == nil || !scaleControllerUser.MatchString(importer) || g.Grant.actors.resolve(importer) != ActorOther ||
		importer == pinnedPivotKCPUser || hostWriter == pinnedPivotKCPUser || g.Grant.actors.resolve(pinnedPivotKCPUser) != ActorOther ||
		!scaleControllerUser.MatchString(hostWriter) || importer == hostWriter || g.Grant.actors.resolve(hostWriter) != ActorOther ||
		(g.Machine.scale != nil && (importer == g.Machine.scale.capiUser || importer == g.Machine.scale.byohUser ||
			importer == g.Machine.scale.bootstrapUser || importer == g.Grant.scaleOutClaimUser || hostWriter != g.Machine.scale.byohUser ||
			pinnedPivotKCPUser == g.Machine.scale.capiUser || pinnedPivotKCPUser == g.Machine.scale.bootstrapUser || pinnedPivotKCPUser == g.Grant.scaleOutClaimUser)) {
		return errors.New("protected Machine adoption requires independent authenticated readers and distinct import and native host principals")
	}
	scheme := runtime.NewScheme()
	if err := infrav1.AddToScheme(scheme); err != nil {
		return err
	}
	hosts := infrav1.NewByoHostValidator(scheme).WithPlacement(target, hostWriter).WithPivotPlacement(workload)
	pivot := &pivotMachineAdmission{target: target, workload: workload, importer: importer, hosts: hosts}
	g.Machine.pivot = pivot
	g.ByoMachine.pivot = pivot
	g.Intent.pivot = pivot
	g.Grant.pivotEnabled = true
	return nil
}

func (p *pivotMachineAdmission) machineCreate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	var machine clusterv1.Machine
	if json.Unmarshal(req.Object.Raw, &machine) != nil || machine.Name != req.Name || machine.Namespace != req.Namespace ||
		machine.Spec.ClusterName != reg.ClusterName || machine.Labels[clusterv1.ClusterNameLabel] != reg.ClusterName ||
		machine.Spec.Bootstrap.DataSecretName == nil ||
		*machine.Spec.Bootstrap.DataSecretName == "" || machine.Annotations[infrav1.AdoptedNodeUID] == "" ||
		machine.Spec.InfrastructureRef.APIGroup != infrav1.GroupVersion.Group || machine.Spec.InfrastructureRef.Kind != "ByoMachine" ||
		machine.Spec.InfrastructureRef.Name == "" {
		return deny("protected Machine import requires the exact existing-Node projection with completed bootstrap metadata")
	}
	g, err := p.grant(ctx, machine.Namespace, machine.Name)
	if err != nil {
		return deny(err.Error())
	}
	digest, err := PivotMachineProjectionDigest(&machine)
	if err != nil || g.ClusterUID != reg.ClusterUID || digest != g.MachineSHA256 || g.NodeUID != machine.Annotations[infrav1.AdoptedNodeUID] {
		return deny("protected Machine import differs from the exact approved projection or sealed Node UID")
	}
	if !pivotBootstrapReference(&machine, g.BootstrapName) {
		return deny("the Machine must retain its approved historical KubeadmConfig reference")
	}
	suffix, match := strings.CutPrefix(machine.Spec.ProviderID, "byoh://"+g.NodeName+"/")
	if !match || suffix == "" {
		return deny("the imported provider identity differs from the originally attached host")
	}
	ns := &corev1.Namespace{}
	cluster := &clusterv1.Cluster{}
	clusterKey := client.ObjectKey{Namespace: machine.Namespace, Name: reg.ClusterName}
	if err := p.target.Get(ctx, client.ObjectKey{Name: machine.Namespace}, ns); err != nil ||
		string(ns.UID) != g.NamespaceUID || !ns.DeletionTimestamp.IsZero() || ns.Labels[ProtectedNamespaceLabel] != labelValueTrue {
		return deny("the protected Machine namespace changed")
	}
	if err := p.target.Get(ctx, clusterKey, cluster); err != nil ||
		string(cluster.UID) != g.ClusterUID || !cluster.DeletionTimestamp.IsZero() || !cluster.Spec.Topology.IsDefined() {
		return deny("the protected Machine Cluster changed")
	}
	if err := infrav1.VerifyPlacementOwner(ctx, p.target, &machine, cluster, g.Role); err != nil {
		return deny(err.Error())
	}
	if err := infrav1.VerifyPivotTargetSlot(ctx, p.target, g.PivotAuthority, "admit"); err != nil {
		return deny(err.Error())
	}
	reader, err := p.workload(ctx, clusterKey)
	if err != nil {
		return deny("could not obtain the authenticated live workload reader")
	}
	if err := infrav1.VerifyLiveExistingNode(ctx, reader, g.WorkloadUID, g.NodeName, g.NodeUID, machine.Spec.ProviderID, g.NodeMachineID); err != nil {
		return deny(err.Error())
	}
	bootstrap := pivotBootstrapObject()
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: g.BootstrapName}, bootstrap); !apierrors.IsNotFound(err) {
		return deny("the destination bootstrap name must be vacant before Machine admission")
	}
	if err := infrav1.VerifyPivotTargetSlot(ctx, p.target, g.PivotAuthority, "admit"); err != nil {
		return deny(err.Error())
	}
	if !g.validAt(time.Now()) {
		return deny("protected Machine adoption grant expired during admission")
	}
	return allow()
}

func (p *pivotMachineAdmission) grant(ctx context.Context, namespace, machineName string) (PivotMachineGrant, error) {
	slot := &corev1.ConfigMap{}
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation"}, slot); err != nil {
		return PivotMachineGrant{}, errors.New("could not read the target protected transfer")
	}
	runID := slot.Data["runID"]
	if !scaleOutRunID.MatchString(runID) {
		return PivotMachineGrant{}, errors.New("the target protected transfer run is invalid")
	}
	cm := &corev1.ConfigMap{}
	grantName := PivotGrantName(runID, machineName)
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: namespace, Name: grantName}, cm); err != nil ||
		cm.UID == "" || !cm.DeletionTimestamp.IsZero() || !evaluatePivotGrant(Create, ActorApprover, true, namespace, grantName, cm, time.Now()).Allowed {
		return PivotMachineGrant{}, errors.New("the immutable protected Machine adoption approval is unavailable")
	}
	return parsePivotMachineGrant(cm.Data[PivotGrantKey])
}

func (p *pivotMachineAdmission) infrastructureCreate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	var infra infrav1.ByoMachine
	if req.SubResource != "" || json.Unmarshal(req.Object.Raw, &infra) != nil || infra.Name != req.Name || infra.Namespace != req.Namespace ||
		infra.Labels[clusterv1.ClusterNameLabel] != reg.ClusterName || infra.Spec.ProviderID == "" || len(infra.OwnerReferences) != 1 {
		return deny("existing infrastructure import requires the exact protected ByoMachine with its admitted Machine as owner")
	}
	owner := metav1.GetControllerOf(&infra)
	if owner == nil || owner.APIVersion != clusterv1.GroupVersion.String() || owner.Kind != "Machine" || owner.UID == "" ||
		owner.BlockOwnerDeletion == nil || !*owner.BlockOwnerDeletion {
		return deny("existing infrastructure import requires the captured Machine controller identity")
	}
	machine := &clusterv1.Machine{}
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: infra.Namespace, Name: owner.Name}, machine); err != nil ||
		machine.UID != owner.UID || !machine.DeletionTimestamp.IsZero() || machine.Spec.ClusterName != reg.ClusterName ||
		machine.Spec.InfrastructureRef.APIGroup != infrav1.GroupVersion.Group || machine.Spec.InfrastructureRef.Kind != "ByoMachine" ||
		machine.Spec.InfrastructureRef.Name != infra.Name || machine.Spec.ProviderID != infra.Spec.ProviderID {
		return deny("existing infrastructure import differs from the original admitted Machine and its provider identity")
	}
	g, err := p.grant(ctx, machine.Namespace, machine.Name)
	if err != nil {
		return deny(err.Error())
	}
	ns := &corev1.Namespace{}
	if err := p.target.Get(ctx, client.ObjectKey{Name: machine.Namespace}, ns); err != nil ||
		string(ns.UID) != g.NamespaceUID || !ns.DeletionTimestamp.IsZero() || ns.Labels[ProtectedNamespaceLabel] != labelValueTrue {
		return deny("the protected infrastructure namespace changed")
	}
	machineDigest, err := PivotMachineProjectionDigest(machine)
	if err != nil || g.ClusterUID != reg.ClusterUID || g.MachineSHA256 != machineDigest || g.NodeUID != machine.Annotations[infrav1.AdoptedNodeUID] {
		return deny("the live Machine and adoption approval no longer match")
	}
	if err := p.verifyHistoricalBootstrap(ctx, machine, g); err != nil {
		return deny(err.Error())
	}
	infraDigest, err := PivotInfrastructureProjectionDigest(&infra)
	if err != nil || g.InfrastructureSHA256 != infraDigest {
		return deny("existing infrastructure differs from its approved projection")
	}
	if err := infrav1.VerifyPivotTargetSlot(ctx, p.target, g.PivotAuthority, "admit"); err != nil {
		return deny(err.Error())
	}
	if !g.validAt(time.Now()) {
		return deny("protected Machine adoption grant expired during infrastructure admission")
	}
	return allow()
}
