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
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
)

// These tests change process-wide configuration, so they must not run in parallel.

func setTestIdentityCredentialsDirs(t *testing.T, dirs ...string) {
	t.Helper()
	if err := SetIdentityCredentialsPathAllowedDirs(dirs); err != nil {
		t.Fatalf("SetIdentityCredentialsPathAllowedDirs(%v): %v", dirs, err)
	}
	t.Cleanup(func() { _ = SetIdentityCredentialsPathAllowedDirs(nil) })
}

func TestSetIdentityCredentialsPathAllowedDirs(t *testing.T) {
	t.Cleanup(func() { _ = SetIdentityCredentialsPathAllowedDirs(nil) })
	t.Cleanup(func() { _ = SetIdentityCertPathAllowedDirs(nil) })

	tests := []struct {
		name      string
		certDirs  []string
		credsDirs []string
		want      []string
		wantErr   string
	}{
		{name: "nil disables", want: []string{}},
		{name: "absolute dirs are cleaned", credsDirs: []string{"/etc/capz/mi/"}, want: []string{"/etc/capz/mi"}},
		{name: "relative dir is rejected", credsDirs: []string{"mi"}, wantErr: "--identity-credentials-path-allowed-dirs: \"mi\" must be an absolute path"},
		{name: "dot-dot is rejected", credsDirs: []string{"/a/../b"}, wantErr: `must not contain ".."`},
		{name: "filesystem root is rejected", credsDirs: []string{"/"}, wantErr: "must not be the filesystem root"},
		{name: "nested dirs are rejected", credsDirs: []string{"/mi", "/mi/team"}, wantErr: "must not be nested"},
		{name: "dirs disjoint from the certPath dirs are allowed", certDirs: []string{"/etc/capz/certs"}, credsDirs: []string{"/etc/capz/mi"}, want: []string{"/etc/capz/mi"}},
		{name: "a dir also allowed for certPath is rejected", certDirs: []string{"/etc/capz"}, credsDirs: []string{"/etc/capz/"}, wantErr: "overlaps \"/etc/capz\" from --identity-cert-path-allowed-dirs"},
		{name: "a dir inside a certPath dir is rejected", certDirs: []string{"/etc/capz"}, credsDirs: []string{"/etc/capz/mi"}, wantErr: "each flag needs its own directories"},
		{name: "a dir containing a certPath dir is rejected", certDirs: []string{"/etc/capz/certs"}, credsDirs: []string{"/etc/capz"}, wantErr: "each flag needs its own directories"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(SetIdentityCredentialsPathAllowedDirs(nil)).To(Succeed())
			g.Expect(SetIdentityCertPathAllowedDirs(tc.certDirs)).To(Succeed())
			err := SetIdentityCredentialsPathAllowedDirs(tc.credsDirs)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				g.Expect(identityCredentialsPaths.allowedDirs()).To(BeEmpty())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(identityCredentialsPaths.allowedDirs()).To(Equal(tc.want))
		})
	}
}

// TestSetIdentityCertPathAllowedDirsOverlapsCredentials checks the overlap in
// the other order: setting certPath dirs after the credentials dirs.
func TestSetIdentityCertPathAllowedDirsOverlapsCredentials(t *testing.T) {
	g := NewWithT(t)
	setTestIdentityCredentialsDirs(t, "/etc/capz/mi")
	t.Cleanup(func() { _ = SetIdentityCertPathAllowedDirs(nil) })

	g.Expect(SetIdentityCertPathAllowedDirs([]string{"/etc/capz"})).To(MatchError(ContainSubstring("overlaps \"/etc/capz/mi\" from --identity-credentials-path-allowed-dirs")))
	g.Expect(identityCertPathAllowedDirs()).To(BeEmpty())
	g.Expect(SetIdentityCertPathAllowedDirs([]string{"/etc/capz/certs"})).To(Succeed())
}

