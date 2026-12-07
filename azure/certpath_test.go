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
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
)

// These tests change process-wide configuration, so they must not run in parallel.

func setTestIdentityCertDirs(t *testing.T, dirs ...string) {
	t.Helper()
	if err := SetIdentityCertPathAllowedDirs(dirs); err != nil {
		t.Fatalf("SetIdentityCertPathAllowedDirs(%v): %v", dirs, err)
	}
	t.Cleanup(func() { _ = SetIdentityCertPathAllowedDirs(nil) })
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSetIdentityCertPathAllowedDirs(t *testing.T) {
	t.Cleanup(func() { _ = SetIdentityCertPathAllowedDirs(nil) })

	tests := []struct {
		name    string
		dirs    []string
		want    []string
		wantErr string
	}{
		{name: "nil disables", dirs: nil, want: []string{}},
		{name: "blank entries are ignored", dirs: []string{"", "  "}, want: []string{}},
		{name: "absolute dirs are cleaned", dirs: []string{"/etc/capz/certs/", "/a/./b//c"}, want: []string{"/etc/capz/certs", "/a/b/c"}},
		{name: "relative dir is rejected", dirs: []string{"certs"}, wantErr: "must be an absolute path"},
		{name: "dot-dot is rejected", dirs: []string{"/a/b/../c"}, wantErr: `must not contain ".."`},
		{name: "trailing dot-dot is rejected", dirs: []string{"/etc/.."}, wantErr: `must not contain ".."`},
		{name: "filesystem root is rejected", dirs: []string{"/"}, wantErr: "must not be the filesystem root"},
		{name: "filesystem root after cleaning is rejected", dirs: []string{"//"}, wantErr: "must not be the filesystem root"},
		// Nested directories would make the result depend on flag order, so
		// both orders are rejected.
		{name: "nested dirs, outer first, are rejected", dirs: []string{"/certs", "/certs/team"}, wantErr: "must not be nested"},
		{name: "nested dirs, inner first, are rejected", dirs: []string{"/certs/team", "/certs"}, wantErr: "must not be nested"},
		{name: "nested dirs after cleaning are rejected", dirs: []string{"/certs/", "/certs/./team"}, wantErr: "must not be nested"},
		{name: "duplicate dirs collapse", dirs: []string{"/certs", "/certs/"}, want: []string{"/certs"}},
		{name: "sibling dirs sharing a name prefix are allowed", dirs: []string{"/certs", "/certs-team"}, want: []string{"/certs", "/certs-team"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			err := SetIdentityCertPathAllowedDirs(tc.dirs)
			if tc.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(identityCertPathAllowedDirs()).To(Equal(tc.want))
		})
	}
}

func TestReadIdentityCertFile(t *testing.T) {
	base := t.TempDir()
	allowed := filepath.Join(base, "certs")
	outside := filepath.Join(base, "outside")
	sibling := filepath.Join(base, "certs-evil")

	const certContent = "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----\n"
	const secretContent = "manager-only-secret"

	writeTestFile(t, filepath.Join(allowed, "tls.pem"), certContent)
	writeTestFile(t, filepath.Join(outside, "token"), secretContent)
	writeTestFile(t, filepath.Join(sibling, "token"), secretContent)
	writeTestFile(t, filepath.Join(allowed, "big.pem"), strings.Repeat("a", maxIdentityCertFileSize+1))
	if err := os.MkdirAll(filepath.Join(allowed, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Symlinks that escape the allowed directory: relative, absolute, and
	// relative through a nested directory.
	if err := os.Symlink(filepath.Join("..", "outside", "token"), filepath.Join(allowed, "escape.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "token"), filepath.Join(allowed, "abs-escape.pem")); err != nil {
		t.Fatal(err)
	}
	// An absolute symlink to a certificate inside the allowed dir: os.Root
	// refuses absolute symlinks, so it is denied too.
	if err := os.Symlink(filepath.Join(allowed, "tls.pem"), filepath.Join(allowed, "abs-inside.pem")); err != nil {
		t.Fatal(err)
	}
	// A relative symlink that leaves the allowed dir and comes back into it.
	if err := os.Symlink(filepath.Join("..", "certs", "tls.pem"), filepath.Join(allowed, "out-and-back.pem")); err != nil {
		t.Fatal(err)
	}
	// Kubernetes Secret volumes use symlinks that stay inside the mount.
	writeTestFile(t, filepath.Join(allowed, "..2026_01_01", "mounted.pem"), certContent)
	if err := os.Symlink("..2026_01_01", filepath.Join(allowed, "..data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..data", "mounted.pem"), filepath.Join(allowed, "mounted.pem")); err != nil {
		t.Fatal(err)
	}
	// A directory symlink: "linkdir/../tls.pem" names nested/tls.pem to the
	// kernel, but tls.pem once cleaned lexically.
	writeTestFile(t, filepath.Join(allowed, "nested", "inner", "keep"), "")
	writeTestFile(t, filepath.Join(allowed, "nested", "tls.pem"), "other certificate")
	if err := os.Symlink(filepath.Join("nested", "inner"), filepath.Join(allowed, "linkdir")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlinks pointing outside the allowed directory.
	if err := os.Symlink(filepath.Join("..", "outside", "missing"), filepath.Join(allowed, "dangling.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "missing"), filepath.Join(allowed, "abs-dangling.pem")); err != nil {
		t.Fatal(err)
	}
	// A relative symlink with ".." that stays inside the allowed dir.
	if err := os.Symlink(filepath.Join("..", "tls.pem"), filepath.Join(allowed, "nested", "up.pem")); err != nil {
		t.Fatal(err)
	}
	// A dangling symlink to a missing file inside the allowed dir.
	if err := os.Symlink("not-there.pem", filepath.Join(allowed, "dangling-inside.pem")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name         string
		dirs         []string
		path         string
		want         string
		wantNotAllow bool
		// wantEscape: the path is lexically allowed, but a symlink on the way
		// is absolute or leaves the allowed dir, so only the read is denied
		// with this message.
		wantEscape    string
		wantErrSubstr string
	}{
		{
			name:         "disabled by default",
			path:         filepath.Join(allowed, "tls.pem"),
			wantNotAllow: true,
		},
		{
			name: "file inside an allowed dir",
			dirs: []string{allowed},
			path: filepath.Join(allowed, "tls.pem"),
			want: certContent,
		},
		{
			name: "file inside the second allowed dir",
			dirs: []string{outside + "-unused", allowed},
			path: filepath.Join(allowed, "tls.pem"),
			want: certContent,
		},
		{
			name: "Kubernetes Secret volume symlinks inside the allowed dir",
			dirs: []string{allowed},
			path: filepath.Join(allowed, "mounted.pem"),
			want: certContent,
		},
		{
			name:         "file outside the allowed dir",
			dirs:         []string{allowed},
			path:         filepath.Join(outside, "token"),
			wantNotAllow: true,
		},
		{
			name:         "sibling dir sharing a name prefix",
			dirs:         []string{allowed},
			path:         filepath.Join(sibling, "token"),
			wantNotAllow: true,
		},
		{
			name:         "dot-dot traversal out of the allowed dir",
			dirs:         []string{allowed},
			path:         allowed + "/../outside/token",
			wantNotAllow: true,
		},
		{
			name:         "relative path",
			dirs:         []string{allowed},
			path:         "certs/tls.pem",
			wantNotAllow: true,
		},
		{
			name:         "the allowed dir itself",
			dirs:         []string{allowed},
			path:         allowed,
			wantNotAllow: true,
		},
		{
			name:       "relative symlink escaping the allowed dir",
			dirs:       []string{allowed},
			path:       filepath.Join(allowed, "escape.pem"),
			wantEscape: "resolves to a file outside",
		},
		{
			name:       "absolute symlink escaping the allowed dir",
			dirs:       []string{allowed},
			path:       filepath.Join(allowed, "abs-escape.pem"),
			wantEscape: "symlinks under the allowed directory must be relative",
		},
		{
			name:       "absolute symlink to a file inside the allowed dir",
			dirs:       []string{allowed},
			path:       filepath.Join(allowed, "abs-inside.pem"),
			wantEscape: "symlinks under the allowed directory must be relative",
		},
		{
			name:       "relative symlink leaving and re-entering the allowed dir",
			dirs:       []string{allowed},
			path:       filepath.Join(allowed, "out-and-back.pem"),
			wantEscape: "resolves to a file outside",
		},
		{
			name:       "dangling relative symlink pointing outside the allowed dir",
			dirs:       []string{allowed},
			path:       filepath.Join(allowed, "dangling.pem"),
			wantEscape: "resolves to a file outside",
		},
		{
			name:       "dangling absolute symlink pointing outside the allowed dir",
			dirs:       []string{allowed},
			path:       filepath.Join(allowed, "abs-dangling.pem"),
			wantEscape: "symlinks under the allowed directory must be relative",
		},
		{
			name: "relative symlink with dot-dot staying inside the allowed dir",
			dirs: []string{allowed},
			path: filepath.Join(allowed, "nested", "up.pem"),
			want: certContent,
		},
		{
			name:         "dot-dot after a directory symlink, both targets inside",
			dirs:         []string{allowed},
			path:         allowed + "/linkdir/../tls.pem",
			wantNotAllow: true,
		},
		{
			name:         "dot-dot staying inside the allowed dir",
			dirs:         []string{allowed},
			path:         allowed + "/subdir/../tls.pem",
			wantNotAllow: true,
		},
		{
			name: "dot and repeated separators are cleaned",
			dirs: []string{allowed},
			path: allowed + "/./nested//tls.pem",
			want: "other certificate",
		},
		{
			name:          "dangling symlink to a missing file inside the allowed dir is a read failure",
			dirs:          []string{allowed},
			path:          filepath.Join(allowed, "dangling-inside.pem"),
			wantErrSubstr: "failed to read certificate file",
		},
		{
			name:          "directory inside the allowed dir",
			dirs:          []string{allowed},
			path:          filepath.Join(allowed, "subdir"),
			wantErrSubstr: "not a regular file",
		},
		{
			name:          "file too large",
			dirs:          []string{allowed},
			path:          filepath.Join(allowed, "big.pem"),
			wantErrSubstr: "larger than",
		},
		{
			name:          "missing file",
			dirs:          []string{allowed},
			path:          filepath.Join(allowed, "missing.pem"),
			wantErrSubstr: "failed to read certificate file",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			setTestIdentityCertDirs(t, tc.dirs...)

			got, err := ReadIdentityCertFile(tc.path)
			validateErr := ValidateIdentityCertPath(tc.path)
			switch {
			case tc.wantNotAllow:
				g.Expect(errors.Is(err, ErrCertPathNotAllowed)).To(BeTrue(), "got %v", err)
				g.Expect(errors.Is(validateErr, ErrCertPathNotAllowed)).To(BeTrue(), "got %v", validateErr)
				g.Expect(got).To(BeNil())
			case tc.wantEscape != "":
				g.Expect(errors.Is(err, ErrCertPathNotAllowed)).To(BeTrue(), "got %v", err)
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantEscape)))
				g.Expect(validateErr).NotTo(HaveOccurred())
				g.Expect(got).To(BeNil())
			case tc.wantErrSubstr != "":
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErrSubstr)))
				g.Expect(errors.Is(err, ErrCertPathNotAllowed)).To(BeFalse())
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
