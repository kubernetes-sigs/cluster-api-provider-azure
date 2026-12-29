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

package mutators

import (
	"context"
	"fmt"
	"strings"
	"time"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	"sigs.k8s.io/cluster-api-provider-azure/util/tele"
)

// The createdBy and createdAt keys are unprefixed because ARO-HCP SRE runbooks and leak tracking look them up by
// these names.
const (
	tagCreatedBy = "createdBy"
	tagCreatedAt = "createdAt"

	tagCreatedByValue = "cluster-api-provider-azure"

	// maxAzureResourceTags is the number of tags Azure allows on a resource.
	maxAzureResourceTags = 50
)

// resourceTag is a tag key and value.
type resourceTag struct {
	key, value string
}

// SetHcpOpenShiftResourceTags sets default CAPZ tags on HcpOpenShiftCluster and HcpOpenShiftClustersNodePool
// resources, matched by API group and kind in any API version:
//   - the ownership tag sigs.k8s.io_cluster-api-provider-azure_cluster_<clusterName>: owned,
//   - createdBy: cluster-api-provider-azure,
//   - createdAt: createdAt as a UTC RFC3339 timestamp.
//
// createdAt is the creation time of the AROControlPlane or AROMachinePool, not of the Azure resource. It's stable
// across reconciliations of the same object, but recreating the object, e.g. by clusterctl move, changes it.
//
// A default is only added if the resource doesn't have a tag with the same key, compared case-insensitively as Azure
// does, so the tags the user sets in spec.tags take precedence. The user's tags are always kept, and the defaults are
// added in the order above only while the resource has fewer tags than Azure allows. The ownership tag is skipped for
// an empty cluster name, and createdAt for a zero time.
func SetHcpOpenShiftResourceTags(clusterName string, createdAt time.Time) ResourcesMutator {
	return func(ctx context.Context, us []*unstructured.Unstructured) error {
		_, log, done := tele.StartSpanWithLogger(ctx, "mutators.SetHcpOpenShiftResourceTags")
		defer done()

		var defaults []resourceTag
		if clusterName != "" {
			defaults = append(defaults, resourceTag{infrav1.ClusterTagKey(clusterName), string(infrav1.ResourceLifecycleOwned)})
		}
		defaults = append(defaults, resourceTag{tagCreatedBy, tagCreatedByValue})
		if !createdAt.IsZero() {
			defaults = append(defaults, resourceTag{tagCreatedAt, createdAt.UTC().Format(time.RFC3339)})
		}

		for i, u := range us {
			gk := u.GroupVersionKind().GroupKind()
			if gk.Group != asoredhatopenshiftv2026.GroupVersion.Group || (gk.Kind != scope.HcpClusterKindName && gk.Kind != scope.HcpNodePoolKindName) {
				continue
			}
			if err := setDefaultTags(u, defaults, fmt.Sprintf("spec.resources[%d]", i), log); err != nil {
				return err
			}
		}
		return nil
	}
}

func setDefaultTags(resource *unstructured.Unstructured, defaults []resourceTag, resourcePath string, log logr.Logger) error {
	tagsPath := []string{"spec", "tags"}
	tagsLocation := resourcePath + "." + strings.Join(tagsPath, ".")

	tags, err := stringTags(resource, tagsPath, tagsLocation)
	if err != nil {
		return err
	}

	mutated := false
	for _, tag := range defaults {
		if hasTag(tags, tag.key) {
			continue
		}
		if len(tags) >= maxAzureResourceTags {
			log.V(4).Info("not setting a default tag, the resource has as many tags as Azure allows",
				"location", tagsLocation+"."+tag.key, "maxTags", maxAzureResourceTags)
			continue
		}
		tags[tag.key] = tag.value
		logMutation(log, mutation{
			location: tagsLocation + "." + tag.key,
			val:      tag.value,
			reason:   "because CAPZ default tags should be present on managed resources",
		})
		mutated = true
	}
	if !mutated {
		return nil
	}
	return unstructured.SetNestedStringMap(resource.UnstructuredContent(), tags, tagsPath...)
}

// stringTags returns the tags of the resource, an empty map if spec.tags is omitted or null. Tags that aren't a map of
// strings need a spec change, so they're a terminal error.
func stringTags(resource *unstructured.Unstructured, tagsPath []string, tagsLocation string) (map[string]string, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(resource.UnstructuredContent(), tagsPath...)
	if err != nil {
		return nil, reconcile.TerminalError(fmt.Errorf("invalid %s: %w", tagsLocation, err))
	}
	tags := map[string]string{}
	if !found || raw == nil {
		return tags, nil
	}
	rawTags, ok := raw.(map[string]interface{})
	if !ok {
		return nil, reconcile.TerminalError(fmt.Errorf("invalid %s: expected a map of strings, got %T", tagsLocation, raw))
	}
	for key, val := range rawTags {
		s, ok := val.(string)
		if !ok {
			return nil, reconcile.TerminalError(fmt.Errorf("invalid %s.%s: expected a string, got %T", tagsLocation, key, val))
		}
		tags[key] = s
	}
	return tags, nil
}

// hasTag returns whether tags has the key, compared case-insensitively as Azure compares tag names.
func hasTag(tags map[string]string, key string) bool {
	for k := range tags {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
