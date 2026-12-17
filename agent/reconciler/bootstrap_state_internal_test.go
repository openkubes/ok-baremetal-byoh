// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
)

func TestRecreatedHostRefusesBootstrapBeforeReadingSecrets(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "kubelet.conf")
	if err := os.WriteFile(state, []byte("fixture kubelet state"), 0o600); err != nil {
		t.Fatal(err)
	}
	// No API client, installer, or command runner is supplied. Entering the
	// usual bootstrap path would try to read its Secret with the nil client.
	r := &HostReconciler{localBootstrapPaths: []string{state}}
	host := &infrav1.ByoHost{Spec: infrav1.ByoHostSpec{
		ByoMachineRef:   &infrav1.ByoMachineReference{Name: "new-machine", UID: "target-machine"},
		BootstrapSecret: &corev1.ObjectReference{Name: "target-bootstrap", Namespace: "fixture"},
	}}
	if _, err := r.reconcileNormal(context.Background(), host); err == nil || !strings.Contains(err.Error(), "verify the existing Node attachment") {
		t.Fatalf("want existing-state refusal, got %v", err)
	}
	data, err := os.ReadFile(state)
	if err != nil || string(data) != "fixture kubelet state" {
		t.Fatalf("local Kubernetes state changed: %q, %v", data, err)
	}
}

func TestFreshBootstrapRequiresAllLocalStatesToBeAbsent(t *testing.T) {
	dir := t.TempDir()
	r := &HostReconciler{localBootstrapPaths: []string{filepath.Join(dir, "absent")}}
	if err := r.verifyFreshBootstrap(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "stale-certificate-link")
	if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
		t.Fatal(err)
	}
	r.localBootstrapPaths = append(r.localBootstrapPaths, link)
	if err := r.verifyFreshBootstrap(); err == nil {
		t.Fatal("a dangling local state link was treated as a fresh host")
	}
	file := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(file, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.localBootstrapPaths = []string{filepath.Join(file, "config")}
	if err := r.verifyFreshBootstrap(); err == nil || !strings.Contains(err.Error(), "cannot verify") {
		t.Fatalf("unverifiable local state did not block bootstrap: %v", err)
	}
}
