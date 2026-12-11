// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

type scaleOutAdmission struct {
	reader        client.Reader
	claimWriter   client.Writer
	capiUser      string
	byohUser      string
	bootstrapUser string
	clock         func() time.Time
}

func (a *scaleOutAdmission) now() time.Time {
	if a.clock != nil {
		return a.clock()
	}
	return time.Now()
}

func (a *scaleOutAdmission) finish(live *scaleOutLive, decision Decision) Decision {
	if decision.Allowed && !live.grant.validAt(a.now()) {
		return deny("original scale grant expired during admission")
	}
	return decision
}

func (a *scaleOutAdmission) active(ctx context.Context) (bool, error) {
	var slot corev1.ConfigMap
	if err := a.reader.Get(ctx, client.ObjectKey{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation"}, &slot); err != nil {
		return false, err
	}
	return slot.Data["operation"] == "protected-scale", nil
}

func (a *scaleOutAdmission) live(ctx context.Context, req *admission.Request, reg NamespaceRegistration) (*scaleOutLive, error) {
	if a.capiUser == "" || req.UserInfo.Username != a.capiUser || req.SubResource != "" {
		return nil, fmt.Errorf("scale admission requires the native CAPI principal")
	}
	return readScaleOutLive(ctx, a.reader, req.Namespace, reg, a.now(), false)
}

func (a *scaleOutAdmission) machineCreate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	live, err := a.live(ctx, req, reg)
	if err != nil {
		return deny(err.Error())
	}
	if *live.deploy.Spec.Replicas != live.grant.Target || *live.set.Spec.Replicas != live.grant.Target {
		return deny("native scale child replicas have not reached the authorized target")
	}
	bootstrap := scaleObject("bootstrap.cluster.x-k8s.io", "v1beta2", "KubeadmConfig")
	infra := scaleObject("infrastructure.cluster.x-k8s.io", "v1beta1", "ByoMachine")
	key := client.ObjectKey{Namespace: req.Namespace, Name: req.Name}
	for _, clone := range []*unstructured.Unstructured{bootstrap, infra} {
		if err := a.reader.Get(ctx, key, clone); err != nil {
			return deny("could not read exact native prerequisite")
		}
		if err := a.verifyPrerequisite(ctx, live, clone); err != nil {
			return deny(err.Error())
		}
	}
	claim, err := ScaleOutClaimForMachine(*req, a.capiUser, live.scope, live.set, bootstrap, infra)
	if err != nil {
		return deny(err.Error())
	}
	if err := ClaimScaleOutMachine(ctx, a.claimWriter, live.record, live.scope, req.Namespace, claim, dryRun(req), a.now()); err != nil {
		return deny(err.Error())
	}
	return a.finish(live, allow())
}

func scaleObject(group, version, kind string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: version, Kind: kind})
	return obj
}

func (a *scaleOutAdmission) verifyPrerequisite(ctx context.Context, live *scaleOutLive, clone *unstructured.Unstructured) error {
	var template clusterv1.ContractVersionedObjectReference
	switch clone.GetKind() {
	case "KubeadmConfig":
		template = live.set.Spec.Template.Spec.Bootstrap.ConfigRef
		if template.Kind != "KubeadmConfigTemplate" || template.APIGroup != "bootstrap.cluster.x-k8s.io" {
			return fmt.Errorf("scale requires a native KubeadmConfigTemplate")
		}
	case "ByoMachine":
		template = live.set.Spec.Template.Spec.InfrastructureRef
		if template.Kind != "ByoMachineTemplate" || template.APIGroup != "infrastructure.cluster.x-k8s.io" {
			return fmt.Errorf("scale requires a native ByoMachineTemplate")
		}
	default:
		return fmt.Errorf("unknown scale prerequisite")
	}
	if clone.GetNamespace() != live.set.Namespace || !clone.GetDeletionTimestamp().IsZero() ||
		clone.GroupVersionKind().Group != template.APIGroup || !scaleOutOwner(clone.GetOwnerReferences(), live.set, false) ||
		clone.GetLabels()[clusterv1.ClusterNameLabel] != live.cluster.Name ||
		clone.GetAnnotations()[clusterv1.TemplateClonedFromNameAnnotation] != template.Name ||
		clone.GetAnnotations()["cluster.x-k8s.io/cloned-from-groupkind"] != template.Kind+"."+template.APIGroup {
		return fmt.Errorf("scale prerequisite has different clone identity or owner")
	}
	original := scaleObject(template.APIGroup, clone.GroupVersionKind().Version, template.Kind)
	if err := a.reader.Get(ctx, client.ObjectKey{Namespace: clone.GetNamespace(), Name: template.Name}, original); err != nil {
		return fmt.Errorf("could not read the native prerequisite template: %w", err)
	}
	spec, ok, err := unstructured.NestedMap(original.Object, "spec", "template", "spec")
	if err != nil || !ok || original.GetUID() == "" || !original.GetDeletionTimestamp().IsZero() ||
		!reflect.DeepEqual(spec, clone.Object["spec"]) {
		return fmt.Errorf("scale prerequisite does not match the live native template")
	}
	if clone.GetKind() == "ByoMachine" {
		raw, err := clone.MarshalJSON()
		var infra infrav1.ByoMachine
		if err != nil || json.Unmarshal(raw, &infra) != nil || infra.Spec.Selector == nil {
			return fmt.Errorf("scale infrastructure lacks an explicit host selector")
		}
		selector, err := metav1.LabelSelectorAsSelector(infra.Spec.Selector)
		if err != nil || !selector.Matches(labels.Set(live.host.Labels)) ||
			infra.Spec.Selector.MatchLabels[infrav1.PlacementGeneration] != live.grant.Generation ||
			infra.Spec.Selector.MatchLabels[infrav1.PlacementRole] != "worker" {
			return fmt.Errorf("the granted host is outside the native infrastructure selector")
		}
	}

	return nil
}