func TestReadIdentityCredentialsFile(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "mi")
	certs := filepath.Join(base, "certs")
	outside := filepath.Join(base, "outside")

	const credsContent = `{"client_id":"x"}` //nolint:gosec // test data, not a credential
	const secretContent = "other-identity-credentials"

	writeTestFile(t, filepath.Join(allowed, "creds.json"), credsContent)
	writeTestFile(t, filepath.Join(outside, "creds.json"), secretContent)
	writeTestFile(t, filepath.Join(certs, "tls.pem"), secretContent)
	if err := os.Symlink(filepath.Join("..", "outside", "creds.json"), filepath.Join(allowed, "escape.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "creds.json"), filepath.Join(allowed, "abs.json")); err != nil {
		t.Fatal(err)
	}
	// A Kubernetes Secret volume layout: file -> ..data/file, ..data -> timestamped dir.
	writeTestFile(t, filepath.Join(allowed, "..2026_12_10", "rotated.json"), credsContent)
	if err := os.Symlink("..2026_12_10", filepath.Join(allowed, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..data", "rotated.json"), filepath.Join(allowed, "rotated.json")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name          string
		credsDirs     []string
		certDirs      []string
		path          string
		want          string
		wantNotAllow  bool
		wantEscape    bool
		wantErrSubstr string
	}{
		{name: "disabled by default", path: filepath.Join(allowed, "creds.json"), wantNotAllow: true},
		{name: "file inside the allowed dir", credsDirs: []string{allowed}, path: filepath.Join(allowed, "creds.json"), want: credsContent},
		{name: "Secret volume symlinks inside the allowed dir", credsDirs: []string{allowed}, path: filepath.Join(allowed, "rotated.json"), want: credsContent},
		{name: "file outside the allowed dir", credsDirs: []string{allowed}, path: filepath.Join(outside, "creds.json"), wantNotAllow: true},
		{name: "relative path", credsDirs: []string{allowed}, path: "creds.json", wantNotAllow: true},
		{name: "dot-dot path", credsDirs: []string{allowed}, path: allowed + "/../outside/creds.json", wantNotAllow: true},
		{name: "relative symlink leaving the allowed dir", credsDirs: []string{allowed}, path: filepath.Join(allowed, "escape.json"), wantEscape: true},
		{name: "absolute symlink", credsDirs: []string{allowed}, path: filepath.Join(allowed, "abs.json"), wantEscape: true},
		// The certPath allowlist does not open the credentials reader.
		{name: "file in a certPath dir", credsDirs: []string{allowed}, certDirs: []string{certs}, path: filepath.Join(certs, "tls.pem"), wantNotAllow: true},
		{name: "missing file", credsDirs: []string{allowed}, path: filepath.Join(allowed, "missing.json"), wantErrSubstr: "failed to read managed identity credentials file"},
		{name: "directory", credsDirs: []string{allowed}, path: filepath.Join(allowed, "..data"), wantErrSubstr: "not a regular file"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			setTestIdentityCredentialsDirs(t, tc.credsDirs...)
			setTestIdentityCertDirs(t, tc.certDirs...)

			got, err := ReadIdentityCredentialsFile(tc.path)
			validateErr := ValidateIdentityCredentialsPath(tc.path)
			switch {
			case tc.wantNotAllow:
				g.Expect(errors.Is(err, ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", err)
				g.Expect(errors.Is(validateErr, ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", validateErr)
				g.Expect(errors.Is(err, ErrCertPathNotAllowed)).To(BeFalse())
				g.Expect(got).To(BeNil())
			case tc.wantEscape:
				g.Expect(errors.Is(err, ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", err)
				g.Expect(err).To(MatchError(ContainSubstring("spec.userAssignedIdentityCredentialsPath is not allowed")))
				g.Expect(validateErr).NotTo(HaveOccurred())
				g.Expect(got).To(BeNil())
			case tc.wantErrSubstr != "":
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErrSubstr)))
				g.Expect(errors.Is(err, ErrCredentialsPathNotAllowed)).To(BeFalse())
				g.Expect(got).To(BeNil())
			default:
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(validateErr).NotTo(HaveOccurred())
				g.Expect(string(got)).To(Equal(tc.want))
			}
			if err != nil {
				g.Expect(err.Error()).NotTo(ContainSubstring(secretContent))
			}
		})
	}
}

// readTestCredentials returns the managed identity credentials test fixture as
// a JSON object.
func readTestCredentials(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "test", "setup", "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	var creds map[string]any
	if err := json.Unmarshal(data, &creds); err != nil {
		t.Fatal(err)
	}
	return creds
}

func writeTestCredentials(t *testing.T, path string, creds map[string]any) {
	t.Helper()
	data, err := json.Marshal(creds)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(data))
}

func withNotBefore(creds map[string]any, notBefore string) map[string]any {
	c := make(map[string]any, len(creds))
	for k, v := range creds {
		c[k] = v
	}
	c["not_before"] = notBefore
	return c
}

func TestUserAssignedIdentityCredential(t *testing.T) {
	creds := readTestCredentials(t)

	newCred := func(t *testing.T, path string) (*userAssignedIdentityCredential, *time.Time) {
		t.Helper()
		g := NewWithT(t)
		c, err := newUserAssignedIdentityCredential(path, azcore.ClientOptions{}, &logr.Logger{})
		g.Expect(err).NotTo(HaveOccurred())
		now := time.Now()
		c.now = func() time.Time { return now }
		return c, &now
	}

	t.Run("not allowed path is never read", func(t *testing.T) {
		g := NewWithT(t)
		base := t.TempDir()
		allowed := filepath.Join(base, "mi")
		outside := filepath.Join(base, "outside", "creds.json")
		writeTestCredentials(t, outside, creds)
		setTestIdentityCredentialsDirs(t, allowed)

		c, err := newUserAssignedIdentityCredential(outside, azcore.ClientOptions{}, nil)
		g.Expect(c).To(BeNil())
		g.Expect(errors.Is(err, ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", err)

		// The cache factory goes through the same reader.
		cred, err := azureCredentialFactory{}.newUserAssignedManagedIdentityCredentials(t.Context(), outside, azcore.ClientOptions{}, nil)
		g.Expect(cred).To(BeNil())
		g.Expect(errors.Is(err, ErrCredentialsPathNotAllowed)).To(BeTrue(), "got %v", err)
	})

	t.Run("loads a file in an allowed dir", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		path := filepath.Join(dir, "creds.json")
		writeTestCredentials(t, path, creds)
		setTestIdentityCredentialsDirs(t, dir)

		cred, err := azureCredentialFactory{}.newUserAssignedManagedIdentityCredentials(t.Context(), path, azcore.ClientOptions{}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cred).To(BeAssignableToTypeOf(&userAssignedIdentityCredential{}))
	})

	t.Run("reload picks up a newer not_before only after the interval", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		path := filepath.Join(dir, "creds.json")
		writeTestCredentials(t, path, withNotBefore(creds, "2025-02-07T13:29:00Z"))
		setTestIdentityCredentialsDirs(t, dir)

		c, now := newCred(t, path)
		first := c.current
		c.nextReload = now.Add(c.interval)

		writeTestCredentials(t, path, withNotBefore(creds, "2025-03-07T13:29:00Z"))
		g.Expect(c.credential()).To(BeIdenticalTo(first), "reloaded before the interval")

		*now = now.Add(c.interval)
		second := c.credential()
		g.Expect(second).NotTo(BeIdenticalTo(first))
		g.Expect(c.notBefore).To(Equal(time.Date(2025, 3, 7, 13, 29, 0, 0, time.UTC)))

		// An older file is ignored.
		writeTestCredentials(t, path, withNotBefore(creds, "2025-01-07T13:29:00Z"))
		*now = now.Add(c.interval)
		g.Expect(c.credential()).To(BeIdenticalTo(second))
	})

	t.Run("a rotated file is used only once its not_before has passed", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		path := filepath.Join(dir, "creds.json")
		writeTestCredentials(t, path, withNotBefore(creds, "2026-12-15T12:00:00Z"))
		setTestIdentityCredentialsDirs(t, dir)

		c, now := newCred(t, path)
		first := c.current
		g.Expect(c.interval).To(Equal(5 * time.Minute))

		// Rotated at 13:00 with a credential that becomes valid at 13:13.
		validFrom := time.Date(2026, 12, 15, 13, 13, 0, 0, time.UTC)
		writeTestCredentials(t, path, withNotBefore(creds, validFrom.Format(time.RFC3339)))

		*now = time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
		c.nextReload = *now
		g.Expect(c.credential()).To(BeIdenticalTo(first), "switched before not_before")
		g.Expect(c.nextReload).To(Equal(now.Add(c.interval)))

		// The next reload comes at not_before rather than a full interval later.
		*now = time.Date(2026, 12, 15, 13, 10, 0, 0, time.UTC)
		g.Expect(c.credential()).To(BeIdenticalTo(first), "switched before not_before")
		g.Expect(c.nextReload).To(Equal(validFrom))

		*now = validFrom.Add(-time.Second)
		g.Expect(c.credential()).To(BeIdenticalTo(first), "reloaded before nextReload")

		*now = validFrom
		g.Expect(c.credential()).NotTo(BeIdenticalTo(first))
		g.Expect(c.notBefore).To(Equal(validFrom))
	})

	t.Run("the first load uses a file whose not_before has not passed", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		path := filepath.Join(dir, "creds.json")
		writeTestCredentials(t, path, withNotBefore(creds, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)))
		setTestIdentityCredentialsDirs(t, dir)

		// There is no other credential to keep, as with msi-dataplane.
		c, err := newUserAssignedIdentityCredential(path, azcore.ClientOptions{}, nil)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(c.current).NotTo(BeNil())
	})

	t.Run("reload through a symlink swapped to leave the allowed dir keeps the old credential", func(t *testing.T) {
		g := NewWithT(t)
		base := t.TempDir()
		allowed := filepath.Join(base, "mi")
		writeTestCredentials(t, filepath.Join(allowed, "..v1", "creds.json"), withNotBefore(creds, "2025-02-07T13:29:00Z"))
		g.Expect(os.Symlink("..v1", filepath.Join(allowed, "..data"))).To(Succeed())
		g.Expect(os.Symlink(filepath.Join("..data", "creds.json"), filepath.Join(allowed, "creds.json"))).To(Succeed())
		// Another identity's newer credentials outside the allowed dir.
		writeTestCredentials(t, filepath.Join(base, "other", "creds.json"), withNotBefore(creds, "2026-02-07T13:29:00Z"))
		setTestIdentityCredentialsDirs(t, allowed)

		c, now := newCred(t, filepath.Join(allowed, "creds.json"))
		first := c.current

		// Swap ..data to point outside, the way the kubelet swaps it on rotation.
		g.Expect(os.Remove(filepath.Join(allowed, "..data"))).To(Succeed())
		g.Expect(os.Symlink(filepath.Join("..", "other"), filepath.Join(allowed, "..data"))).To(Succeed())

		*now = now.Add(c.interval)
		g.Expect(c.credential()).To(BeIdenticalTo(first))
		g.Expect(c.notBefore).To(Equal(time.Date(2025, 2, 7, 13, 29, 0, 0, time.UTC)))
	})

	t.Run("Secret volume rotation through ..data is picked up", func(t *testing.T) {
		g := NewWithT(t)
		allowed := t.TempDir()
		writeTestCredentials(t, filepath.Join(allowed, "..v1", "creds.json"), withNotBefore(creds, "2025-02-07T13:29:00Z"))
		g.Expect(os.Symlink("..v1", filepath.Join(allowed, "..data"))).To(Succeed())
		g.Expect(os.Symlink(filepath.Join("..data", "creds.json"), filepath.Join(allowed, "creds.json"))).To(Succeed())
		setTestIdentityCredentialsDirs(t, allowed)

		c, now := newCred(t, filepath.Join(allowed, "creds.json"))
		first := c.current

		writeTestCredentials(t, filepath.Join(allowed, "..v2", "creds.json"), withNotBefore(creds, "2025-03-07T13:29:00Z"))
		g.Expect(os.Remove(filepath.Join(allowed, "..data"))).To(Succeed())
		g.Expect(os.Symlink("..v2", filepath.Join(allowed, "..data"))).To(Succeed())
		g.Expect(os.RemoveAll(filepath.Join(allowed, "..v1"))).To(Succeed())

		*now = now.Add(c.interval)
		g.Expect(c.credential()).NotTo(BeIdenticalTo(first))
		g.Expect(c.notBefore).To(Equal(time.Date(2025, 3, 7, 13, 29, 0, 0, time.UTC)))
	})

	t.Run("invalid files", func(t *testing.T) {
		dir := t.TempDir()
		setTestIdentityCredentialsDirs(t, dir)
		noNotBefore := withNotBefore(creds, "")
		delete(noNotBefore, "not_before")
		noSecret := withNotBefore(creds, "2025-02-07T13:29:00Z")
		delete(noSecret, "client_secret")

		tests := []struct {
			name    string
			content string
			creds   map[string]any
			wantErr string
		}{
			{name: "not JSON", content: "not-json other-identity-credentials", wantErr: "as JSON"},
			{name: "missing not_before", creds: noNotBefore, wantErr: "has no not_before"},
			{name: "invalid not_before", creds: withNotBefore(creds, "yesterday"), wantErr: "invalid not_before"},
			{name: "missing client_secret", creds: noSecret, wantErr: "failed to create credential"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				g := NewWithT(t)
				path := filepath.Join(dir, "creds.json")
				if tc.creds != nil {
					writeTestCredentials(t, path, tc.creds)
				} else {
					writeTestFile(t, path, tc.content)
				}
				c, err := newUserAssignedIdentityCredential(path, azcore.ClientOptions{}, nil)
				g.Expect(c).To(BeNil())
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				g.Expect(err.Error()).NotTo(ContainSubstring("other-identity-credentials"))
			})
		}
	})
}
