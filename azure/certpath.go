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
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/pkg/errors"
)

// IdentityCertPathAllowedDirsFlag is the manager flag that configures the
// directories AzureClusterIdentity spec.certPath may point into.
const IdentityCertPathAllowedDirsFlag = "identity-cert-path-allowed-dirs"

// maxIdentityCertFileSize caps how much of a certificate file is read.
// PEM or PKCS#12 bundles for a service principal are a few KiB.
const maxIdentityCertFileSize = 1 << 20

// ErrCertPathNotAllowed is returned when an AzureClusterIdentity spec.certPath
// is not inside a directory allowed by the manager. Callers must not read the
// path or copy anything from it.
var ErrCertPathNotAllowed = errors.New("AzureClusterIdentity spec.certPath is not allowed")

// identityCertDirs holds the operator-configured directories that
// spec.certPath may point into. Empty (the default) disables certPath.
var identityCertDirs atomic.Pointer[[]string]

// SetIdentityCertPathAllowedDirs configures the directories that an
// AzureClusterIdentity spec.certPath may point into. Each directory must be an
// absolute path other than the filesystem root, without "..", and no directory
// may be inside another. Passing no directories disables spec.certPath, which
// is the default.
//
// spec.certPath is controlled by whoever can write an AzureClusterIdentity, so
// it must never make the manager read a file the operator did not put there.
func SetIdentityCertPathAllowedDirs(dirs []string) error {
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if !filepath.IsAbs(d) {
			return errors.Errorf("--%s: %q must be an absolute path", IdentityCertPathAllowedDirsFlag, d)
		}
		// As for certPath, cleaning ".." away could name a different directory
		// than the one the operator meant if it follows a directory symlink.
		if slices.Contains(splitPathElements(d), "..") {
			return errors.Errorf("--%s: %q must not contain \"..\"", IdentityCertPathAllowedDirsFlag, d)
		}
		d = filepath.Clean(d)
		if d == filepath.VolumeName(d)+string(filepath.Separator) {
			return errors.Errorf("--%s: %q must not be the filesystem root", IdentityCertPathAllowedDirsFlag, d)
		}
		if slices.Contains(cleaned, d) {
			continue
		}
		// A certPath is checked against the one allowed directory that contains
		// it. With nested directories, which one that is would depend on the
		// order of the flag, and so would whether a symlink is denied.
		for _, other := range cleaned {
			if isIdentityCertPathInside(other, d) || isIdentityCertPathInside(d, other) {
				return errors.Errorf("--%s: %q and %q must not be nested; list only the outer directory", IdentityCertPathAllowedDirsFlag, other, d)
			}
		}
		cleaned = append(cleaned, d)
	}
	identityCertDirs.Store(&cleaned)
	return nil
}

// isIdentityCertPathInside reports whether path is lexically below dir. Both
// must be clean absolute paths.
func isIdentityCertPathInside(dir, path string) bool {
	r, err := filepath.Rel(dir, path)
	return err == nil && r != "." && filepath.IsLocal(r)
}

func identityCertPathAllowedDirs() []string {
	if dirs := identityCertDirs.Load(); dirs != nil {
		return *dirs
	}
	return nil
}

// ValidateIdentityCertPath reports whether certPath is lexically inside one of
// the allowed directories. It does not touch the filesystem, so it is safe to
// call from admission webhooks without revealing whether a file exists.
func ValidateIdentityCertPath(certPath string) error {
	_, _, err := resolveIdentityCertPath(certPath)
	return err
}

// resolveIdentityCertPath returns the allowed directory containing certPath and
// certPath relative to it.
func resolveIdentityCertPath(certPath string) (dir, rel string, err error) {
	dirs := identityCertPathAllowedDirs()
	if len(dirs) == 0 {
		return "", "", errors.Wrapf(ErrCertPathNotAllowed, "reading certificates from the manager filesystem is disabled; reference a Secret with spec.clientSecret instead, or ask the operator to set --%s", IdentityCertPathAllowedDirsFlag)
	}
	if !filepath.IsAbs(certPath) {
		return "", "", errors.Wrapf(ErrCertPathNotAllowed, "%q must be an absolute path", certPath)
	}
	// Cleaning ".." away lexically would change which file a path names when
	// ".." follows a directory symlink, so such paths are rejected instead.
	// Without "..", cleaning only drops "." and repeated separators.
	if slices.Contains(splitPathElements(certPath), "..") {
		return "", "", errors.Wrapf(ErrCertPathNotAllowed, "%q must not contain \"..\"", certPath)
	}
	clean := filepath.Clean(certPath)
	// SetIdentityCertPathAllowedDirs rejects nested directories, so at most one
	// contains certPath.
	for _, d := range dirs {
		if !isIdentityCertPathInside(d, clean) {
			continue
		}
		r, _ := filepath.Rel(d, clean)
		return d, r, nil
	}
	return "", "", errors.Wrapf(ErrCertPathNotAllowed, "%q is not inside a directory allowed by --%s", certPath, IdentityCertPathAllowedDirsFlag)
}

