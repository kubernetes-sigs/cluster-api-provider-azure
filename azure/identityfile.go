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
	"sync"
	"sync/atomic"

	"github.com/pkg/errors"
)

// maxIdentityFileSize caps how much of an AzureClusterIdentity file is read.
// Certificates and managed identity credential files are a few KiB.
const maxIdentityFileSize = 1 << 20

// maxIdentityFileSymlinks bounds how many symlinks checkResolvesInside follows.
const maxIdentityFileSymlinks = 40

// identityFileAllowlist confines an AzureClusterIdentity field that names a
// file on the manager filesystem to the directories an operator allowed with a
// manager flag. Whoever can write an AzureClusterIdentity controls the field,
// so it must never make the manager read a file the operator did not put
// there for that purpose.
type identityFileAllowlist struct {
	// flag is the manager flag that sets the allowed directories.
	flag string
	// kind names the file in error messages, for example "certificate".
	kind string
	// disabled explains what to do while no directory is allowed.
	disabled string
	// errNotAllowed is wrapped by every error that means the path is not allowed.
	errNotAllowed error
	// dirs holds the allowed directories. Empty, the default, disables the field.
	dirs atomic.Pointer[[]string]
}

// identityFileAllowlistsMu serializes setAllowedDirs across allowlists so the
// check that their directories are disjoint cannot race with another update.
var identityFileAllowlistsMu sync.Mutex

// setAllowedDirs sets the allowed directories. Each must be an absolute path
// other than the filesystem root, without "..", and none may be inside another,
// or overlap a directory allowed for one of the others. Passing no directories
// disables the field.
func (a *identityFileAllowlist) setAllowedDirs(dirs []string, others ...*identityFileAllowlist) error {
	cleaned := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if !filepath.IsAbs(d) {
			return errors.Errorf("--%s: %q must be an absolute path", a.flag, d)
		}
		// As for the file path, cleaning ".." away could name a different
		// directory than the one the operator meant if it follows a directory
		// symlink.
		if slices.Contains(splitPathElements(d), "..") {
			return errors.Errorf("--%s: %q must not contain \"..\"", a.flag, d)
		}
		d = filepath.Clean(d)
		if d == filepath.VolumeName(d)+string(filepath.Separator) {
			return errors.Errorf("--%s: %q must not be the filesystem root", a.flag, d)
		}
		if slices.Contains(cleaned, d) {
			continue
		}
		// A path is checked against the one allowed directory that contains
		// it. With nested directories, which one that is would depend on the
		// order of the flag, and so would whether a symlink is denied.
		for _, other := range cleaned {
			if isPathInside(other, d) || isPathInside(d, other) {
				return errors.Errorf("--%s: %q and %q must not be nested; list only the outer directory", a.flag, other, d)
			}
		}
		cleaned = append(cleaned, d)
	}

	identityFileAllowlistsMu.Lock()
	defer identityFileAllowlistsMu.Unlock()
	// Each field gets its own directories. Otherwise one field could read the
	// files meant for another; for example spec.certPath is copied into a
	// tenant-readable ASO Secret, so it must never reach a managed identity
	// credentials file.
	for _, o := range others {
		for _, od := range o.allowedDirs() {
			for _, d := range cleaned {
				if d == od || isPathInside(d, od) || isPathInside(od, d) {
					return errors.Errorf("--%s: %q overlaps %q from --%s; each flag needs its own directories", a.flag, d, od, o.flag)
				}
			}
		}
	}
	a.dirs.Store(&cleaned)
	return nil
}

func (a *identityFileAllowlist) allowedDirs() []string {
	if dirs := a.dirs.Load(); dirs != nil {
		return *dirs
	}
	return nil
}

// isPathInside reports whether path is lexically below dir. Both must be clean
// absolute paths.
func isPathInside(dir, path string) bool {
	r, err := filepath.Rel(dir, path)
	return err == nil && r != "." && filepath.IsLocal(r)
}

// validate reports whether path is lexically inside one of the allowed
// directories. It does not touch the filesystem, so it is safe to call from
// admission webhooks without revealing whether a file exists.
func (a *identityFileAllowlist) validate(path string) error {
	_, _, err := a.resolve(path)
	return err
}

