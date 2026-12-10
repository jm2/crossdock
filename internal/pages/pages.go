// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 John-Michael and crossdock contributors

// Package pages writes the browseable side of a release: an index.html and
// a SHA256SUMS (signed as SHA256SUMS.asc) in every repo, plus a landing
// page at the release root with a client snippet for each repo.
//
// They're plain files, so any web server or object store can serve them.
// The snippets need the address clients use. With serve.public_url set, it
// is written into the pages. Without it, the pages carry BaseURLPlaceholder,
// which crossdock serve and the generated nginx config replace with each
// request's own address.
package pages

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jm2/crossdock/internal/config"
	"github.com/jm2/crossdock/internal/publish"
)

// placeholderText is what the snippets show for the base URL when
// public_url is unset and nothing fills it in.
const placeholderText = "http://<host>:8080"

// BaseURLPlaceholder is placeholderText as it appears in the HTML, the
// exact bytes a server replaces. Only page text can produce it: repo
// names, versions and file names can't contain "<".
const BaseURLPlaceholder = "http://&lt;host&gt;:8080"

// HTTPOnlyStart and HTTPOnlyEnd bracket snippet lines that only a
// plain-HTTP address needs (GooGet's allowunsafeurl). Pages that carry
// BaseURLPlaceholder carry them too. They're HTML comments, so the lines
// show as published, which suits the placeholder's http:// address. For an
// HTTPS request, crossdock serve and the generated nginx config replace
// them with "<!--" and "-->", which comments the lines out. Pages written
// for a public_url get the lines or not, as its scheme needs.
const (
	HTTPOnlyStart = "<!--crossdock:http-only-->"
	HTTPOnlyEnd   = "<!--/crossdock:http-only-->"
)

// Page and checksum file names, per repo and at the release root.
const (
	IndexName  = "index.html"
	SumsName   = "SHA256SUMS"
	SumsSigExt = ".asc"
)

// Write writes every repo's index.html and SHA256SUMS (and SHA256SUMS.asc
// when signing), then the landing page if serve.index is on. Call it after
// every backend has published, so env.Packages is complete. generator
// names the crossdock version for the page footers.
func Write(cfg *config.Config, env *publish.Env, generator string) error {
	base := cfg.Serve.PublicURL
	if base == "" {
		base = placeholderText
	}
	c := Common{
		Base:      base,
		Signed:    env.Signer != nil,
		Published: env.Now.UTC().Format("2006-01-02 15:04 UTC"),
		Generator: generator,
		Style:     template.CSS(Style),
		HasRoot:   cfg.Serve.IndexEnabled(),
	}
	if env.Signer != nil {
		c.Fingerprint = groupFingerprint(env.Signer.Fingerprint())
		c.RawFingerprint = env.Signer.Fingerprint()
	}
	byRepo := map[string][]publish.PackageFile{}
	for _, f := range env.Packages {
		byRepo[f.Repo] = append(byRepo[f.Repo], f)
	}
	meta := map[string][]publish.MetadataFile{}
	for _, f := range env.Metadata {
		meta[f.Repo] = append(meta[f.Repo], f)
	}
	repos := slices.Clone(cfg.Repos)
	slices.SortFunc(repos, func(a, b config.Repo) int {
		return cmp.Or(cmp.Compare(a.Format, b.Format), cmp.Compare(a.Name, b.Name))
	})

	var summaries []repoPage
	for _, r := range repos {
		p := buildRepo(r, byRepo[string(r.Format)+"/"+r.Name], c)
		sums, byPath := checksums(p.Dir, byRepo[p.Dir], meta[p.Dir])
		p.SumsByPath = byPath
		if _, err := env.Release.WriteFile(path.Join(p.Dir, SumsName), sums); err != nil {
			return err
		}
		if env.Signer != nil {
			sig, err := env.Signer.DetachSign(sums, true)
			if err != nil {
				return fmt.Errorf("%s: signing %s: %w", p.Dir, SumsName, err)
			}
			if _, err := env.Release.WriteFile(path.Join(p.Dir, SumsName+SumsSigExt), sig); err != nil {
				return err
			}
		}
		// This page stands in for the directory's listing, so link what's
		// in it.
		entries, err := os.ReadDir(filepath.Join(env.Release.Dir, filepath.FromSlash(p.Dir)))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, ".") || n == IndexName {
				continue
			}
			if e.IsDir() {
				n += "/"
			}
			p.Browse = append(p.Browse, link{Href: href(n), Text: n})
		}
		var b bytes.Buffer
		if err := repoTmpl.Execute(&b, p); err != nil {
			return fmt.Errorf("%s: %w", p.Dir, err)
		}
		if _, err := env.Release.WriteFile(path.Join(p.Dir, IndexName), b.Bytes()); err != nil {
			return err
		}
		summaries = append(summaries, p)
	}
	if !cfg.Serve.IndexEnabled() {
		return nil
	}
	var b bytes.Buffer
	if err := rootTmpl.Execute(&b, rootPage{Common: c, Repos: summaries}); err != nil {
		return err
	}
	_, err := env.Release.WriteFile(IndexName, b.Bytes())
	return err
}

