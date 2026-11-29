// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 John-Michael and crossdock contributors

// Command crossdock publishes package artifacts as signed apt, pacman, RPM
// and GooGet repositories, and Munki repositories of macOS disk images.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jm2/crossdock/internal/archpkg"
	"github.com/jm2/crossdock/internal/config"
	"github.com/jm2/crossdock/internal/deb"
	"github.com/jm2/crossdock/internal/goo"
	"github.com/jm2/crossdock/internal/munki"
	"github.com/jm2/crossdock/internal/pages"
	"github.com/jm2/crossdock/internal/publish"
	"github.com/jm2/crossdock/internal/rpm"
	"github.com/jm2/crossdock/internal/serve"
	"github.com/jm2/crossdock/internal/sign"
	"github.com/jm2/crossdock/internal/unitconf"
)

// version is stamped at build time with
// -ldflags "-X main.version=v1.2.3"; it must stay a variable.
var version = "dev"

const usage = `usage: crossdock <command> [flags]

commands:
  publish       build all configured repos into a new release and swap it in
  serve         serve the current release over HTTP (read-only)
  nginx-config  print an nginx server block matching serve's behaviour
  systemd-config  write systemd drop-ins that match the config's paths
  inspect       print the metadata crossdock reads from package files
  keygen        create a signing key (Ed25519) for publish
  verify        check a signed SHA256SUMS, and optionally the files it lists
  version       print the version
`

func main() {
	log.SetFlags(0)
	log.SetPrefix("crossdock: ")
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "publish":
		err = cmdPublish(os.Args[2:])
	case "inspect":
		err = cmdInspect(os.Args[2:])
	case "serve":
		err = cmdServe(os.Args[2:])
	case "nginx-config":
		err = cmdNginx(os.Args[2:])
	case "systemd-config":
		err = cmdSystemd(os.Args[2:])
	case "keygen":
		err = cmdKeygen(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("crossdock", version, runtime.GOOS+"/"+runtime.GOARCH, runtime.Version())
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}

func cmdPublish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	cfgPath := fs.String("c", "crossdock.yaml", "config file")
	allowUnsigned := fs.Bool("allow-unsigned", false, "publish without signatures when no signing key is configured")
	quiet := fs.Bool("q", false, "only print errors")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	logf := log.Printf
	if *quiet {
		logf = func(string, ...any) {}
	}

	now, err := publishTime()
	if err != nil {
		return err
	}
	env := &publish.Env{Now: now, Logf: logf}
	if cfg.Signing != nil {
		s, err := sign.New(cfg.Signing)
		if err != nil {
			return err
		}
		defer s.Close()
		env.Signer = s
		logf("signing with %s", s.Fingerprint())
	} else if !*allowUnsigned {
		return errors.New("no signing key configured; add \"signing\" or pass -allow-unsigned")
	}

	if err := publish.Lock(cfg.Output, logf); err != nil {
		return err
	}
	// Uploads can land while a publish runs, and a systemd path unit doesn't
	// start the service again for them, so publish until the sources hold
	// still. Rounds after the first are quick: unchanged files are cached.
	for round := 1; ; round++ {
		before, err := sourceState(cfg)
		if err != nil {
			return err
		}
		if err := publishRelease(cfg, env, now); err != nil {
			// A file replaced or removed mid-publish (an upload swapping
			// one version for the next) fails the read; if the sources
			// changed, that's the cause, so publish them again.
			if after, serr := sourceState(cfg); serr != nil || after == before || round == maxPublishRounds {
				return err
			}
			log.Printf("warning: %v; the sources changed during the publish, publishing again", err)
		} else {
			after, err := sourceState(cfg)
			if err != nil {
				log.Printf("warning: can't check the sources for changes: %v", err)
				return nil
			}
			if after == before {
				return nil
			}
			if round == maxPublishRounds {
				log.Printf("warning: the sources changed during each of %d publishes; the next publish will pick up the rest", round)
				return nil
			}
			logf("the sources changed during the publish; publishing again")
		}
		next, err := publishTime()
		if err != nil {
			return err
		}
		// Release IDs start with the time in seconds, and pruning takes
		// their order as chronological, so each round must be a second
		// later, even within one second or with SOURCE_DATE_EPOCH.
		if last := now.Truncate(time.Second); !next.Truncate(time.Second).After(last) {
			next = last.Add(time.Second)
		}
		now = next
	}
}

