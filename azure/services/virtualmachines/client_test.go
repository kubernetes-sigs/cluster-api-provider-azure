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

package virtualmachines

import (
	"testing"

	"sigs.k8s.io/cluster-api-provider-azure/azure"
)

func TestForceDeletionOption(t *testing.T) {
	tests := []struct {
		name             string
		cloudEnvironment string
		wantNil          bool
	}{
		{name: "Azure Stack Hub omits the option", cloudEnvironment: azure.AzureStackCloudName, wantNil: true},
		{name: "Azure Stack Hub selector is case insensitive", cloudEnvironment: "azurestackcloud", wantNil: true},
		{name: "public Azure keeps force deletion enabled", cloudEnvironment: azure.PublicCloudName},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := forceDeletionOption(tt.cloudEnvironment)
			if tt.wantNil && got != nil {
				t.Fatalf("forceDeletionOption(%q) = %t, want nil", tt.cloudEnvironment, *got)
			}
			if !tt.wantNil && (got == nil || !*got) {
				t.Fatalf("forceDeletionOption(%q) = %v, want true", tt.cloudEnvironment, got)
			}
		})
	}
}