// Common is what every page shows.
type Common struct {
	Base           string
	Signed         bool
	Fingerprint    string // grouped for reading
	RawFingerprint string
	Published      string
	Generator      string
	Style          template.CSS
	HasRoot        bool // the landing page exists, so link to it
}

type rootPage struct {
	Common
	Repos []repoPage
}

type repoPage struct {
	Common
	Dir      string // "<format>/<name>"
	Name     string
	Client   string        // "apt", "pacman", "dnf", "GooGet", "Munki"
	Snippet  template.HTML // escaped, with HTTPOnlyStart and HTTPOnlyEnd as markup
	Notes    []string
	Count    int
	Size     string
	Groups   []group
	SumsName string
	// SumCmd checks SHA256SUMS: sha256sum, or shasum on macOS.
	SumCmd string
	// ByHand is advice on using a file downloaded by hand.
	ByHand []string
	// SumsByPath is set when SHA256SUMS names some files by their path in
	// the repo (two different files share a name).
	SumsByPath bool
	Browse     []link // the repo directory's entries
}

type link struct{ Href, Text string }

// group is a package's row, plus the rows of any packages that belong
// with it (a split deb's -dataN parts).
type group struct {
	Rows []row
	// Install installs the whole group from downloaded files.
	Install string
}

type row struct {
	Name, Version, Arch, Summary string
	Href, Text                   string
	Size                         string
	Bytes                        int64
	SHA256                       string
	Part                         bool
}

func buildRepo(r config.Repo, files []publish.PackageFile, c Common) repoPage {
	dir := string(r.Format) + "/" + r.Name
	p := repoPage{Common: c, Dir: dir, Name: r.Name, SumsName: SumsName, SumCmd: "sha256sum"}
	if r.Format == config.FormatMunki {
		p.SumCmd = "shasum -a 256"
		open := "Then open the disk image and drag its contents into place."
		if c.Signed {
			open = "On a Mac, gpgv comes with GnuPG (brew install gnupg); crossdock verify -keyring crossdock.gpg SHA256SUMS.asc SHA256SUMS checks the signature too. " + open
		}
		p.ByHand = []string{
			open,
			"On macOS 15 and later, an app that isn't notarized, copied from a downloaded disk image, needs Open Anyway in System Settings > Privacy & Security before it first runs. Munki installs don't.",
		}
	}
	// A pacman "any" package is one package in several directories: count
	// it, and its size, once.
	pkgs, blobs := map[string]bool{}, map[string]bool{}
	var total int64
	for _, f := range files {
		pkgs[f.Name+"\x00"+f.Version+"\x00"+f.Arch] = true
		if !blobs[f.SHA256] {
			blobs[f.SHA256] = true
			total += f.Size
		}
	}
	p.Count, p.Size = len(pkgs), humanSize(total)
	p.Client, p.Snippet, p.Notes = snippet(r, c)

	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b publish.PackageFile) int {
		return cmp.Or(naturalCompare(a.Name, b.Name), naturalCompare(a.Version, b.Version),
			cmp.Compare(a.Arch, b.Arch), cmp.Compare(a.Path, b.Path))
	})
	// Link text is the file name, or the path in the repo where two files
	// share one (a pacman "any" package sits in every architecture).
	seen := map[string]int{}
	for _, f := range files {
		seen[path.Base(f.Path)]++
	}
	mkRow := func(f publish.PackageFile, part bool) row {
		rel := strings.TrimPrefix(f.Path, dir+"/")
		text := path.Base(rel)
		if seen[text] > 1 {
			text = rel
		}
		return row{Name: f.Name, Version: f.Version, Arch: f.Arch, Summary: f.Summary,
			Href: href(rel), Text: text, Size: humanSize(f.Size), Bytes: f.Size,
			SHA256: f.SHA256, Part: part}
	}

	parts := map[int][]publish.PackageFile{} // index of the main package -> its parts
	partOf := map[int]bool{}
	if r.Format == config.FormatDeb {
		parts, partOf = debParts(files)
	}
	for i, f := range files {
		if partOf[i] {
			continue
		}
		g := group{Rows: []row{mkRow(f, false)}}
		if ps := parts[i]; len(ps) > 0 {
			install := []string{"sudo apt install ./" + path.Base(f.Path)}
			for _, pf := range ps {
				g.Rows = append(g.Rows, mkRow(pf, true))
				install = append(install, "./"+path.Base(pf.Path))
			}
			g.Install = strings.Join(install, " ")
		}
		p.Groups = append(p.Groups, g)
	}
	return p
}

