// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pivotKubeconfigPath = "/etc/openkubes/protected-pivot/kubeconfig"

var pivotReaderSHA = regexp.MustCompile(`^[a-f0-9]{64}$`)

// PivotWorkloadReaderFromEnvironment is shared by the standalone Guard and the
// native BYOH webhook. Their adoption checks must work before the target CAPI
// Cluster cache connects and must use the separately provisioned read identity.
func PivotWorkloadReaderFromEnvironment() (func(context.Context, client.ObjectKey) (client.Reader, error), error) {
	switch os.Getenv(ProtectedPivotEnabledEnv) {
	case "", "false":
		return nil, nil
	case "true":
	default:
		return nil, errors.New("protected pivot enablement must be true or false")
	}
	raw, err := readPinnedPivotCredential(pivotKubeconfigPath, os.Getenv("BYOH_PIVOT_READER_SHA256"))
	if err != nil {
		return nil, err
	}
	return NewPivotWorkloadReader(os.Getenv("BYOH_PIVOT_WORKLOAD"), raw)
}

func readPinnedPivotCredential(path, expected string) ([]byte, error) {
	if !pivotReaderSHA.MatchString(expected) {
		return nil, errors.New("protected pivot requires the exact workload reader SHA-256")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > 256*1024 || fmt.Sprintf("%x", sha256.Sum256(raw)) != expected {
		return nil, errors.New("mounted protected Pivot workload reader differs from its pinned SHA-256")
	}
	return raw, nil
}

// NewPivotWorkloadReader resolves one independently pinned workload for the
// lifetime of the admission processes. The credential needs only GET access to
// the original Node, its Lease and the kube-system Namespace.
func NewPivotWorkloadReader(scope string, raw []byte) (func(context.Context, client.ObjectKey) (client.Reader, error), error) {
	namespace, name, found := strings.Cut(scope, "/")
	if !found || len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, errors.New("protected pivot requires a single namespace/name workload binding")
	}
	cfg, err := pivotWorkloadConfig(raw)
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	workload, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	key := client.ObjectKey{Namespace: namespace, Name: name}
	return func(_ context.Context, requested client.ObjectKey) (client.Reader, error) {
		if requested != key {
			return nil, errors.New("protected pivot requested a workload outside its configured binding")
		}
		return workload, nil
	}, nil
}

func pivotWorkloadConfig(raw []byte) (*rest.Config, error) {
	const invalid = "protected pivot requires one TLS-pinned workload kubeconfig with inline credentials"
	kubeconfig, err := clientcmd.Load(raw)
	if err != nil || len(kubeconfig.Contexts) != 1 || len(kubeconfig.Clusters) != 1 || len(kubeconfig.AuthInfos) != 1 {
		return nil, errors.New(invalid)
	}
	selected := kubeconfig.Contexts[kubeconfig.CurrentContext]
	if selected == nil || selected.Cluster == "" || selected.AuthInfo == "" {
		return nil, errors.New(invalid)
	}
	cluster, user := kubeconfig.Clusters[selected.Cluster], kubeconfig.AuthInfos[selected.AuthInfo]
	if cluster == nil || user == nil || cluster.InsecureSkipTLSVerify || cluster.CertificateAuthority != "" ||
		len(cluster.CertificateAuthorityData) == 0 || cluster.ProxyURL != "" || cluster.TLSServerName != "" ||
		user.ClientCertificate != "" || user.ClientKey != "" || user.TokenFile != "" || user.Exec != nil || user.AuthProvider != nil ||
		user.Username != "" || user.Password != "" || user.Impersonate != "" || user.ImpersonateUID != "" ||
		len(user.ImpersonateGroups) != 0 || len(user.ImpersonateUserExtra) != 0 {
		return nil, errors.New(invalid)
	}
	cert, key, token := len(user.ClientCertificateData) != 0, len(user.ClientKeyData) != 0, user.Token != ""
	if cert != key || cert == token {
		return nil, errors.New(invalid)
	}
	endpoint, err := url.Parse(cluster.Server)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, errors.New(invalid)
	}
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*kubeconfig, kubeconfig.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, errors.New(invalid)
	}
	cfg.Timeout = 5 * time.Second
	cfg.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	if _, err := rest.TLSConfigFor(cfg); err != nil {
		return nil, errors.New(invalid)
	}
	return cfg, nil
}
