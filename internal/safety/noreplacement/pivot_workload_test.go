// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestPivotStartupRejectsReplacedMountedCredential(t *testing.T) {
	input := []byte("approved kubeconfig bytes")
	pin := fmt.Sprintf("%x", sha256.Sum256(input))
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, input, 0600); err != nil {
		t.Fatal(err)
	}
	for _, missingOrMalformed := range []string{"", "wrong-length"} {
		if _, err := readPinnedPivotCredential(path, missingOrMalformed); err == nil {
			t.Fatal("accepted an absent or malformed reader digest")
		}
	}
	if raw, err := readPinnedPivotCredential(path, pin); err != nil || string(raw) != string(input) {
		t.Fatalf("did not load the exact reader bytes: %v", err)
	}
	if err := os.WriteFile(path, append(input, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPinnedPivotCredential(path, pin); err == nil {
		t.Fatal("accepted different reader bytes at the same mounted path")
	}
}

func TestPivotWorkloadUsesOnlyPinnedInlineCredentials(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	t.Cleanup(server.Close)
	pinnedCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for _, tt := range []struct {
		name string
		edit func(*clientcmdapi.Config)
		want bool
	}{
		{name: "pinned authenticated reader", want: true},
		{name: "insecure TLS", edit: func(cfg *clientcmdapi.Config) { cfg.Clusters["workload"].InsecureSkipTLSVerify = true }},
		{name: "TLS name override", edit: func(cfg *clientcmdapi.Config) { cfg.Clusters["workload"].TLSServerName = "other" }},
		{name: "unbound redirect", edit: func(cfg *clientcmdapi.Config) { cfg.Clusters["workload"].ProxyURL = "http://127.0.0.1:8080" }},
		{name: "external CA file", edit: func(cfg *clientcmdapi.Config) { cfg.Clusters["workload"].CertificateAuthority = "/somewhere/ca.pem" }},
		{name: "external token file", edit: func(cfg *clientcmdapi.Config) { cfg.AuthInfos["reader"].TokenFile = "/somewhere/token" }},
		{name: "exec credential", edit: func(cfg *clientcmdapi.Config) {
			cfg.AuthInfos["reader"].Exec = &clientcmdapi.ExecConfig{Command: "unexpected"}
		}},
		{name: "no credentials", edit: func(cfg *clientcmdapi.Config) { cfg.AuthInfos["reader"].Token = "" }},
		{name: "impersonation", edit: func(cfg *clientcmdapi.Config) { cfg.AuthInfos["reader"].Impersonate = "other" }},
		{name: "wrong endpoint kind", edit: func(cfg *clientcmdapi.Config) { cfg.Clusters["workload"].Server = "http://127.0.0.1:6443" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := clientcmdapi.NewConfig()
			cfg.Clusters["workload"] = &clientcmdapi.Cluster{Server: server.URL, CertificateAuthorityData: pinnedCA}
			cfg.AuthInfos["reader"] = &clientcmdapi.AuthInfo{Token: "fixture-token"}
			cfg.Contexts["read"] = &clientcmdapi.Context{Cluster: "workload", AuthInfo: "reader"}
			cfg.CurrentContext = "read"
			if tt.edit != nil {
				tt.edit(cfg)
			}
			data, err := clientcmd.Write(*cfg)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := pivotWorkloadConfig(data)
			if (err == nil) != tt.want {
				t.Fatalf("unexpected kubeconfig decision: %v", err)
			}
			if tt.want && (resolved.Host != server.URL || resolved.Insecure || resolved.BearerToken != "fixture-token") {
				t.Fatal("the reader did not preserve the pinned destination and scoped credential")
			}
			if tt.want {
				reader, err := NewPivotWorkloadReader("example/workload", data)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := reader(context.Background(), client.ObjectKey{Namespace: "example", Name: "workload"}); err != nil {
					t.Fatal(err)
				}
				if _, err := reader(context.Background(), client.ObjectKey{Namespace: "other", Name: "workload"}); err == nil {
					t.Fatal("reader accepted a workload outside its independently configured scope")
				}
			}
		})
	}
}