var dataPartRE = regexp.MustCompile(`^(.+)-data([0-9]+)$`)

// debParts finds split debs: Architecture: all <name>-dataN packages that
// carry the bulk of <name>'s files at exactly its version, because a single
// .deb can't hold more than about 9.3 GiB. Each part is listed under every
// architecture of its main package, which depends on it. A part of a part
// (foo-data1-data1) isn't nested: only packages listed in their own right
// take parts, so nothing ends up hidden.
func debParts(files []publish.PackageFile) (map[int][]publish.PackageFile, map[int]bool) {
	mains := map[string][]int{}
	for i, f := range files {
		mains[f.Name+"\x00"+f.Version] = append(mains[f.Name+"\x00"+f.Version], i)
	}
	// owners lists, for each candidate part, the packages it belongs to.
	owners := map[int][]int{}
	nums := map[int]int{}
	for i, f := range files {
		m := dataPartRE.FindStringSubmatch(f.Name)
		// A part for one architecture can't go in every architecture's
		// install line.
		if m == nil || f.Arch != "all" {
			continue
		}
		if own := mains[m[1]+"\x00"+f.Version]; len(own) > 0 {
			owners[i] = own
			nums[i], _ = strconv.Atoi(m[2])
		}
	}
	type part struct {
		n int
		f publish.PackageFile
	}
	byMain := map[int][]part{}
	partOf := map[int]bool{}
	for i, own := range owners {
		for _, o := range own {
			if _, isPart := owners[o]; isPart {
				continue
			}
			byMain[o] = append(byMain[o], part{nums[i], files[i]})
			partOf[i] = true
		}
	}
	out := map[int][]publish.PackageFile{}
	for o, ps := range byMain {
		slices.SortFunc(ps, func(a, b part) int { return cmp.Compare(a.n, b.n) })
		for _, p := range ps {
			out[o] = append(out[o], p.f)
		}
	}
	return out, partOf
}