// ReadIdentityCertFile reads the AzureClusterIdentity certificate at certPath.
// The path must be inside a directory allowed by
// SetIdentityCertPathAllowedDirs, and every symlink on the way must be
// relative and stay inside it. Either violation wraps ErrCertPathNotAllowed;
// any other error is a read failure. The file is then opened through an os.Root for that
// directory, so a symlink swapped in after the check cannot escape either, and
// it must be a regular file no larger than 1 MiB.
func ReadIdentityCertFile(certPath string) ([]byte, error) {
	dir, rel, err := resolveIdentityCertPath(certPath)
	if err != nil {
		return nil, err
	}
	if err := checkIdentityCertPathResolvesInside(certPath, dir, rel); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open certificate directory")
	}
	defer func() { _ = root.Close() }()

	// Stat before opening so a FIFO or device cannot block or stream forever.
	if fi, err := root.Stat(rel); err != nil {
		return nil, errors.Wrap(err, "failed to read certificate file")
	} else if !fi.Mode().IsRegular() {
		return nil, errors.Errorf("certificate file %q is not a regular file", certPath)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, errors.Wrap(err, "failed to read certificate file")
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return nil, errors.Wrap(err, "failed to read certificate file")
	} else if !fi.Mode().IsRegular() {
		return nil, errors.Errorf("certificate file %q is not a regular file", certPath)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIdentityCertFileSize+1))
	if err != nil {
		return nil, errors.Wrap(err, "failed to read certificate file")
	}
	if len(data) > maxIdentityCertFileSize {
		return nil, errors.Errorf("certificate file %q is larger than %d bytes", certPath, maxIdentityCertFileSize)
	}
	return data, nil
}

// maxIdentityCertSymlinks bounds how many symlinks checkIdentityCertPathResolvesInside follows.
const maxIdentityCertSymlinks = 40

// checkIdentityCertPathResolvesInside follows rel under dir one component at a
// time, the way os.Root does, and wraps ErrCertPathNotAllowed if a symlink is
// absolute or leads outside dir. It checks each symlink's target as written,
// so a link that leaves dir is denied even when its target does not exist.
// That lets callers tell a containment violation apart from a missing or
// unreadable file inside dir, which returns nil here or a plain error.
func checkIdentityCertPathResolvesInside(certPath, dir, rel string) error {
	denied := func(reason string) error {
		return errors.Wrapf(ErrCertPathNotAllowed, "%q %s", certPath, reason)
	}
	pending := splitPathElements(rel)
	var resolved []string // path inside dir with symlinks resolved; never contains ".."
	links := 0
	for len(pending) > 0 {
		elem := pending[0]
		pending = pending[1:]
		switch elem {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return denied(fmt.Sprintf("resolves to a file outside the directory allowed by --%s", IdentityCertPathAllowedDirsFlag))
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		p := filepath.Join(append([]string{dir}, append(resolved, elem)...)...)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			// Nothing below a missing element can be reached, so the path cannot
			// leave dir; the read reports the missing file.
			return nil
		}
		if err != nil {
			return errors.Wrap(err, "failed to read certificate file")
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			resolved = append(resolved, elem)
			continue
		}
		links++
		if links > maxIdentityCertSymlinks {
			return errors.Errorf("failed to read certificate file %q: too many levels of symbolic links", certPath)
		}
		target, err := os.Readlink(p)
		if err != nil {
			return errors.Wrap(err, "failed to read certificate file")
		}
		if filepath.IsAbs(target) {
			return denied("goes through an absolute symlink; symlinks under the allowed directory must be relative")
		}
		pending = append(splitPathElements(target), pending...)
	}
	return nil
}

func splitPathElements(p string) []string {
	return strings.Split(filepath.ToSlash(p), "/")
}
