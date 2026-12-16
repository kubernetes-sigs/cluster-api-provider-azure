/*
Copyright 2025 The Kubernetes Authors.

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

package controllers

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav2exp "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

var _ = Describe("AROControlPlaneReconciler watches", func() {
	var (
		c         client.Client
		namespace string
		stopMgr   context.CancelFunc
	)

	BeforeEach(func(ctx SpecContext) {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
		Expect(cplane.AddToScheme(scheme)).To(Succeed())
		Expect(infrav2exp.AddToScheme(scheme)).To(Succeed())

		// A manager of its own, so the AROControlPlane types are in its scheme and its cache.
		mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
			Scheme:     scheme,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		// The test reads and writes through the API server, so it doesn't depend on the manager's cache having seen
		// its own changes.
		c, err = client.New(testEnv.Config, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

		reconciler := &AROControlPlaneReconciler{Client: mgr.GetClient()}
		Expect(reconciler.SetupWithManager(ctx, mgr, controller.Options{MaxConcurrentReconciles: 1})).To(Succeed())
		// The service never gets the infrastructure ready, so the control plane only gets its finalizer and the
		// block-move annotation.
		reconciler.getNewAROControlPlaneReconciler = fakeAROControlPlaneService(waitingForInfrastructure, nil, nil)

		mgrCtx, cancel := context.WithCancel(context.Background())
		stopMgr = cancel
		go func() {
			defer GinkgoRecover()
			Expect(mgr.Start(mgrCtx)).To(Succeed())
		}()
		Expect(mgr.GetCache().WaitForCacheSync(ctx)).To(BeTrue())

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "arocontrolplane-watch-"}}
		Expect(c.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name
	})

	AfterEach(func() {
		stopMgr()
	})

	It("reconciles a control plane when only its Cluster owner reference is added", func(ctx SpecContext) {
		// The Cluster doesn't reference the control plane, so only the AROControlPlane watch can reconcile it.
		cluster := createCluster(testClusterName, namespace, false)
		cluster.UID = ""
		cluster.Generation = 0
		Expect(c.Create(ctx, cluster)).To(Succeed())

		controlPlane := createControlPlane(testControlPlaneName, namespace, nil, false)
		controlPlane.UID = ""
		controlPlane.Generation = 0
		controlPlane.Finalizers = nil
		delete(controlPlane.Annotations, clusterctlv1.BlockMoveAnnotation)
		controlPlane.Labels = map[string]string{clusterv1.ClusterNameLabel: testClusterName}
		Expect(c.Create(ctx, controlPlane)).To(Succeed())
		key := client.ObjectKeyFromObject(controlPlane)

		// Without the owner reference the controller waits for it.
		Consistently(func(g Gomega) {
			g.Expect(c.Get(ctx, key, controlPlane)).To(Succeed())
			g.Expect(controlPlane.Finalizers).To(BeEmpty())
		}, "2s", "200ms").Should(Succeed())

		// CAPI sets the owner reference without changing the generation, the labels or the annotations.
		generation := controlPlane.Generation
		patchBase := client.MergeFrom(controlPlane.DeepCopy())
		controlPlane.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(),
			Kind:       "Cluster",
			Name:       cluster.Name,
			UID:        cluster.UID,
		}}
		Expect(c.Patch(ctx, controlPlane, patchBase)).To(Succeed())
		Expect(controlPlane.Generation).To(Equal(generation))

		Eventually(func(g Gomega) {
			g.Expect(c.Get(ctx, key, controlPlane)).To(Succeed())
			g.Expect(controlPlane.Finalizers).To(ContainElement(cplane.AROControlPlaneFinalizer))
			g.Expect(controlPlane.Annotations).To(HaveKeyWithValue(clusterctlv1.BlockMoveAnnotation, "true"))
		}, "20s", "200ms").Should(Succeed())
	})
})