// checksums renders SHA256SUMS: one "<sha256>  <file name>" line per file,
// in the format `sha256sum -c` reads, so a file downloaded on its own checks
// with `sha256sum -c --ignore-missing`. Copies of one file in several
// directories share a line. Should two different files ever share a name,
// both are listed by their path in the repo instead, and byPath is set.
// A name with a backslash, newline or carriage return is escaped as GNU
// sha256sum writes it. The repo's metadata files follow the packages, by
// their path in the repo (catalogs/all), so a client can check what it
// fetched from the repo's root with crossdock verify -dir.
func checksums(dir string, files []publish.PackageFile, meta []publish.MetadataFile) (sums []byte, byPath bool) {
	digests := map[string]map[string]bool{}
	for _, f := range files {
		n := path.Base(f.Path)
		if digests[n] == nil {
			digests[n] = map[string]bool{}
		}
		digests[n][f.SHA256] = true
	}
	type entry struct{ name, line string }
	seen := map[entry]bool{}
	var entries []entry
	for _, f := range files {
		n := path.Base(f.Path)
		if len(digests[n]) > 1 {
			n = strings.TrimPrefix(f.Path, dir+"/")
			byPath = true
		}
		e := entry{n, sumLine(f.SHA256, n)}
		if !seen[e] {
			seen[e] = true
			entries = append(entries, e)
		}
	}
	// By file name, as people scan it.
	slices.SortFunc(entries, func(a, b entry) int { return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.line, b.line)) })
	var b strings.Builder
	for _, e := range entries {
		b.WriteString(e.line)
	}
	var metaEntries []entry
	for _, m := range meta {
		n := strings.TrimPrefix(m.Path, dir+"/")
		metaEntries = append(metaEntries, entry{n, sumLine(m.SHA256, n)})
	}
	slices.SortFunc(metaEntries, func(a, b entry) int { return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.line, b.line)) })
	for _, e := range slices.Compact(metaEntries) {
		b.WriteString(e.line)
	}
	return []byte(b.String()), byPath
}

