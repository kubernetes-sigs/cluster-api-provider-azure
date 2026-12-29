//go:build e2e
// +build e2e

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

package e2e

import (
	"context"

	asoresourcesv1 "github.com/Azure/azure-service-operator/v2/api/resources/v1api20200601"
	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// asoMoveMarkerAnnotation is set on an ASO resource before `clusterctl move` so the test can tell a moved object
	// (which keeps the annotation) from one that CAPZ recreated on the target (which does not have it).
	asoMoveMarkerAnnotation = "e2e.cluster-api-provider-azure.sigs.k8s.io/move-marker"
	// prePauseReconcilePolicyAnnotation mirrors the annotation CAPZ uses to remember an ASO resource's reconcile
	// policy while the owning cluster is paused.
	prePauseReconcilePolicyAnnotation = "sigs.k8s.io/cluster-api-provider-azure-pre-pause-reconcile-policy"
)

// asoMoveExpectations records the state of ASO resources before `clusterctl move` so it can be verified afterwards.
type asoMoveExpectations struct {
	namespace             string
	ownedName             string
	marker                string
	reconcilePolicy       string
	hasReconcilePolicy    bool
	unrelatedResourceName string
}

// prepareASOResourcesForMove marks the CAPZ-owned ASO ResourceGroup of the cluster so the test can verify it is moved
// rather than recreated, and creates an unrelated ASO ResourceGroup that `clusterctl move` must leave on the source.
func prepareASOResourcesForMove(ctx context.Context, c client.Client, namespace, clusterName string) asoMoveExpectations {
	groups := &asoresourcesv1.ResourceGroupList{}
	Expect(c.List(ctx, groups, client.InNamespace(namespace), client.MatchingLabels{clusterv1.ClusterNameLabel: clusterName})).To(Succeed())
	Expect(groups.Items).To(HaveLen(1), "expected exactly one CAPZ-owned ASO ResourceGroup for cluster %s/%s", namespace, clusterName)
	owned := &groups.Items[0]
	Expect(owned.GetOwnerReferences()).NotTo(BeEmpty(), "expected the ASO ResourceGroup %s/%s to be owned by a CAPZ resource", namespace, owned.Name)

	policy, hasPolicy := owned.GetAnnotations()[asoannotations.ReconcilePolicy]
	expectations := asoMoveExpectations{
		namespace:             namespace,
		ownedName:             owned.Name,
		marker:                util.RandomString(8),
		reconcilePolicy:       policy,
		hasReconcilePolicy:    hasPolicy,
		unrelatedResourceName: "capz-e2e-unrelated-" + util.RandomString(6),
	}

	Byf("Marking the CAPZ-owned ASO ResourceGroup %s/%s", namespace, owned.Name)
	before := owned.DeepCopy()
	annotations := owned.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[asoMoveMarkerAnnotation] = expectations.marker
	owned.SetAnnotations(annotations)
	Expect(c.Patch(ctx, owned, client.MergeFrom(before))).To(Succeed())

	// The unrelated ResourceGroup is never reconciled with Azure: the "skip" reconcile policy makes ASO leave the
	// Azure resource alone on create and on delete.
	Byf("Creating an unrelated ASO ResourceGroup %s/%s", namespace, expectations.unrelatedResourceName)
	unrelated := &asoresourcesv1.ResourceGroup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      expectations.unrelatedResourceName,
			Annotations: map[string]string{
				asoannotations.ReconcilePolicy: string(asoannotations.ReconcilePolicySkip),
			},
		},
		Spec: asoresourcesv1.ResourceGroup_Spec{
			Location: owned.Spec.Location,
		},
	}
	Expect(c.Create(ctx, unrelated)).To(Succeed())

	return expectations
}

// verifyASOResourcesMoved checks that `clusterctl move` moved the CAPZ-owned ASO ResourceGroup, that CAPZ restored its
// reconcile policy on the target, and that the unrelated ASO ResourceGroup stayed on the source.
func verifyASOResourcesMoved(ctx context.Context, source, target client.Client, expectations asoMoveExpectations, intervals ...interface{}) {
	By("Verifying the CAPZ-owned ASO ResourceGroup was moved, not recreated")
	key := client.ObjectKey{Namespace: expectations.namespace, Name: expectations.ownedName}
	Eventually(func(g Gomega) {
		moved := &asoresourcesv1.ResourceGroup{}
		g.Expect(target.Get(ctx, key, moved)).To(Succeed())
		annotations := moved.GetAnnotations()
		g.Expect(annotations).To(HaveKeyWithValue(asoMoveMarkerAnnotation, expectations.marker))
		g.Expect(annotations).NotTo(HaveKey(prePauseReconcilePolicyAnnotation))
		if expectations.hasReconcilePolicy {
			g.Expect(annotations).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, expectations.reconcilePolicy))
		} else {
			g.Expect(annotations).NotTo(HaveKey(asoannotations.ReconcilePolicy))
		}
	}, intervals...).Should(Succeed())

	By("Verifying the unrelated ASO ResourceGroup stayed on the source")
	unrelatedKey := client.ObjectKey{Namespace: expectations.namespace, Name: expectations.unrelatedResourceName}
	Expect(source.Get(ctx, unrelatedKey, &asoresourcesv1.ResourceGroup{})).To(Succeed())
	err := target.Get(ctx, unrelatedKey, &asoresourcesv1.ResourceGroup{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected the unrelated ASO ResourceGroup not to be moved, got: %v", err)
}
