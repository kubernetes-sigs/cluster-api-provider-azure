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
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/msi-dataplane/pkg/dataplane"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
)

// IdentityCredentialsPathAllowedDirsFlag is the manager flag that configures
// the directories AzureClusterIdentity spec.userAssignedIdentityCredentialsPath
// may point into.
const IdentityCredentialsPathAllowedDirsFlag = "identity-credentials-path-allowed-dirs"

// ErrCredentialsPathNotAllowed is returned when an AzureClusterIdentity
// spec.userAssignedIdentityCredentialsPath is not inside a directory allowed by
// the manager. Callers must not read the path or authenticate with it.
var ErrCredentialsPathNotAllowed = errors.New("AzureClusterIdentity spec.userAssignedIdentityCredentialsPath is not allowed")

// identityCredentialsPaths holds the operator-configured directories that
// spec.userAssignedIdentityCredentialsPath may point into. Empty (the default)
// disables the UserAssignedIdentityCredential identity type.
var identityCredentialsPaths = &identityFileAllowlist{
	flag:          IdentityCredentialsPathAllowedDirsFlag,
	kind:          "managed identity credentials",
	disabled:      "reading managed identity credentials from the manager filesystem is disabled; use another identity type",
	errNotAllowed: ErrCredentialsPathNotAllowed,
}

// SetIdentityCredentialsPathAllowedDirs configures the directories that an
// AzureClusterIdentity spec.userAssignedIdentityCredentialsPath may point
// into. The rules are those of SetIdentityCertPathAllowedDirs, and no
// directory may overlap one allowed for spec.certPath. Passing no directories
// disables the field, which is the default.
func SetIdentityCredentialsPathAllowedDirs(dirs []string) error {
	return identityCredentialsPaths.setAllowedDirs(dirs, identityCertPaths)
}

// ValidateIdentityCredentialsPath reports whether credsPath is lexically
// inside one of the allowed directories. It does not touch the filesystem, so
// it is safe to call from admission webhooks without revealing whether a file
// exists.
func ValidateIdentityCredentialsPath(credsPath string) error {
	return identityCredentialsPaths.validate(credsPath)
}

// ReadIdentityCredentialsFile reads the managed identity credentials file at
// credsPath, with the same confinement as ReadIdentityCertFile. A path outside
// the directories allowed by SetIdentityCredentialsPathAllowedDirs wraps
// ErrCredentialsPathNotAllowed.
func ReadIdentityCredentialsFile(credsPath string) ([]byte, error) {
	return identityCredentialsPaths.read(credsPath)
}

// userAssignedIdentityCredentialReloadInterval is how long a loaded managed
// identity credentials file is used before GetToken reads it again.
const userAssignedIdentityCredentialReloadInterval = 5 * time.Minute

// userAssignedIdentityCredential authenticates with a managed identity
// credentials file, like msi-dataplane's NewUserAssignedIdentityCredential,
// with two differences:
//
//   - msi-dataplane takes a path and reads it again by name for as long as the
//     credential lives. Here every read, reloads included, goes through
//     ReadIdentityCredentialsFile, so the file stays confined to the allowed
//     directories even if a symlink under them changes after the first check.
//   - Both switch to a reloaded file only when its not_before is newer. Here
//     the switch also waits until that not_before has passed, so a file
//     rotated ahead of time does not replace a credential that is still valid
//     with one that is not valid yet.
//
// Reloads happen in GetToken, at most once per reload interval or when a
// pending file's not_before arrives, so there is no background goroutine to
// stop.
type userAssignedIdentityCredential struct {
	path       string
	clientOpts azcore.ClientOptions
	logger     *logr.Logger
	interval   time.Duration
	now        func() time.Time

	mu         sync.Mutex
	current    azcore.TokenCredential
	notBefore  time.Time
	nextReload time.Time
}

func newUserAssignedIdentityCredential(credsPath string, opts azcore.ClientOptions, logger *logr.Logger) (*userAssignedIdentityCredential, error) {
	c := &userAssignedIdentityCredential{
		path:       credsPath,
		clientOpts: opts,
		logger:     logger,
		interval:   userAssignedIdentityCredentialReloadInterval,
		now:        time.Now,
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.loadLocked(); err != nil {
		return nil, err
	}
	return c, nil
}

// GetToken implements azcore.TokenCredential.
func (c *userAssignedIdentityCredential) GetToken(ctx context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return c.credential().GetToken(ctx, options)
}

func (c *userAssignedIdentityCredential) credential() azcore.TokenCredential {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.now().Before(c.nextReload) {
		// Keep the credential already loaded if the file cannot be read now,
		// as msi-dataplane does; it stays valid until its own expiry.
		if err := c.loadLocked(); err != nil && c.logger != nil {
			c.logger.Error(err, "failed to reload managed identity credentials file; using the credential loaded before", "path", c.path)
		}
	}
	return c.current
}

// loadLocked reads the credentials file and switches to it if it is the first
// one, or if its not_before is newer than the one in use and has passed.
// c.mu must be held.
func (c *userAssignedIdentityCredential) loadLocked() error {
	c.nextReload = c.now().Add(c.interval)

	data, err := ReadIdentityCredentialsFile(c.path)
	if err != nil {
		return err
	}
	var creds dataplane.UserAssignedIdentityCredentials
	if err := json.Unmarshal(data, &creds); err != nil {
		// Do not wrap the JSON error: it can quote parts of the file.
		return errors.Errorf("failed to parse managed identity credentials file %q as JSON", c.path)
	}
	if creds.NotBefore == nil {
		return errors.Errorf("managed identity credentials file %q has no not_before", c.path)
	}
	notBefore, err := time.Parse(time.RFC3339, *creds.NotBefore)
	if err != nil {
		// Do not wrap the parse error: it quotes the value from the file.
		return errors.Errorf("managed identity credentials file %q has an invalid not_before; it must be an RFC 3339 time", c.path)
	}
	if c.current != nil {
		if !notBefore.After(c.notBefore) {
			return nil
		}
		// A rotated file can be written before its credential becomes valid.
		// Keep the current credential until then, and reload again right at
		// not_before to switch.
		if now := c.now(); notBefore.After(now) {
			if notBefore.Before(c.nextReload) {
				c.nextReload = notBefore
			}
			return nil
		}
	}
	cred, err := dataplane.GetCredential(c.clientOpts, creds)
	if err != nil {
		return errors.Wrapf(err, "failed to create credential from managed identity credentials file %q", c.path)
	}
	c.current = cred
	c.notBefore = notBefore
	return nil
}