// ParseSums reads a SHA256SUMS file as checksums writes it (and GNU
// sha256sum, text or binary mode), into file name -> lower-case SHA-256.
// A malformed line, or a name listed twice with different digests, is an
// error.
func ParseSums(data []byte) (map[string]string, error) {
	out := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		escaped := strings.HasPrefix(line, `\`)
		if escaped {
			line = line[1:]
		}
		if len(line) < 67 || (line[64:66] != "  " && line[64:66] != " *") || !isHex(line[:64]) {
			return nil, fmt.Errorf("line %d isn't \"<sha256>  <name>\"", i+1)
		}
		sum, name := strings.ToLower(line[:64]), line[66:]
		if escaped {
			var err error
			if name, err = unescapeSumName(name); err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
		}
		if prev, ok := out[name]; ok && prev != sum {
			return nil, fmt.Errorf("%q is listed twice, with different digests", name)
		}
		out[name] = sum
	}
	return out, nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i] | 0x20; !isDigit(s[i]) && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// unescapeSumName undoes sumEscaper.
func unescapeSumName(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 == len(s) {
			return "", errors.New("name ends in a backslash")
		}
		i++
		switch s[i] {
		case '\\':
			b.WriteByte('\\')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		default:
			return "", fmt.Errorf("unknown escape \\%c", s[i])
		}
	}
	return b.String(), nil
}

// sumEscaper escapes a file name for a checksum line, as GNU coreutils does.
var sumEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`)

// sumLine is one SHA256SUMS line. A name that needs escaping starts the line
// with a backslash, which tells sha256sum -c to unescape it.
func sumLine(sha256, name string) string {
	if strings.ContainsAny(name, "\\\n\r") {
		return `\` + sha256 + "  " + sumEscaper.Replace(name) + "\n"
	}
	return sha256 + "  " + name + "\n"
}

// The GooGet and Munki snippets install their client where it's missing,
// from downloads pinned by SHA-256. Update these together with the Munki CI
// job and build-aux/ci/googet-smoke.ps1, which run the snippets for real.
const (
	// The snippet installs GooGet from google/googet's 3.5.1 release on
	// GitHub (the hashes are its SHA256SUMS): it takes googet.exe out of the
	// googet package and has it install that package, which a googet without
	// any repo can do there. ARM64 machines get the arm64 build, as googet
	// only installs packages for its own architecture and those it can
	// emulate: an x86_64 googet never picks arm64 packages.
	googetVersion     = "3.5.1"
	googetRelease     = "https://github.com/google/googet/releases/download/v" + googetVersion + "/"
	googetX64URL      = googetRelease + "googet.x86_64." + googetVersion + "%400.goo"
	googetX64SHA256   = "97f0de3e2e67a93d482ef1a5ef81cbf1c146db42f931d3da85706d09e1b43eaf"
	googetARM64URL    = googetRelease + "googet.arm64." + googetVersion + "%400.goo"
	googetARM64SHA256 = "5b0ca28af71ef3f6220330685918fbe5a52ec35674f806cae7083a44e02be88e"

	munkitoolsVersion = "7.4.2"
	munkitoolsPkg     = "munkitools-7.4.2.5904.pkg"
	munkitoolsURL     = "https://github.com/munki/munki/releases/download/v" + munkitoolsVersion + "/" + munkitoolsPkg
	munkitoolsSHA256  = "1e37e2fc1b7babe687ac4f5833c875e458876bea611d4baf073e3a288e4e1d22"
)

// snippet returns the client's name, a shell snippet that sets up the repo
// (escaped for the page), and notes to show beside it.
func snippet(r config.Repo, c Common) (string, template.HTML, []string) {
	client, text, notes := snippetText(r, c)
	return client, template.HTML(text), notes
}

// snippetText is snippet with the snippet's lines already HTML-escaped.
func snippetText(r config.Repo, c Common) (string, string, []string) {
	base, repoURL := c.Base, c.Base+"/"+string(r.Format)+"/"+r.Name
	var b strings.Builder
	l := func(s ...string) { b.WriteString(template.HTMLEscapeString(strings.Join(s, "")) + "\n") }
	// httpOnly writes lines only a plain-HTTP address needs: between the
	// markers when the address is the placeholder, as they are for an
	// http:// public_url, and not at all for an https:// one.
	httpOnly := func(lines func()) {
		switch {
		case base == placeholderText:
			b.WriteString(HTTPOnlyStart)
			lines()
			b.WriteString(HTTPOnlyEnd)
		case strings.HasPrefix(strings.ToLower(base), "http://"): // public_url's scheme may be upper case
			lines()
		}
	}
	switch r.Format {
	case config.FormatDeb:
		// The keyring is named for its key, so sources from servers with
		// different keys don't overwrite each other's.
		keyring := "/etc/apt/keyrings/crossdock-" + c.RawFingerprint + ".asc"
		if c.Signed {
			l("sudo curl -fsSLo ", keyring, " ", shellQuote(base+"/crossdock.asc"))
		}
		l("sudo tee /etc/apt/sources.list.d/", r.Name, ".sources >/dev/null <<'EOF'")
		l("Types: deb")
		l("URIs: ", repoURL)
		l("Suites: ", r.Suite)
		l("Components: ", r.Component)
		if c.Signed {
			l("Signed-By: ", keyring)
		} else {
			l("Trusted: yes")
		}
		l("EOF")
		l("sudo apt update")
		return "apt", b.String(), nil
	case config.FormatArch:
		if c.Signed {
			l("curl -fsSLO ", shellQuote(base+"/crossdock.asc"))
			l("sudo pacman-key --add crossdock.asc")
			l("sudo pacman-key --lsign-key ", c.RawFingerprint)
		}
		l("sudo tee -a /etc/pacman.conf >/dev/null <<'EOF'")
		l("")
		l("[", r.Name, "]")
		if c.Signed {
			l("SigLevel = Required DatabaseRequired PackageOptional")
		} else {
			l("SigLevel = Optional TrustAll")
		}
		l("Server = ", base, "/arch/$repo/$arch")
		l("EOF")
		l("sudo pacman -Syu")
		var notes []string
		if c.Signed {
			notes = append(notes, "The signed database pins every package's SHA-256, which is why DatabaseRequired matters. PackageOptional allows packages without their own signature.")
		}
		return "pacman", b.String(), notes
	case config.FormatRPM:
		l("sudo tee /etc/yum.repos.d/", r.Name, ".repo >/dev/null <<'EOF'")
		l("[", r.Name, "]")
		l("name=", r.Name)
		l("baseurl=", repoURL)
		if c.Signed {
			l("repo_gpgcheck=1")
			l("gpgcheck=0")
			l("gpgkey=", base, "/crossdock.asc")
		} else {
			l("repo_gpgcheck=0")
			l("gpgcheck=0")
		}
		l("EOF")
		l("sudo dnf makecache")
		return "dnf", b.String(), []string{"repo_gpgcheck=1 checks the signed repodata, which pins every package's SHA-256. Fedora 45 also requires a signature on each package (rpmsign); set gpgcheck=1 for signed packages."}
	case config.FormatGoo:
		// PowerShell, so the URLs are in its single quotes (none of them
		// holds a quote).
		// It works in Constrained Language Mode (a WDAC or AppLocker
		// lockdown), which refuses .NET methods on all but a few core
		// types, so it calls none: certutil hashes the package and setx
		// sets GooGetRoot. Not Get-FileHash either: that's a script module
		// function, which Windows client's default execution policy
		// (Restricted) may refuse to load. certutil prints the hash on
		// its second line (spaced on Windows 8.1 and older). The machine's
		// architecture comes from the registry: an x64 PowerShell emulated
		// on ARM64 sees AMD64 in $env:PROCESSOR_ARCHITECTURE.
		l("if (-not (Get-Command googet -ErrorAction SilentlyContinue)) {")
		l(`  $arch = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE`)
		l("  if ($arch -eq 'ARM64') {")
		l("    $url = '", googetARM64URL, "'")
		l("    $want = '", googetARM64SHA256, "'")
		l("  } else {")
		l("    $url = '", googetX64URL, "'")
		l("    $want = '", googetX64SHA256, "'")
		l("  }")
		l("  $goo = Join-Path $env:TEMP googet.goo")
		l("  curl.exe -fsSLo $goo $url")
		l("  if ($LASTEXITCODE) { throw 'googet.goo: download failed' }")
		l("  $sha = (certutil.exe -hashfile $goo SHA256)[1] -replace ' '")
		l("  if ($sha -ne $want) { throw 'googet.goo: SHA-256 mismatch' }")
		l("  tar.exe -xf $goo -C $env:TEMP googet.exe")
		l(`  & "$env:TEMP\googet.exe" -root "$env:ProgramData\GooGet" -noconfirm install $goo`)
		l("  if ($LASTEXITCODE) { throw 'googet could not install itself (is this PowerShell elevated?)' }")
		l(`  Remove-Item $goo, "$env:TEMP\googet.exe"`)
		// googet's install sets GooGetRoot and PATH machine-wide, but this
		// session needs them too, as googet refuses to run without a root.
		// Prepending keeps the session's own PATH entries. The install
		// writes the registry without telling Windows, so new windows
		// wouldn't see either until the next sign-in: setting GooGetRoot
		// again with setx broadcasts the change, and Windows rereads both
		// (Path is left alone, as setx would expand its %variables% and
		// cut it at 1024 characters).
		l(`  $env:GooGetRoot = "$env:ProgramData\GooGet"`)
		l("  setx.exe GooGetRoot $env:GooGetRoot /M > $null")
		l(`  $env:Path = "$env:GooGetRoot;$env:Path"`)
		l("}")
		// GooGet skips http:// repos unless googet.conf allows them. Set
		// it, replacing any allowunsafeurl line, unless it's already set.
		// Test-Path first: on a missing file, Windows PowerShell's
		// Select-String stops the statement whatever -ErrorAction says.
		// googet's YAML keys are case-sensitive, hence -cmatch. Without
		// GooGetRoot (googet missing, the lines pasted one at a time after
		// a failed install), it writes nothing rather than \googet.conf.
		httpOnly(func() {
			l(`$conf = "$env:GooGetRoot\googet.conf"`)
			l("$lines = @(if (Test-Path $conf) { Get-Content $conf })")
			l(`if ($env:GooGetRoot -and -not ($lines -cmatch '^allowunsafeurl:\s*true\s*$')) {`)
			l("  Set-Content $conf (@($lines -cnotmatch '^allowunsafeurl:') + 'allowunsafeurl: true')")
			l("}")
		})
		l("googet addrepo ", r.Name, " ", repoURL)
		l("googet available")
		return "GooGet", b.String(), []string{
			"Run it in an elevated PowerShell. Where googet isn't installed, the if block installs GooGet " + googetVersion + " from google/googet's release on GitHub: it downloads the googet package for the machine's architecture (x64 or ARM64), checks it against its SHA-256, then has the googet.exe inside install it.",
			"GooGet has no index signatures: serve it over HTTPS, or keep it on a trusted LAN. GooGet skips http:// repos unless googet.conf sets allowunsafeurl: true, which the snippet sets when this page comes over plain HTTP. It applies to every repo on that machine.",
		}
	case config.FormatMunki:
		l("if [ ! -x /usr/local/munki/managedsoftwareupdate ]; then")
		l("  d=$(mktemp -d)")
		l(`  (cd "$d" &&`)
		l("    curl -fsSLO ", shellQuote(munkitoolsURL), " &&")
		l("    echo '", munkitoolsSHA256, "  ", munkitoolsPkg, "' | shasum -a 256 -c &&")
		l("    sudo installer -pkg ", munkitoolsPkg, " -target /)")
		l(`  rm -rf "$d"`)
		l("fi")
		l("sudo defaults write /Library/Preferences/ManagedInstalls SoftwareRepoURL ", shellQuote(repoURL))
		l("sudo defaults write /Library/Preferences/ManagedInstalls ClientIdentifier ", r.Name)
		l("sudo /usr/local/munki/managedsoftwareupdate --checkonly")
		notes := []string{
			"Where Munki isn't installed, the if block installs munkitools " + munkitoolsVersion + " from github.com/munki/munki, checked against its SHA-256. Every item here is an optional install in Managed Software Center.",
		}
		if r.SiteDefault {
			notes = append(notes, "A Mac without a matching ClientIdentifier gets the same list, from manifests/site_default.")
		}
		if c.Signed {
			notes = append(notes, "Munki doesn't check signatures, and a pkginfo can run scripts as root. The signed SHA256SUMS lists this repo's catalogs, manifests and icons too, so a Munki preflight can check them with crossdock verify before Munki reads them (see crossdock's README). Without one, reach this repo over HTTPS or a tailnet, not plain HTTP on a shared network.")
		} else {
			notes = append(notes, "Munki catalogs aren't signed, and a pkginfo can run scripts as root: reach this repo over HTTPS or a tailnet, not plain HTTP on a shared network.")
		}
		notes = append(notes, "Disk images without a pkginfo are listed for download only.")
		return "Munki", b.String(), notes
	}
	return string(r.Format), "", nil
}

// shellQuote makes s one shell word. URLs in commands are quoted, because
// an IPv6 host's brackets are a glob pattern, which zsh, macOS's default
// shell, refuses to run when nothing matches.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// href turns a slash-separated relative path into a safe relative URL.
// The "./" keeps a first segment with a colon from reading as a scheme.
func href(rel string) string {
	segs := strings.Split(rel, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "./" + strings.Join(segs, "/")
}

// Href is href for other packages' listings.
func Href(rel string) string { return href(rel) }

// humanSize formats bytes in IEC units with one decimal.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 5; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// HumanSize is humanSize for other packages' listings.
func HumanSize(n int64) string { return humanSize(n) }

// groupFingerprint spaces a hex fingerprint in groups of four.
func groupFingerprint(fpr string) string {
	var parts []string
	for len(fpr) > 4 {
		parts = append(parts, fpr[:4])
		fpr = fpr[4:]
	}
	return strings.Join(append(parts, fpr), " ")
}

// naturalCompare orders strings with digit runs compared as numbers, so
// version 1.10 sorts after 1.9.
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		da, db := isDigit(a[0]), isDigit(b[0])
		if da && db {
			na, ra := splitDigits(a)
			nb, rb := splitDigits(b)
			ta, tb := strings.TrimLeft(na, "0"), strings.TrimLeft(nb, "0")
			if c := cmp.Or(cmp.Compare(len(ta), len(tb)), cmp.Compare(ta, tb)); c != 0 {
				return c
			}
			a, b = ra, rb
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }

func splitDigits(s string) (string, string) {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	return s[:i], s[i:]
}
