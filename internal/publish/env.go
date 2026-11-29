// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 John-Michael and crossdock contributors

package publish

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jm2/crossdock/internal/sign"
)

// Env is what a format backend gets to build one repo.
type Env struct {
	Release *Release
	// Signer is nil for unsigned publishes.
	Signer sign.Signer
	// Now is the publish timestamp (honours SOURCE_DATE_EPOCH).
	Now  time.Time
	Logf func(format string, args ...any)
	// Packages collects every package file the backends put in Release,
	// in the order they reported them (see Record). The browseable pages
	// and SHA256SUMS are built from it once every repo is published.
	Packages []PackageFile
	// Metadata collects the index files a repo's clients fetch that nothing
	// else signs (Munki's catalogs, manifests and icons), so its signed
	// SHA256SUMS can list them too (see RecordMetadata).
	Metadata []MetadataFile
}

// MetadataFile is an index file that its repo's SHA256SUMS lists by its
// path in the repo, after the packages.
type MetadataFile struct {
	// Repo is the repo's directory in the release, "<format>/<name>".
	Repo string
	// Path is the file's slash-separated path in the release, under Repo.
	Path   string
	SHA256 string
}

// PackageFile describes one package file in a release.
type PackageFile struct {
	// Repo is the repo's directory in the release, "<format>/<name>".
	Repo string
	// Path is the file's slash-separated path in the release, under Repo.
	Path                         string
	Name, Version, Arch, Summary string
	Size                         int64
	SHA256                       string
}

// Record notes a package file a backend just added to the release. Call
// it once per path, next to AddFile or AddVerified.
func (e *Env) Record(f PackageFile) { e.Packages = append(e.Packages, f) }

// RecordMetadata notes an index file a backend just wrote, for its repo's
// SHA256SUMS. Call it once per path.
func (e *Env) RecordMetadata(f MetadataFile) { e.Metadata = append(e.Metadata, f) }

// FindFiles returns files under dir (recursively) whose names end with any
// of the given suffixes, sorted. A matching symlink is an error.
func FindFiles(dir string, suffixes ...string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		for _, s := range suffixes {
			if !strings.HasSuffix(d.Name(), s) {
				continue
			}
			// A symlink could point an upload at any file the publisher can
			// read, and that file would end up in the world-readable store.
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symlink: packages must be regular files (copy or hardlink it)", p)
			}
			if d.Type().IsRegular() {
				out = append(out, p)
			}
			break
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// Gzip compresses deterministically (no name or mtime in the header).
func Gzip(data []byte) []byte {
	var b bytes.Buffer
	w, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	w.Write(data)
	w.Close()
	return b.Bytes()
}
