// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	PivotParentGrantKey    = "pivotParents"
	pivotParentGrantSuffix = "-parents"
)

// PivotParentGrantName returns the immutable parent approval name for a run.
func PivotParentGrantName(runID string) string {
	return PivotGrantPrefix + runID + pivotParentGrantSuffix
}

// PivotParentGrant holds the separately approved exact target control-plane
// and worker deployment projections. It cannot grant an UPDATE or DELETE.
type PivotParentGrant struct {
	infrav1.PivotAuthority
	PivotGrantValidity
	Namespace    string            `json:"namespace"`
	NamespaceUID string            `json:"namespaceUID"`
	ClusterUID   string            `json:"clusterUID"`
	Parents      map[string]string `json:"parents"`
}

func parsePivotParentGrant(raw string) (PivotParentGrant, error) {
	var g PivotParentGrant
	if err := json.Unmarshal([]byte(raw), &g); err != nil {
		return g, errors.New("invalid protected transfer parent grant")
	}
	canonical, err := json.Marshal(g)
	if err != nil || string(canonical) != raw || !g.PivotAuthority.Valid() ||
		!scaleOutRunID.MatchString(g.RunID) || len(validation.IsDNS1123Label(g.Namespace)) != 0 ||
		g.NamespaceUID == "" || g.ClusterUID == "" || len(g.Parents) == 0 {
		return g, errors.New("protected transfer parent grant is incomplete or non-canonical")
	}
	for identity, digest := range g.Parents {
		kind, name, qualified := strings.Cut(identity, "/")
		if !qualified || (kind != string(TargetKubeadmControlPlane) && kind != string(TargetMachineDeployment)) ||
			len(validation.IsDNS1123Subdomain(name)) != 0 || !scaleOutRequestDigest.MatchString(digest) {
			return g, errors.New("protected transfer requires exact control-plane or machine deployment identities")
		}
	}
	return g, nil
}

func evaluatePivotParentGrant(op Operation, actor GrantActor, enabled bool, namespace, name string, cm *corev1.ConfigMap, now time.Time) Decision {
	if op != Create || actor != ActorApprover || !enabled {
		return deny("only the configured approver may issue an immutable protected transfer parent grant")
	}
	if !immutablePivotGrantConfigMap(namespace, name, cm) {
		return deny("protected transfer requires the exact immutable parent grant ConfigMap")
	}
	g, err := parsePivotParentGrant(cm.Data[PivotParentGrantKey])
	if err != nil || g.Namespace != namespace || name != PivotParentGrantName(g.RunID) {
		return deny("protected transfer parent grant differs from its fixed scope or name")
	}
	if !g.validAt(now) {
		return deny("protected transfer parent grant is outside its permitted validity window")
	}
	return allow()
}

// PivotParentProjectionDigest includes all requested CAPI parent intent and
// metadata that affects reconciliation, excluding API-assigned fields.
func PivotParentProjectionDigest(obj *unstructured.Unstructured) (string, error) {
	spec, found, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil || !found || obj.GetGenerateName() != "" || !obj.GetDeletionTimestamp().IsZero() {
		return "", errors.New("the target transfer parent requires a fixed name and exact spec")
	}
	projection := struct {
		Kind, Name, Namespace string
		Labels, Annotations   map[string]string
		Owners                []metav1.OwnerReference
		Finalizers            []string
		Spec                  map[string]any
	}{obj.GetKind(), obj.GetName(), obj.GetNamespace(), obj.GetLabels(), obj.GetAnnotations(), obj.GetOwnerReferences(), obj.GetFinalizers(), spec}
	return pivotProjectionDigest(projection)
}

func (p *pivotMachineAdmission) parentCreate(ctx context.Context, req *admission.Request, kind *intentKind, reg NamespaceRegistration) Decision {
	parent := &unstructured.Unstructured{}
	if parent.UnmarshalJSON(req.Object.Raw) != nil || parent.GetNamespace() != req.Namespace || parent.GetName() != req.Name ||
		parent.GetKind() != string(kind.target) || parent.GetAPIVersion() != kind.group+"/"+capiVersion ||
		parent.GetLabels()[clusterv1.ClusterNameLabel] != reg.ClusterName || len(parent.GetOwnerReferences()) != 1 {
		return deny("protected transfer parent identity or scope differs from the original Cluster")
	}
	owner := parent.GetOwnerReferences()[0]
	if owner.APIVersion != clusterv1.GroupVersion.String() || owner.Kind != "Cluster" ||
		owner.Name != reg.ClusterName || string(owner.UID) != reg.ClusterUID {
		return deny("protected transfer parent requires the exact verified destination Cluster owner")
	}
	slot := &corev1.ConfigMap{}
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation"}, slot); err != nil {
		return deny("could not read the target protected transfer")
	}
	name := PivotParentGrantName(slot.Data["runID"])
	cm := &corev1.ConfigMap{}
	if err := p.target.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: name}, cm); err != nil ||
		cm.UID == "" || !cm.DeletionTimestamp.IsZero() || !evaluatePivotParentGrant(Create, ActorApprover, true, req.Namespace, name, cm, time.Now()).Allowed {
		return deny("the immutable protected transfer parent approval is unavailable")
	}
	g, err := parsePivotParentGrant(cm.Data[PivotParentGrantKey])
	if err != nil {
		return deny(err.Error())
	}
	digest, err := PivotParentProjectionDigest(parent)
	if err != nil || g.ClusterUID != reg.ClusterUID || g.Parents[parent.GetKind()+"/"+parent.GetName()] != digest {
		return deny("protected transfer parent differs from the exact approved projection")
	}
	ns := &corev1.Namespace{}
	if err := p.target.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil ||
		string(ns.UID) != g.NamespaceUID || !ns.DeletionTimestamp.IsZero() || ns.Labels[ProtectedNamespaceLabel] != labelValueTrue {
		return deny("the protected transfer namespace changed")
	}
	if err := infrav1.VerifyPivotTargetSlot(ctx, p.target, g.PivotAuthority, "stage-parents"); err != nil {
		return deny(err.Error())
	}
	if !g.validAt(time.Now()) {
		return deny("protected transfer parent grant expired during admission")
	}
	return allow()
}
