/*
Copyright The Kubernetes Authors.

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

package v1beta1

import (
	"github.com/pkg/errors"
)

// ErrClientSecretNamespaceNotAllowed is returned when an AzureClusterIdentity
// references a client Secret outside the identity's own namespace.
var ErrClientSecretNamespaceNotAllowed = errors.New("spec.clientSecret.namespace must be empty or match the AzureClusterIdentity namespace")

// IsClientSecretNamespaceAllowed reports whether a spec.clientSecret namespace
// may be used by an AzureClusterIdentity in identityNamespace. An empty value
// means the identity's own namespace.
func IsClientSecretNamespaceAllowed(secretNamespace, identityNamespace string) bool {
	return secretNamespace == "" || secretNamespace == identityNamespace
}

// ClientSecretNamespace returns the namespace from which the Secret named by
// spec.clientSecret may be read. An empty spec.clientSecret.namespace resolves
// to the identity's own namespace.
//
// An identity may only reference a Secret in its own namespace. Otherwise
// anyone who can create an AzureClusterIdentity could make the controller read
// a Secret in a namespace they cannot access, such as the controller's own
// namespace, and use or copy its credentials. Callers must use this method
// before every read of the referenced Secret, because objects stored before
// the admission webhook enforced this rule are not revalidated.
func (c *AzureClusterIdentity) ClientSecretNamespace() (string, error) {
	if !IsClientSecretNamespaceAllowed(c.Spec.ClientSecret.Namespace, c.Namespace) {
		return "", errors.Wrapf(ErrClientSecretNamespaceNotAllowed, "AzureClusterIdentity %s/%s references Secret namespace %q",
			c.Namespace, c.Name, c.Spec.ClientSecret.Namespace)
	}
	return c.Namespace, nil
}