func (a *scaleOutAdmission) cloneCreate(ctx context.Context, req *admission.Request, reg NamespaceRegistration) Decision {
	if req.Operation != admissionv1.Create || len(req.OldObject.Raw) != 0 ||
		!((req.Resource.Group == "bootstrap.cluster.x-k8s.io" && req.Resource.Version == "v1beta2" &&
			req.Resource.Resource == "kubeadmconfigs") ||
			(req.Resource.Group == "infrastructure.cluster.x-k8s.io" && req.Resource.Version == "v1beta1" &&
				req.Resource.Resource == "byomachines")) {
		return deny("scale prerequisite is not a native clone CREATE")
	}
	live, err := a.live(ctx, req, reg)
	if err != nil {
		return deny(err.Error())
	}
	if *live.deploy.Spec.Replicas != live.grant.Target || *live.set.Spec.Replicas != live.grant.Target ||
		len(live.record.Data) != 1 {
		return deny("scale prerequisite requires the unclaimed operation at the exact authorized replica target")
	}
	clone := &unstructured.Unstructured{}
	if err := clone.UnmarshalJSON(req.Object.Raw); err != nil || clone.GetName() != req.Name ||
		clone.GetNamespace() != req.Namespace || clone.GetUID() == "" ||
		clone.GroupVersionKind().Group != req.Resource.Group || clone.GroupVersionKind().Version != req.Resource.Version {
		return deny("scale prerequisite identity does not match the admission request")
	}
	if err := a.verifyPrerequisite(ctx, live, clone); err != nil {
		return deny(err.Error())
	}
	return a.finish(live, allow())
}

func (a *scaleOutAdmission) replicas(ctx context.Context, req *admission.Request, reg NamespaceRegistration, old, next *unstructured.Unstructured) Decision {
	live, err := a.live(ctx, req, reg)
	if err != nil {
		return deny(err.Error())
	}
	if len(live.record.Data) != 1 || next.GetName() != req.Name || next.GetNamespace() != req.Namespace {
		return deny("scale replica increase requires the original unclaimed grant")
	}
	if next.GetKind() == string(TargetMachineSet) && *live.deploy.Spec.Replicas != live.grant.Target {
		return deny("MachineDeployment has not reached the authorized replicas")
	}
	// CAPI's topology SSA probe adds this transient annotation only to the
	// AdmissionReview's new object. Keep persisted updates and every other
	// metadata field subject to the original exact comparison.
	if dryRun(req) && next.GetKind() == string(TargetMachineDeployment) {
		marker := clusterv1.TopologyDryRunAnnotation
		oldAnnotations, annotations := old.GetAnnotations(), next.GetAnnotations()
		if _, persisted := oldAnnotations[marker]; !persisted {
			if value, present := annotations[marker]; present && value == "" {
				next = next.DeepCopy()
				delete(annotations, marker)
				if len(annotations) == 0 && oldAnnotations == nil {
					annotations = nil
				}
				next.SetAnnotations(annotations)
			}
		}
	}
	return a.finish(live, VerifyScaleOutReplicas(live.grant, live.scope, live.baseline, old, next, a.now()))
}
