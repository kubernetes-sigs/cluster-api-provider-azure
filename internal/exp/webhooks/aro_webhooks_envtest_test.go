/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhooks

import (
	"fmt"
	"path/filepath"
	goruntime "runtime"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilfeature "k8s.io/component-base/featuregate/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	controlplanev1beta2 "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav1exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
	"sigs.k8s.io/cluster-api-provider-azure/feature"
)

// TestAROWebhooksWithShippedManifests runs the ARO webhooks behind the shipped CRDs and webhook configurations,
// and checks the behavior when the ARO feature gate is disabled, enabled, and disabled again.
func TestAROWebhooksWithShippedManifests(t *testing.T) {
	g := NewWithT(t)

	_, testFile, _, ok := goruntime.Caller(0)
	if !ok {
		t.Fatal("failed to get test file path")
	}
	repoRoot := filepath.Join(filepath.Dir(testFile), "..", "..", "..")
	crdDir := filepath.Join(repoRoot, "config", "crd", "bases")
	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join(crdDir, "infrastructure.cluster.x-k8s.io_aroclusters.yaml"),
			filepath.Join(crdDir, "infrastructure.cluster.x-k8s.io_aromachinepools.yaml"),
			filepath.Join(crdDir, "controlplane.cluster.x-k8s.io_arocontrolplanes.yaml"),
		},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join(repoRoot, "config", "webhook", "manifests.yaml")},
		},
	}
	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("failed to stop envtest: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(infrav1exp.AddToScheme(scheme)).To(Succeed())
	g.Expect(controlplanev1beta2.AddToScheme(scheme)).To(Succeed())

	// The ARO webhooks are registered unconditionally, as in main.go.
	wio := testEnv.WebhookInstallOptions
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    wio.LocalServingHost,
			Port:    wio.LocalServingPort,
			CertDir: wio.LocalServingCertDir,
		}),
	})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect((&AROClusterWebhook{}).SetupWebhookWithManager(mgr)).To(Succeed())
	g.Expect((&AROMachinePoolWebhook{}).SetupWebhookWithManager(mgr)).To(Succeed())
	g.Expect((&AROControlPlaneWebhook{}).SetupWebhookWithManager(mgr)).To(Succeed())

	ctx := t.Context()
	go func() {
		if err := mgr.Start(ctx); err != nil {
			t.Errorf("failed to start manager: %v", err)
		}
	}()
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "aro-webhooks"}}
	g.Expect(c.Create(ctx, ns)).To(Succeed())

	newCluster := func(name string) *infrav1exp.AROCluster {
		return &infrav1exp.AROCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name}}
	}
	newMachinePool := func(name string) *infrav1exp.AROMachinePool {
		return &infrav1exp.AROMachinePool{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name, Finalizers: []string{infrav1exp.AROMachinePoolFinalizer}},
			Spec:       infrav1exp.AROMachinePoolSpec{Resources: []runtime.RawExtension{nodePoolResource}},
		}
	}
	newControlPlane := func(name string) *controlplanev1beta2.AROControlPlane {
		cp := newAROControlPlane(hcpCluster("redhatopenshift.azure.com/v20260901preview", nil))
		cp.Name, cp.Namespace = name, ns.Name
		return cp
	}

	// The webhook server may take a moment to start serving.
	utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, false)
	g.Eventually(func() error {
		err := c.Create(ctx, newCluster("default-off"))
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			return nil
		}
		return fmt.Errorf("expected the create to be rejected by the webhook, got: %w", err)
	}, 30*time.Second, 500*time.Millisecond).Should(Succeed())

	t.Run("creates are rejected while the gate is disabled", func(t *testing.T) {
		g := NewWithT(t)
		for _, obj := range []client.Object{newCluster("off"), newMachinePool("off"), newControlPlane("off")} {
			err := c.Create(ctx, obj)
			g.Expect(err).To(HaveOccurred())
			g.Expect(err.Error()).To(ContainSubstring("ARO feature flag is enabled"))
		}
	})

	mp := newMachinePool("pool")
	cp := newControlPlane("cp")
	cluster := newCluster("cluster")
	t.Run("objects can be created while the gate is enabled", func(t *testing.T) {
		g := NewWithT(t)
		utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, true)
		// A typed AROCluster whose control plane endpoint is not known yet.
		g.Expect(c.Create(ctx, cluster)).To(Succeed())
		g.Expect(c.Create(ctx, mp)).To(Succeed())
		g.Expect(c.Create(ctx, cp)).To(Succeed())
	})

	t.Run("the removed spec.identityRef is rejected as an unknown field", func(t *testing.T) {
		g := NewWithT(t)
		utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, true)
		// The typed AROControlPlane can no longer set identityRef, so submit an otherwise valid object as written by
		// a client of an earlier CAPZ version.
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(newControlPlane("legacy-identity-ref"))
		g.Expect(err).NotTo(HaveOccurred())
		legacy := &unstructured.Unstructured{Object: content}
		legacy.SetGroupVersionKind(controlplanev1beta2.GroupVersion.WithKind("AROControlPlane"))
		g.Expect(unstructured.SetNestedMap(legacy.Object, map[string]any{
			"kind":      "AzureClusterIdentity",
			"name":      "aro-identity",
			"namespace": ns.Name,
		}, "spec", "identityRef")).To(Succeed())

		err = c.Create(ctx, legacy, client.FieldValidation(metav1.FieldValidationStrict))
		g.Expect(err).To(MatchError(ContainSubstring(`unknown field "spec.identityRef"`)))
	})

	t.Run("existing objects can be cleaned up after the gate is disabled", func(t *testing.T) {
		g := NewWithT(t)
		utilfeature.SetFeatureGateDuringTest(t, feature.Gates, feature.ARO, false)

		g.Expect(c.Delete(ctx, mp)).To(Succeed())
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(mp), mp)).To(Succeed())
		g.Expect(mp.DeletionTimestamp.IsZero()).To(BeFalse())

		// Removing the finalizer is an update that must be admitted.
		mp.Finalizers = nil
		g.Expect(c.Update(ctx, mp)).To(Succeed())
		g.Eventually(func() bool {
			return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(mp), &infrav1exp.AROMachinePool{}))
		}, 10*time.Second, 200*time.Millisecond).Should(BeTrue())

		g.Expect(c.Delete(ctx, cp)).To(Succeed())
		g.Expect(c.Delete(ctx, cluster)).To(Succeed())
	})
}