// resolve returns the allowed directory containing path and path relative to
// it.
func (a *identityFileAllowlist) resolve(path string) (dir, rel string, err error) {
	dirs := a.allowedDirs()
	if len(dirs) == 0 {
		return "", "", errors.Wrapf(a.errNotAllowed, "%s, or ask the operator to set --%s", a.disabled, a.flag)
	}
	if !filepath.IsAbs(path) {
		return "", "", errors.Wrapf(a.errNotAllowed, "%q must be an absolute path", path)
	}
	// Cleaning ".." away lexically would change which file a path names when
	// ".." follows a directory symlink, so such paths are rejected instead.
	// Without "..", cleaning only drops "." and repeated separators.
	if slices.Contains(splitPathElements(path), "..") {
		return "", "", errors.Wrapf(a.errNotAllowed, "%q must not contain \"..\"", path)
	}
	clean := filepath.Clean(path)
	// setAllowedDirs rejects nested directories, so at most one contains path.
	for _, d := range dirs {
		if !isPathInside(d, clean) {
			continue
		}
		r, _ := filepath.Rel(d, clean)
		return d, r, nil
	}
	return "", "", errors.Wrapf(a.errNotAllowed, "%q is not inside a directory allowed by --%s", path, a.flag)
}

// check runs the checks read runs before opening the file, without reading
// it: path must be inside an allowed directory, and every symlink on the way
// must be relative and stay inside it. It returns the allowed directory and
// path relative to it. A missing file is not an error here.
func (a *identityFileAllowlist) check(path string) (dir, rel string, err error) {
	dir, rel, err = a.resolve(path)
	if err != nil {
		return "", "", err
	}
	if err := a.checkResolvesInside(path, dir, rel); err != nil {
		return "", "", err
	}
	return dir, rel, nil
}

// read reads the file at path. The path must be inside an allowed directory,
// and every symlink on the way must be relative and stay inside it. Either
// violation wraps errNotAllowed; any other error is a read failure. The file
// is then opened through an os.Root for that directory, so a symlink swapped
// in after the check cannot escape either, and it must be a regular file no
// larger than 1 MiB.
func (a *identityFileAllowlist) read(path string) ([]byte, error) {
	dir, rel, err := a.check(path)
	if err != nil {
		return nil, err
	}
	readErr := fmt.Sprintf("failed to read %s file", a.kind)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to open %s directory", a.kind)
	}
	defer func() { _ = root.Close() }()

	// Stat before opening so a FIFO or device cannot block or stream forever.
	if fi, err := root.Stat(rel); err != nil {
		return nil, errors.Wrap(err, readErr)
	} else if !fi.Mode().IsRegular() {
		return nil, errors.Errorf("%s file %q is not a regular file", a.kind, path)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, errors.Wrap(err, readErr)
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil {
		return nil, errors.Wrap(err, readErr)
	} else if !fi.Mode().IsRegular() {
		return nil, errors.Errorf("%s file %q is not a regular file", a.kind, path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIdentityFileSize+1))
	if err != nil {
		return nil, errors.Wrap(err, readErr)
	}
	if len(data) > maxIdentityFileSize {
		return nil, errors.Errorf("%s file %q is larger than %d bytes", a.kind, path, maxIdentityFileSize)
	}
	return data, nil
}

// checkResolvesInside follows rel under dir one component at a time, the way
// os.Root does, and wraps errNotAllowed if a symlink is absolute or leads
// outside dir. It checks each symlink's target as written, so a link that
// leaves dir is denied even when its target does not exist. That lets callers
// tell a containment violation apart from a missing or unreadable file inside
// dir, which returns nil here or a plain error.
func (a *identityFileAllowlist) checkResolvesInside(path, dir, rel string) error {
	denied := func(reason string) error {
		return errors.Wrapf(a.errNotAllowed, "%q %s", path, reason)
	}
	readErr := fmt.Sprintf("failed to read %s file", a.kind)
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
				return denied(fmt.Sprintf("resolves to a file outside the directory allowed by --%s", a.flag))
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
			return errors.Wrap(err, readErr)
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			resolved = append(resolved, elem)
			continue
		}
		links++
		if links > maxIdentityFileSymlinks {
			return errors.Errorf("%s %q: too many levels of symbolic links", readErr, path)
		}
		target, err := os.Readlink(p)
		if err != nil {
			return errors.Wrap(err, readErr)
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
