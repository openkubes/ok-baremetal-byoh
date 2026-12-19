// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// BUILD STATUS: PENDING. Imports CAPI/controller-runtime; built & integration-
// tested on the Mac / in CI. These adapters wire the admission requests to the
// read-only Guard* entry points. They are deliberately thin: all policy lives in
// the tested pure functions.
//
// Owner-chain target resolution (worker Machine -> MachineSet -> MachineDeployment,
// ByoMachine -> Machine -> KCP/MD) is implemented in inplace_resolve.go.

// GuardActors maps authenticated usernames to their grant role.
type GuardActors struct {
	Approvers  map[string]struct{}
	Initiators map[string]struct{}
}

func (a GuardActors) resolve(username string) GrantActor {
	if _, ok := a.Approvers[username]; ok {
		return ActorApprover
	}
	if _, ok := a.Initiators[username]; ok {
		return ActorInitiator
	}
	return ActorOther
}

func dryRun(req *admission.Request) bool {
	return req.DryRun != nil && *req.DryRun
}

// scopeFor resolves the protected scope + the trusted cluster UID for a namespace.
func scopeFor(ctx context.Context, ns string, regs map[string]NamespaceRegistration, lookup ClusterLookup) (scope Scope, clusterUID string) {
	scope = ResolveRegisteredScope(ctx, ns, regs, lookup)
	return scope, regs[ns].ClusterUID
}

// MachineSetAdmissionHandler admits protected MachineSet UPDATE (allow-by-default,
// move-annotation gated). CREATE/DELETE pass (the Machine gate is authoritative).
type MachineSetAdmissionHandler struct {
	registrations map[string]NamespaceRegistration
	lookup        ClusterLookup
	grants        GrantReader
	scale         *scaleOutAdmission
}

//nolint:gocritic // admission.Handler requires Request by value.
func (h *MachineSetAdmissionHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Update || req.SubResource != "" {
		return admission.Allowed("not a guarded MachineSet update")
	}
	scope, clusterUID := scopeFor(ctx, req.Namespace, h.registrations, h.lookup)
	if !scope.Verified {
		return admission.Denied(reasonScopeUnverified)
	}
	var oldMS, newMS clusterv1.MachineSet
	if err := json.Unmarshal(req.OldObject.Raw, &oldMS); err != nil {
		return admission.Denied(fmt.Sprintf("invalid original MachineSet: %v", err))
	}
	if err := json.Unmarshal(req.Object.Raw, &newMS); err != nil {
		return admission.Denied(fmt.Sprintf("invalid updated MachineSet: %v", err))
	}
	if h.scale != nil && scope.Protected && !reflect.DeepEqual(oldMS.Spec.Replicas, newMS.Spec.Replicas) {
		old, next := &unstructured.Unstructured{}, &unstructured.Unstructured{}
		if old.UnmarshalJSON(req.OldObject.Raw) != nil || next.UnmarshalJSON(req.Object.Raw) != nil {
			return admission.Denied("invalid MachineSet replicas request")
		}
		active, err := h.scale.active(ctx)
		if err != nil {
			return admission.Denied(err.Error())
		}
		if active {
			d := h.scale.replicas(ctx, &req, h.registrations[req.Namespace], old, next)
			if !d.Allowed {
				return admission.Denied(d.Reason)
			}
			return admission.Allowed("authorized native MachineSet increase")
		}
	}
	mdUID := controllerRef(newMS.OwnerReferences).UID
	d := GuardMachineSetUpdate(ctx, h.grants, scope, clusterUID, &oldMS, &newMS, dryRun(&req), time.Now(), mdUID)
	if !d.Allowed {
		return admission.Denied(d.Reason)
	}
	return admission.Allowed("No-Replacement MachineSet policy satisfied")
}

// ByoMachineAdmissionHandler admits protected ByoMachine (InfraMachine) UPDATE.
type ByoMachineAdmissionHandler struct {
	registrations map[string]NamespaceRegistration
	lookup        ClusterLookup
	grants        GrantReader
	resolver      TargetResolver
	scale         *scaleOutAdmission
	pivot         *pivotMachineAdmission
}

