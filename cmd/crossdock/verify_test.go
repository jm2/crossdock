// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 John-Michael and crossdock contributors

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jm2/crossdock/internal/publish"
	"github.com/jm2/crossdock/internal/sign"
)

// TestVerifyMunkiMetadata does what a Munki client's preflight does: fetch
// SHA256SUMS, its signature, and the catalogs, manifests and icons into a
// staging directory, then check them all with crossdock verify.
func TestVerifyMunkiMetadata(t *testing.T) {
	work := t.TempDir()
	in := filepath.Join(work, "in")
	os.MkdirAll(in, 0o755)
	writeDMG(t, in, "Game", "1.2")
	os.WriteFile(filepath.Join(in, "Game-1.2.dmg.png"), []byte("\x89PNG\r\n\x1a\nicon"), 0o644)
	key := filepath.Join(work, "signing.asc")
	if err := cmdKeygen([]string{"-uid", "crossdock verify <test@example.invalid>", "-out", key}); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(work, "crossdock.yaml")
	os.WriteFile(cfgPath, []byte("output: out\nsigning:\n  key_file: signing.asc\nrepos:\n  - {name: mac, format: munki, source: in, site_default: true}\n"), 0o644)
	if err := cmdPublish([]string{"-q", "-c", cfgPath}); err != nil {
		t.Fatal(err)
	}
	cur := publish.CurrentDir(filepath.Join(work, "out"))
	repo := filepath.Join(cur, "munki", "mac")
	keyring := filepath.Join(cur, "crossdock.gpg")
	sums, sig := filepath.Join(repo, "SHA256SUMS"), filepath.Join(repo, "SHA256SUMS.asc")

	stage := filepath.Join(work, "stage")
	for _, f := range []string{"catalogs/all", "catalogs/production", "manifests/mac", "manifests/site_default",
		"icons/Game.png", "icons/_icon_hashes.plist"} {
		b, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(f)))
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Dir(filepath.Join(stage, f)), 0o755)
		os.WriteFile(filepath.Join(stage, filepath.FromSlash(f)), b, 0o644)
	}
	if err := cmdVerify([]string{"-q", "-keyring", keyring, sig, sums}); err != nil {
		t.Fatalf("signature alone: %v", err)
	}
	// -fingerprint takes the fingerprint as people copy it: spaced, any case.
	fpr, err := sign.Verify(must(os.ReadFile(keyring)), must(os.ReadFile(sig)), must(os.ReadFile(sums)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdVerify([]string{"-q", "-keyring", keyring, "-fingerprint", strings.ToLower(fpr[:20]) + " " + fpr[20:], sig, sums}); err != nil {
		t.Errorf("pinned fingerprint: %v", err)
	}
	if err := cmdVerify([]string{"-q", "-keyring", keyring, "-dir", stage, sig, sums}); err != nil {
		t.Fatalf("staged metadata: %v", err)
	}

	fail := func(why string, args ...string) {
		t.Helper()
		if err := cmdVerify(append([]string{"-q", "-keyring", keyring}, args...)); err == nil {
			t.Errorf("%s: verify passed", why)
		} else {
			t.Logf("%s: %v", why, err)
		}
	}
	fail("wrong fingerprint", "-fingerprint", strings.Repeat("AB", 20), sig, sums)
	fail("signature over another file", sig, filepath.Join(repo, "catalogs", "all"))
	fail("empty directory", "-dir", t.TempDir(), sig, sums)

	cat := filepath.Join(stage, "catalogs", "all")
	orig := must(os.ReadFile(cat))
	os.WriteFile(cat, append(orig, '\n'), 0o644)
	fail("changed catalog", "-dir", stage, sig, sums)
	os.WriteFile(cat, orig, 0o644)

	extra := filepath.Join(stage, "manifests", "extra")
	os.WriteFile(extra, orig, 0o644)
	fail("unlisted manifest", "-dir", stage, sig, sums)
	os.Remove(extra)

	link := filepath.Join(stage, "manifests", "link")
	if err := os.Symlink(cat, link); err == nil {
		fail("symlink", "-dir", stage, sig, sums)
		os.Remove(link)
	}

	tampered := filepath.Join(work, "SHA256SUMS")
	os.WriteFile(tampered, append(must(os.ReadFile(sums)), []byte(strings.Repeat("0", 64)+"  manifests/extra\n")...), 0o644)
	fail("tampered SHA256SUMS", "-dir", stage, sig, tampered)

	if err := cmdVerify([]string{"-q", "-keyring", keyring, "-dir", stage, sig, sums}); err != nil {
		t.Errorf("after restoring: %v", err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