// maxPublishRounds bounds how often publish starts over for sources that
// changed while it ran.
const maxPublishRounds = 5

// testHookBeforeCommit lets tests change the sources during a publish, or
// fail it.
var testHookBeforeCommit func() error

// publishRelease builds every repo into a new release and swaps it in.
func publishRelease(cfg *config.Config, env *publish.Env, now time.Time) error {
	rel, err := publish.Begin(cfg.Output, now)
	if err != nil {
		return err
	}
	// Packages describes this round's release only.
	env.Now, env.Release, env.Packages, env.Metadata = now, rel, nil, nil
	rel.Logf = log.Printf // warnings still show with -q
	if cfg.NoSymlinks {
		rel.NoSymlinks()
	}
	if err := build(cfg, env); err != nil {
		rel.Abort()
		return err
	}
	if testHookBeforeCommit != nil {
		if err := testHookBeforeCommit(); err != nil {
			rel.Abort()
			return err
		}
	}
	if err := rel.Commit(); err != nil {
		rel.Abort()
		return err
	}
	env.Logf("published release %s", rel.ID)
	removed, err := publish.Prune(cfg.Output, cfg.KeepReleases)
	for _, id := range removed {
		env.Logf("pruned release %s", id)
	}
	return err
}

// sourceState describes every package file in the configured sources, and
// the files that go with them (Arch signatures, Munki sidecars and
// manifests), by path, size and modification time, so a change shows as a
// different string.
func sourceState(cfg *config.Config) (string, error) {
	var b strings.Builder
	for _, r := range cfg.Repos {
		// A detached signature or a sidecar can arrive after its package
		// was read.
		sfx := suffixes(r.Format)
		switch r.Format {
		case config.FormatArch:
			for _, x := range archpkg.Suffixes {
				sfx = append(sfx, x+".sig")
			}
		case config.FormatMunki:
			sfx = append(sfx, munki.SidecarSuffixes...)
		}
		files, err := publish.FindFiles(r.Source, sfx...)
		if err != nil {
			return "", fmt.Errorf("%s/%s: %w", r.Format, r.Name, err)
		}
		if r.ManifestsSource != "" {
			m, err := publish.FindFiles(r.ManifestsSource, "")
			if err != nil {
				return "", fmt.Errorf("%s/%s: %w", r.Format, r.Name, err)
			}
			files = append(files, m...)
		}
		for _, f := range files {
			fi, err := os.Stat(f)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "%s\x00%d\x00%d\n", f, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String(), nil
}

// suffixes lists the package file names a format publishes.
func suffixes(f config.Format) []string {
	switch f {
	case config.FormatDeb:
		return []string{".deb"}
	case config.FormatArch:
		return archpkg.Suffixes
	case config.FormatRPM:
		return rpm.Suffixes
	case config.FormatGoo:
		return goo.Suffixes
	case config.FormatMunki:
		return munki.Suffixes
	}
	return nil
}

// checkNotEmpty refuses to empty a repo that has packages. An empty source
// is usually a storage problem, such as an unmounted disk, and publishing it
// would take the packages away from every client. A repo that has never had
// packages may stay empty, and allow_empty lets one be emptied on purpose.
func checkNotEmpty(r config.Repo, env *publish.Env) error {
	sfx := suffixes(r.Format)
	files, err := publish.FindFiles(r.Source, sfx...)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		return nil
	}
	key := string(r.Format) + "/" + r.Name
	prev, err := env.Release.PreviousPackages(key, sfx...)
	if err != nil {
		return err
	}
	if prev > 0 && !r.AllowEmpty {
		return fmt.Errorf("%s is empty but the published repo has packages; is the disk mounted? (set allow_empty: true on this repo to empty it)", r.Source)
	}
	if prev > 0 {
		env.Logf("warning: %s: emptying the repo (allow_empty)", key)
	}
	return nil
}

func build(cfg *config.Config, env *publish.Env) error {
	if env.Signer != nil {
		for _, armor := range []bool{true, false} {
			key, err := env.Signer.PublicKey(armor)
			if err != nil {
				return err
			}
			name := "crossdock.gpg"
			if armor {
				name = "crossdock.asc"
			}
			if _, err := env.Release.WriteFile(name, key); err != nil {
				return err
			}
		}
	}
	// Check every repo first: the publish after this can take hours.
	for _, r := range cfg.Repos {
		if err := checkNotEmpty(r, env); err != nil {
			return fmt.Errorf("%s/%s: %w", r.Format, r.Name, err)
		}
	}
	for _, r := range cfg.Repos {
		// Again, as earlier repos can take hours and disks can go away.
		if err := checkNotEmpty(r, env); err != nil {
			return fmt.Errorf("%s/%s: %w", r.Format, r.Name, err)
		}
		var err error
		switch r.Format {
		case config.FormatDeb:
			err = deb.Publish(r, env)
		case config.FormatArch:
			err = archpkg.Publish(r, env)
		case config.FormatRPM:
			err = rpm.Publish(r, env)
		case config.FormatGoo:
			err = goo.Publish(r, env)
		case config.FormatMunki:
			err = munki.Publish(r, env)
		default:
			err = fmt.Errorf("unknown format %q", r.Format)
		}
		if err != nil {
			return fmt.Errorf("%s/%s: %w", r.Format, r.Name, err)
		}
	}
	// Last, so they describe every repo as published.
	return pages.Write(cfg, env, "crossdock "+version)
}

// publishTime honours SOURCE_DATE_EPOCH for reproducible output.
func publishTime() (time.Time, error) {
	if s := os.Getenv("SOURCE_DATE_EPOCH"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("SOURCE_DATE_EPOCH: %w", err)
		}
		return time.Unix(n, 0).UTC(), nil
	}
	return time.Now().UTC(), nil
}

func cmdInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	files := fs.Bool("files", false, "include the file list (pacman and RPM packages)")
	fs.Parse(args)
	if fs.NArg() == 0 {
		return errors.New("inspect: no package files given")
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	for _, p := range fs.Args() {
		var out any
		switch {
		case strings.HasSuffix(p, ".deb"):
			pkg, err := deb.ReadPackage(p)
			if err != nil {
				return err
			}
			ctrl := map[string]string{}
			for _, f := range pkg.Control {
				ctrl[f.Name] = f.Value
			}
			out = map[string]any{"format": "deb", "path": p, "name": pkg.Name,
				"version": pkg.Version, "arch": pkg.Arch, "source": pkg.Source, "control": ctrl}
		case isArch(p):
			pkg, err := archpkg.ReadPackage(p)
			if err != nil {
				return err
			}
			m := map[string]any{"format": "arch", "path": p, "name": pkg.Name(),
				"version": pkg.Version(), "arch": pkg.Arch(), "pkginfo": pkg.Info}
			if *files {
				m["files"] = pkg.Files
			}
			out = m
		case strings.HasSuffix(p, ".rpm"):
			pkg, err := rpm.ReadPackage(p)
			if err != nil {
				return err
			}
			m := map[string]any{"format": "rpm", "path": p, "name": pkg.Name, "nevra": pkg.NEVRA(),
				"epoch": pkg.Epoch, "version": pkg.Version, "release": pkg.Release, "arch": pkg.Arch,
				"summary": pkg.Summary, "license": pkg.License, "url": pkg.URL, "sourcerpm": pkg.SourceRPM,
				"provides": pkg.Provides, "requires": pkg.Requires}
			if *files {
				m["files"] = pkg.Files
			}
			out = m
		case strings.HasSuffix(p, ".goo"):
			pkg, err := goo.ReadPackage(p)
			if err != nil {
				return err
			}
			out = map[string]any{"format": "goo", "path": p, "name": pkg.Name, "version": pkg.Version,
				"arch": pkg.Arch, "pkgspec": pkg.Spec}
		case strings.HasSuffix(p, ".dmg"):
			m, err := inspectDMG(p)
			if err != nil {
				return err
			}
			out = m
		default:
			return fmt.Errorf("%s: unrecognized package type", p)
		}
		if err := enc.Encode(out); err != nil {
			return err
		}
	}
	return nil
}