//nolint:gocritic // admission.Handler requires Request by value.
func (h *ByoMachineAdmissionHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	scope, clusterUID := scopeFor(ctx, req.Namespace, h.registrations, h.lookup)
	if !scope.Verified {
		return admission.Denied(reasonScopeUnverified)
	}
	if scope.Protected {
		if decision, handled := h.pivotBootstrap(ctx, &req, h.registrations[req.Namespace]); handled {
			if decision.Allowed {
				return admission.Allowed("authorized historical bootstrap configuration")
			}
			return admission.Denied(decision.Reason)
		}
	}
	if req.Resource.Group != "infrastructure.cluster.x-k8s.io" || req.Resource.Version != "v1beta1" ||
		req.Resource.Resource != "byomachines" {
		if scope.Protected && req.Resource.Group == "infrastructure.cluster.x-k8s.io" &&
			req.Resource.Version == "v1beta1" && req.Resource.Resource == "byohosts" && req.Operation == admissionv1.Update {
			old, next, err := decodeScaleHosts(&req)
			if err != nil {
				return admission.Denied(err.Error())
			}
			if old.Spec.ByoMachineRef == nil && next.Spec.ByoMachineRef != nil &&
				(infrav1.HasExistingNodePlacement(old) || infrav1.HasExistingNodePlacement(next)) {
				if h.pivot == nil || h.pivot.hosts == nil || !infrav1.HasExistingNodePlacement(old) {
					return admission.Denied("existing Node attachment requires the enabled protected Pivot Guard and prior placement approval")
				}
				return h.pivot.hosts.Handle(ctx, req)
			}
		}
		if h.scale == nil || !scope.Protected {
			return admission.Allowed("no protected-scale prerequisite policy is active")
		}
		d := h.scale.aux(ctx, &req, h.registrations[req.Namespace])
		if d.Allowed {
			return admission.Allowed("native protected scale prerequisite policy satisfied")
		}
		return admission.Denied(d.Reason)
	}
	switch req.Operation {
	case admissionv1.Create, admissionv1.Delete:
		// Deny-by-default: provisioning/detach of an InfraMachine is never in-place.
		if scope.Protected {
			if req.Operation == admissionv1.Create && h.pivot != nil && req.UserInfo.Username == h.pivot.importer {
				d := h.pivot.infrastructureCreate(ctx, &req, h.registrations[req.Namespace])
				if d.Allowed {
					return admission.Allowed("authorized existing ByoMachine import")
				}
				return admission.Denied(d.Reason)
			}
			if req.Operation == admissionv1.Create && h.scale != nil {
				d := h.scale.cloneCreate(ctx, &req, h.registrations[req.Namespace])
				if d.Allowed {
					return admission.Allowed("authorized native infrastructure clone")
				}
				return admission.Denied(d.Reason)
			}
			return admission.Denied("ByoMachine CREATE/DELETE is forbidden during in-place-only lifecycle")
		}
		return admission.Allowed("unprotected")
	case admissionv1.Update:
		if req.SubResource != "" {
			return admission.Allowed("status subresource")
		}
		var oldU, newU unstructured.Unstructured
		if err := oldU.UnmarshalJSON(req.OldObject.Raw); err != nil {
			return admission.Denied(fmt.Sprintf("invalid original ByoMachine: %v", err))
		}
		if err := newU.UnmarshalJSON(req.Object.Raw); err != nil {
			return admission.Denied(fmt.Sprintf("invalid updated ByoMachine: %v", err))
		}
		d := GuardByoMachineUpdate(ctx, h.grants, h.resolver, scope, clusterUID, &oldU, &newU, dryRun(&req), time.Now())
		if !d.Allowed && h.scale != nil && scope.Protected {
			d = h.scale.infraJoin(ctx, &req, h.registrations[req.Namespace], &oldU, &newU)
		}
		if !d.Allowed {
			return admission.Denied(d.Reason)
		}
		return admission.Allowed("No-Replacement ByoMachine policy satisfied")
	default:
		return admission.Denied("unsupported ByoMachine operation")
	}
}

// GrantConfigMapAdmissionHandler enforces role/field separation + single-use claim
// + label-removal protection on grant CAS ConfigMaps.
type GrantConfigMapAdmissionHandler struct {
	actors            GuardActors
	scaleOutClaimUser string
	pivotEnabled      bool
}

