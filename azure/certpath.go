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

package azure

import (
	"github.com/pkg/errors"
)

// IdentityCertPathAllowedDirsFlag is the manager flag that configures the
// directories AzureClusterIdentity spec.certPath may point into.
const IdentityCertPathAllowedDirsFlag = "identity-cert-path-allowed-dirs"

// maxIdentityCertFileSize caps how much of a certificate file is read.
// PEM or PKCS#12 bundles for a service principal are a few KiB.
const maxIdentityCertFileSize = maxIdentityFileSize

// ErrCertPathNotAllowed is returned when an AzureClusterIdentity spec.certPath
// is not inside a directory allowed by the manager. Callers must not read the
// path or copy anything from it.
var ErrCertPathNotAllowed = errors.New("AzureClusterIdentity spec.certPath is not allowed")

// identityCertPaths holds the operator-configured directories that
// spec.certPath may point into. Empty (the default) disables certPath.
var identityCertPaths = &identityFileAllowlist{
	flag:          IdentityCertPathAllowedDirsFlag,
	kind:          "certificate",
	disabled:      "reading certificates from the manager filesystem is disabled; reference a Secret with spec.clientSecret instead",
	errNotAllowed: ErrCertPathNotAllowed,
}

// SetIdentityCertPathAllowedDirs configures the directories that an
// AzureClusterIdentity spec.certPath may point into. Each directory must be an
// absolute path other than the filesystem root, without "..", and no directory
// may be inside another or overlap a directory allowed by
// SetIdentityCredentialsPathAllowedDirs. Passing no directories disables
// spec.certPath, which is the default.
//
// spec.certPath is controlled by whoever can write an AzureClusterIdentity, so
// it must never make the manager read a file the operator did not put there.
func SetIdentityCertPathAllowedDirs(dirs []string) error {
	return identityCertPaths.setAllowedDirs(dirs, identityCredentialsPaths)
}

func identityCertPathAllowedDirs() []string {
	return identityCertPaths.allowedDirs()
}

// ValidateIdentityCertPath reports whether certPath is lexically inside one of
// the allowed directories. It does not touch the filesystem, so it is safe to
// call from admission webhooks without revealing whether a file exists.
func ValidateIdentityCertPath(certPath string) error {
	return identityCertPaths.validate(certPath)
}

// CheckIdentityCertPath reports whether certPath is allowed, with the checks
// ReadIdentityCertFile runs before it opens the file: it must be inside an
// allowed directory, and every symlink on the way must be relative and stay
// inside it. Either violation wraps ErrCertPathNotAllowed. It does not read
// the file, and a missing file is not an error.
func CheckIdentityCertPath(certPath string) error {
	_, _, err := identityCertPaths.check(certPath)
	return err
}

// ReadIdentityCertFile reads the AzureClusterIdentity certificate at certPath.
// The path must be inside a directory allowed by
// SetIdentityCertPathAllowedDirs, and every symlink on the way must be
// relative and stay inside it. Either violation wraps ErrCertPathNotAllowed;
// any other error is a read failure. The file is then opened through an os.Root for that
// directory, so a symlink swapped in after the check cannot escape either, and
// it must be a regular file no larger than 1 MiB.
func ReadIdentityCertFile(certPath string) ([]byte, error) {
	return identityCertPaths.read(certPath)
}