// inspectDMG describes a disk image and its pkginfo sidecar, if any. The
// pkginfo shows the keys publish sets from the file, except
// installer_item_hash, which takes a full read, and the repo's catalog.
func inspectDMG(p string) (map[string]any, error) {
	t, err := munki.ReadTrailer(p)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	m := map[string]any{"format": "munki", "path": p, "size": fi.Size(), "udif": t}
	data, err := os.ReadFile(p + munki.PkginfoSuffix)
	if errors.Is(err, os.ErrNotExist) {
		m["pkginfo"] = nil
		m["warnings"] = []string{"no " + munki.PkginfoSuffix + " sidecar: published for download only"}
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	pi, err := munki.ParsePkginfo(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p+munki.PkginfoSuffix, err)
	}
	icon := ""
	if _, err := os.Stat(p + munki.IconSuffix); err == nil {
		icon = pi.Name + munki.IconSuffix
	}
	info := pi.Published(pi.Name+"/"+filepath.Base(p), "", fi.Size(), icon, "")
	delete(info, "installer_item_hash")
	m["name"], m["version"], m["pkginfo"], m["warnings"] = pi.Name, pi.Version, info, pi.Warnings
	return m, nil
}

func isArch(p string) bool {
	for _, s := range archpkg.Suffixes {
		if strings.HasSuffix(p, s) {
			return true
		}
	}
	return false
}

// serveSettings resolves the output directory and serve settings from
// -root or the config file.
func serveSettings(root, cfgPath string) (string, config.Serve, error) {
	if root != "" {
		return root, config.Serve{Listen: config.DefaultListen}, nil
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return "", config.Serve{}, fmt.Errorf("%w (or pass -root)", err)
	}
	return cfg.Output, cfg.Serve, nil
}

// indexSetting decides whether directory listings are on: an explicit
// -index flag wins, then the config's serve.index, which is on by default.
func indexSetting(fs *flag.FlagSet, flagValue bool, sc config.Serve) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == "index" })
	if set {
		return flagValue
	}
	return sc.IndexEnabled()
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("c", "crossdock.yaml", "config file (for its output directory)")
	root := fs.String("root", "", "output directory to serve (overrides -c)")
	listen := fs.String("listen", "", "listen address (default: config serve.listen, else "+config.DefaultListen+")")
	index := fs.Bool("index", true, "HTML directory listings; -index=false turns them off (default: config serve.index, else on)")
	quiet := fs.Bool("q", false, "disable the access log")
	fs.Parse(args)

	out, sc, err := serveSettings(*root, *cfgPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		sc.Listen = *listen
	}
	if _, err := os.Stat(out); err != nil {
		return fmt.Errorf("output directory: %w", err)
	}
	var h http.Handler = &serve.Handler{Output: out, Index: indexSetting(fs, *index, sc)}
	if !*quiet {
		h = serve.AccessLog(h, log.New(os.Stdout, "", log.LstdFlags|log.LUTC))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve.Run(ctx, sc.Listen, h, func(a net.Addr) {
		log.Printf("serving %s on http://%s", out, a)
	})
}

func cmdNginx(args []string) error {
	fs := flag.NewFlagSet("nginx-config", flag.ExitOnError)
	cfgPath := fs.String("c", "crossdock.yaml", "config file (for its output directory)")
	root := fs.String("root", "", "output directory (overrides -c)")
	listen := fs.String("listen", "80", "nginx listen directive value")
	name := fs.String("server-name", "_", "nginx server_name")
	index := fs.Bool("index", true, "autoindex; -index=false turns it off (default: config serve.index, else on)")
	fs.Parse(args)

	out, sc, err := serveSettings(*root, *cfgPath)
	if err != nil {
		return err
	}
	return serve.WriteNginx(os.Stdout, serve.NginxOptions{Output: out, Listen: *listen, ServerName: *name,
		Index: indexSetting(fs, *index, sc)})
}

func cmdSystemd(args []string) error {
	fs := flag.NewFlagSet("systemd-config", flag.ExitOnError)
	cfgPath := fs.String("c", "/etc/crossdock/crossdock.yaml", "config file")
	root := fs.String("root", "", "write the files under this directory, e.g. / (default: print them)")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	files, err := unitconf.Generate(cfg)
	if err != nil {
		return err
	}
	if *root == "" {
		for _, f := range files {
			fmt.Printf("### %s\n%s\n", f.Path, f.Content)
		}
		return nil
	}
	return unitconf.Write(*root, files)
}

func cmdKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	uid := fs.String("uid", "", `key user ID, e.g. "jm2 packages <packages@example.lan>" (required)`)
	out := fs.String("out", "signing.asc", "where to write the armored secret key (mode 0600)")
	pub := fs.String("pub", "", "also write the armored public key here")
	passFile := fs.String("passphrase-file", "", "protect the key with the passphrase in this file (default: unprotected)")
	force := fs.Bool("force", false, "overwrite existing files")
	fs.Parse(args)
	if *uid == "" {
		return errors.New("keygen: -uid is required")
	}
	var pass string
	if *passFile != "" {
		b, err := os.ReadFile(*passFile)
		if err != nil {
			return err
		}
		pass = strings.TrimRight(string(b), "\r\n")
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if *force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	// Refuse to clobber before spending time generating.
	for _, p := range []string{*out, *pub} {
		if p == "" || *force {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return fmt.Errorf("keygen: %s exists (use -force to overwrite)", p)
		}
	}
	k, err := sign.Generate(*uid, pass)
	if err != nil {
		return err
	}
	write := func(p string, data []byte, mode os.FileMode) error {
		f, err := os.OpenFile(p, flags, mode)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	if err := write(*out, k.Secret, 0o600); err != nil {
		return err
	}
	if *pub != "" {
		if err := write(*pub, k.Public, 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("fingerprint %s\nsecret key  %s\n", k.Fingerprint, *out)
	if *pub != "" {
		fmt.Printf("public key  %s\n", *pub)
	}
	return nil
}

const verifyUsage = `usage: crossdock verify -keyring FILE [-fingerprint FPR] [-dir DIR] [-q] SIGNATURE FILE

Checks SIGNATURE, a detached signature such as SHA256SUMS.asc, over FILE
against the public key in -keyring (crossdock.asc or crossdock.gpg).

With -dir, FILE is a SHA256SUMS, and every file under DIR must be listed in
it by its path relative to DIR, with that SHA-256. Files it lists that
aren't there are fine. A Munki client's preflight uses this to check the
catalogs, manifests and icons it fetched before Munki reads them.

flags:
`

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	keyring := fs.String("keyring", "", "the repo's public key, crossdock.asc or crossdock.gpg (required)")
	want := fs.String("fingerprint", "", "require the signature to be by the key with this fingerprint")
	dir := fs.String("dir", "", "check every file under this directory against the signed SHA256SUMS")
	quiet := fs.Bool("q", false, "print nothing when the check passes")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), verifyUsage)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if *keyring == "" || fs.NArg() != 2 {
		fs.Usage()
		os.Exit(2)
	}
	kr, err := os.ReadFile(*keyring)
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	data, err := os.ReadFile(fs.Arg(1))
	if err != nil {
		return err
	}
	fpr, err := sign.Verify(kr, sig, data)
	if err != nil {
		return fmt.Errorf("verify: %s: %w", fs.Arg(0), err)
	}
	if *want != "" && sign.NormalizeFingerprint(*want) != fpr {
		return fmt.Errorf("verify: %s is signed by %s, not %s", fs.Arg(1), fpr, sign.NormalizeFingerprint(*want))
	}
	msg := fmt.Sprintf("%s: good signature by %s", fs.Arg(1), fpr)
	if *dir != "" {
		sums, err := pages.ParseSums(data)
		if err != nil {
			return fmt.Errorf("verify: %s: %w", fs.Arg(1), err)
		}
		n, err := checkTree(*dir, sums)
		if err != nil {
			return fmt.Errorf("verify: %w", err)
		}
		msg += fmt.Sprintf("; all %d files under %s match it", n, *dir)
	}
	if !*quiet {
		fmt.Println(msg)
	}
	return nil
}

// checkTree checks that every file under dir is in sums, by its slash-
// separated path relative to dir, with its SHA-256. Anything other than
// regular files and directories, such as a symlink, fails the check, as
// does a directory with no files.
func checkTree(dir string, sums map[string]string) (int, error) {
	n := 0
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s isn't a regular file", p)
		}
		want, ok := sums[rel]
		if !ok {
			return fmt.Errorf("%s isn't listed (as %s)", p, rel)
		}
		got, err := fileSHA256(p)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("%s: SHA-256 is %s, the signed list says %s", p, got, want)
		}
		n++
		return nil
	})
	if err == nil && n == 0 {
		err = fmt.Errorf("%s holds no files to check", dir)
	}
	return n, err
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