//nolint:gocritic // admission.Handler requires Request by value.
func (h *GrantConfigMapAdmissionHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	var oldCM, newCM *corev1.ConfigMap
	if len(req.OldObject.Raw) > 0 {
		oldCM = &corev1.ConfigMap{}
		if err := json.Unmarshal(req.OldObject.Raw, oldCM); err != nil {
			return admission.Denied(fmt.Sprintf("invalid original ConfigMap: %v", err))
		}
	}
	if len(req.Object.Raw) > 0 {
		newCM = &corev1.ConfigMap{}
		if err := json.Unmarshal(req.Object.Raw, newCM); err != nil {
			return admission.Denied(fmt.Sprintf("invalid updated ConfigMap: %v", err))
		}
	}
	// Only admit objects recognized as grants (label OR okx-grant-* name).
	name := req.Name
	var oldLabels, newLabels map[string]string
	if oldCM != nil {
		oldLabels = oldCM.Labels
	}
	if newCM != nil {
		newLabels = newCM.Labels
	}
	if !IsGrantObject(name, oldLabels) && !IsGrantObject(name, newLabels) {
		return admission.Allowed("not a grant object")
	}
	var op Operation
	switch req.Operation {
	case admissionv1.Create:
		op = Create
	case admissionv1.Update:
		op = Update
	case admissionv1.Delete:
		op = Delete
	default:
		return admission.Denied("unsupported grant ConfigMap operation")
	}
	actor := h.actors.resolve(req.UserInfo.Username)
	var d Decision
	if strings.HasPrefix(name, PivotGrantPrefix) {
		now := time.Now()
		if strings.HasSuffix(name, pivotParentGrantSuffix) {
			d = evaluatePivotParentGrant(op, actor, h.pivotEnabled, req.Namespace, name, newCM, now)
		} else {
			d = evaluatePivotGrant(op, actor, h.pivotEnabled, req.Namespace, name, newCM, now)
		}
	} else if strings.HasPrefix(name, scaleOutGrantPrefix) {
		// A Guard with no configured scale-out writer continues to deny the new
		// contract. Do not enable grant issuance until the lifecycle gates exist.
		if h.scaleOutClaimUser == "" {
			return admission.Denied("protected scale-out capability is disabled")
		}
		d = evaluateScaleOutConfigMap(op, actor, req.UserInfo.Username == h.scaleOutClaimUser, oldCM, newCM, time.Now())
	} else {
		d = evaluateNamedUpgradeGrant(op, actor, name, oldCM, newCM)
	}
	return grantConfigMapResponse(d, op, name, oldCM, newCM)
}

func evaluateNamedUpgradeGrant(op Operation, actor GrantActor, name string, oldCM, newCM *corev1.ConfigMap) Decision {
	d := GuardGrantConfigMap(op, actor, oldCM, newCM)
	if d.Allowed && op == Create && !matchesGrantObjectName(name, newCM.Data[grantKeyGrantID]) {
		return deny("upgrade grant name must be bound to the grant ID")
	}
	return d
}

func grantConfigMapResponse(d Decision, op Operation, name string, oldCM, newCM *corev1.ConfigMap) admission.Response {
	if !d.Allowed {
		return admission.Denied(d.Reason)
	}
	response := admission.Allowed("grant ConfigMap policy satisfied")
	if op == Update && newCM != nil && newCM.Data[GrantRevokedKey] == labelValueTrue &&
		!strings.HasPrefix(name, scaleOutGrantPrefix) {
		response.AuditAnnotations = map[string]string{"upgrade-grant-revoked": string(oldCM.UID)}
	}
	return response
}

// The renderer binds a grant ID to a single undeletable object in its
// namespace. Copying an old grant under a different name would defeat that
// tombstone, so even the approver must keep the rendered name.
func matchesGrantObjectName(name, id string) bool {
	expected := strings.ToLower(GrantObjectNamePrefix + id)
	if len(expected) > validation.DNS1123SubdomainMaxLength {
		expected = expected[:validation.DNS1123SubdomainMaxLength]
	}
	return name == expected
}
