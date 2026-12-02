// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ScaleOutGrantKey separates additive provisioning from the version-upgrade
// contract. The original UpgradeGrant parser and its allowed transitions are unchanged.
const (
	ScaleOutGrantKey    = "scaleOut"
	scaleOutGrantPrefix = GrantObjectNamePrefix + "scale-"
)

const scaleOutMaxValidity = 30 * time.Minute

var scaleOutRunID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// ScaleOutGrant is one addition to one existing worker MachineSet. Baseline
// identities are fixed because an empty slot left by a missing Machine is not
// spare scale capacity.
type ScaleOutGrant struct {
	PlanSHA256       string      `json:"planSHA256"`
	OperationID      string      `json:"operationID"`
	ManagementUID    types.UID   `json:"managementUID"`
	NamespaceUID     types.UID   `json:"namespaceUID"`
	ClusterUID       types.UID   `json:"clusterUID"`
	DeploymentUID    types.UID   `json:"machineDeploymentUID"`
	SetUID           types.UID   `json:"machineSetUID"`
	SlotUID          types.UID   `json:"lifecycleSlotUID"`
	ReservationUID   types.UID   `json:"reservationUID"`
	HostName         string      `json:"hostName"`
	HostUID          types.UID   `json:"hostUID"`
	Generation       string      `json:"placementGeneration"`
	Current          int32       `json:"currentReplicas"`
	Target           int32       `json:"targetReplicas"`
	BaselineMachines []types.UID `json:"baselineMachines"`
	NotBefore        time.Time   `json:"notBefore"`
	NotAfter         time.Time   `json:"notAfter"`
}

func ParseScaleOutGrant(raw string) (ScaleOutGrant, error) {
	var grant ScaleOutGrant
	// encoding/json accepts duplicate keys (including case-insensitive
	// aliases). Validate the exact object members before decoding the schema.
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return grant, errors.New("scale-out grant must be an object")
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return grant, errors.New("invalid scale-out grant field")
		}
		key, ok := token.(string)
		if _, present := fields[key]; !ok || present {
			return grant, errors.New("duplicate or invalid scale-out grant field")
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return grant, errors.New("invalid scale-out grant value")
		}
		fields[key] = value
	}
	if _, err := decoder.Token(); err != nil {
		return grant, errors.New("invalid scale-out grant object")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return grant, errors.New("unexpected data after scale-out grant")
	}
	decoder = json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&grant); err != nil {
		return grant, errors.New("invalid scale-out grant schema")
	}
	canonical, err := json.Marshal(grant)
	if err != nil {
		return grant, err
	}
	var expected map[string]json.RawMessage
	if err := json.Unmarshal(canonical, &expected); err != nil {
		return grant, err
	}
	for key := range fields {
		if _, ok := expected[key]; !ok {
			return grant, errors.New("invalid scale-out grant key spelling")
		}
	}
	if err := grant.validate(); err != nil {
		return grant, err
	}
	return grant, nil
}

func (g ScaleOutGrant) validate() error {
	if !scaleOutRequestDigest.MatchString(g.PlanSHA256) || !scaleOutRunID.MatchString(g.OperationID) || !scaleOutRunID.MatchString(g.Generation) ||
		len(validation.IsDNS1123Subdomain(g.HostName)) != 0 ||
		g.ManagementUID == "" || g.NamespaceUID == "" || g.ClusterUID == "" || g.DeploymentUID == "" ||
		g.SetUID == "" || g.SlotUID == "" || g.HostUID == "" || g.ReservationUID == "" {
		return errors.New("scale-out grant has incomplete identity")
	}
	if g.Current < 1 || int64(g.Target) != int64(g.Current)+1 || len(g.BaselineMachines) != int(g.Current) {
		return errors.New("scale-out grant must authorize exactly one additional replica")
	}
	seen := map[types.UID]bool{}
	for _, uid := range g.BaselineMachines {
		if uid == "" || seen[uid] {
			return errors.New("scale-out baseline Machine UIDs must be distinct and nonempty")
		}
		seen[uid] = true
	}
	if g.NotBefore.IsZero() || !g.NotAfter.After(g.NotBefore) || g.NotAfter.Sub(g.NotBefore) > scaleOutMaxValidity {
		return errors.New("invalid scale-out grant validity")
	}
	return nil
}

func (g ScaleOutGrant) validAt(now time.Time) bool {
	return !now.Before(g.NotBefore) && now.Before(g.NotAfter)
}

// ScaleOutScope is populated from the independently read management slot,
// reservation, live registered Cluster and authorized host. Schema validity
// alone is never authorization.
type ScaleOutScope struct {
	OperationID    string
	ManagementUID  types.UID
	NamespaceUID   types.UID
	ClusterUID     types.UID
	DeploymentUID  types.UID
	SetUID         types.UID
	SlotUID        types.UID
	ReservationUID types.UID
	HostName       string
	HostUID        types.UID
	Generation     string
}

func (g ScaleOutGrant) matches(s ScaleOutScope) bool {
	return s == (ScaleOutScope{g.OperationID, g.ManagementUID, g.NamespaceUID, g.ClusterUID, g.DeploymentUID,
		g.SetUID, g.SlotUID, g.ReservationUID, g.HostName, g.HostUID, g.Generation})
}

// ScaleOutClaim identifies the API-server-assigned Machine and exact admission
// request after both native clones have been verified. A later CREATE using
// the same name receives a different UID and cannot spend this claim.
type ScaleOutClaim struct {
	Name          string    `json:"name"`
	MachineUID    types.UID `json:"machineUID"`
	AdmissionUID  types.UID `json:"admissionUID"`
	BootstrapUID  types.UID `json:"bootstrapUID"`
	InfraUID      types.UID `json:"infrastructureUID"`
	RequestSHA256 string    `json:"requestSHA256"`
}

var scaleOutRequestDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (c ScaleOutClaim) valid() bool {
	return len(validation.IsDNS1123Subdomain(c.Name)) == 0 &&
		c.MachineUID != "" && c.AdmissionUID != "" && c.BootstrapUID != "" && c.InfraUID != "" &&
		scaleOutRequestDigest.MatchString(c.RequestSHA256)
}

func validScaleOutClaim(raw string) bool {
	var claim ScaleOutClaim
	if err := json.Unmarshal([]byte(raw), &claim); err != nil || !claim.valid() {
		return false
	}
	canonical, err := json.Marshal(claim)
	return err == nil && string(canonical) == raw
}

// ClaimScaleOutMachine spends a grant on exactly one verified Machine CREATE.
// Admission must verify live scope and both clones before calling this method.
// On an uncertain response a fresh read can only confirm the identical claim.
func ClaimScaleOutMachine(ctx context.Context, writer client.Writer, cm *corev1.ConfigMap,
	expected ScaleOutScope, namespace string, claim ScaleOutClaim, dryRun bool, now time.Time,
) error {
	if cm == nil || cm.UID == "" || cm.ResourceVersion == "" || !cm.DeletionTimestamp.IsZero() ||
		namespace == "" || cm.Namespace != namespace || cm.Labels[GrantLabel] != labelValueTrue || !claim.valid() {
		return errors.New("invalid scale-out grant or Machine admission identity")
	}
	grant, err := ParseScaleOutGrant(cm.Data[ScaleOutGrantKey])
	if err != nil || cm.Name != scaleOutGrantPrefix+grant.OperationID || !grant.validAt(now) || !grant.matches(expected) {
		return errors.New("scale-out grant is invalid, expired or outside the verified scope")
	}
	encoded, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	claimValue := string(encoded)
	if len(cm.Data) == 2 && cm.Data[GrantClaimKey] == claimValue {
		return nil
	}
	if len(cm.Data) != 1 {
		return errors.New("scale-out grant has already been used for another Machine request")
	}
	if dryRun {
		return nil
	}
	if writer == nil {
		return errors.New("scale-out claim writer is unavailable")
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": cm.UID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": cm.ResourceVersion},
		{"op": "test", "path": "/data", "value": cm.Data},
		{"op": "add", "path": "/data/" + GrantClaimKey, "value": claimValue},
	})
	if err != nil {
		return err
	}
	result := cm.DeepCopy()
	if err := writer.Patch(ctx, result, client.RawPatch(types.JSONPatchType, patch)); err != nil {
		if apierrors.IsConflict(err) {
			return errors.New("scale-out claim raced with another admission")
		}
		return fmt.Errorf("scale-out claim not acknowledged: %w", err)
	}
	if result.UID != cm.UID || result.ResourceVersion == "" || result.ResourceVersion == cm.ResourceVersion || len(result.Data) != 2 ||
		result.Data[ScaleOutGrantKey] != cm.Data[ScaleOutGrantKey] || result.Data[GrantClaimKey] != claimValue {
		return errors.New("scale-out claim response differs from the original intent")
	}
	return nil
}

// evaluateScaleOutConfigMap reuses the approver role but reserves the claim for
// the authenticated Guard identity. Legacy upgrade initiators cannot spend it.
func evaluateScaleOutConfigMap(op Operation, actor GrantActor, claimWriter bool, oldCM, newCM *corev1.ConfigMap, now time.Time) Decision {
	if op == Delete {
		return deny("scale-out grant deletion is forbidden")
	}
	if newCM == nil || newCM.Namespace == "" || !newCM.DeletionTimestamp.IsZero() ||
		len(newCM.BinaryData) != 0 || len(newCM.OwnerReferences) != 0 || len(newCM.Finalizers) != 0 ||
		newCM.Labels[GrantLabel] != labelValueTrue || (newCM.Immutable != nil && *newCM.Immutable) {
		return deny("invalid scale-out grant object")
	}
	grant, err := ParseScaleOutGrant(newCM.Data[ScaleOutGrantKey])
	if err != nil || newCM.Name != scaleOutGrantPrefix+grant.OperationID || !grant.validAt(now) {
		return deny("invalid, expired or incorrectly named scale-out grant")
	}
	switch op {
	case Create:
		if actor != ActorApprover || claimWriter || len(newCM.Data) != 1 {
			return deny("only the approver may create an unclaimed scale-out grant")
		}
	case Update:
		if !claimWriter || actor != ActorOther || oldCM == nil || oldCM.UID == "" || oldCM.UID != newCM.UID ||
			oldCM.Namespace != newCM.Namespace || oldCM.Name != newCM.Name || !oldCM.DeletionTimestamp.IsZero() ||
			oldCM.ResourceVersion == "" || oldCM.ResourceVersion != newCM.ResourceVersion ||
			oldCM.Generation != newCM.Generation || !oldCM.CreationTimestamp.Equal(&newCM.CreationTimestamp) ||
			len(oldCM.Data) != 1 || len(newCM.Data) != 2 || !sameExceptClaim(oldCM.Data, newCM.Data) ||
			!reflect.DeepEqual(oldCM.Labels, newCM.Labels) || !reflect.DeepEqual(oldCM.Annotations, newCM.Annotations) ||
			!reflect.DeepEqual(oldCM.Immutable, newCM.Immutable) || !validScaleOutClaim(newCM.Data[GrantClaimKey]) {
			return deny("scale-out grant permits only one Machine request claim by the Guard")
		}
	default:
		return deny("unsupported scale-out grant operation")
	}
	return allow()
}
