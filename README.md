# crossdock

Publish one pile of package artifacts as signed, static **apt**, **pacman**,
**RPM** and **GooGet** repositories, plus **Munki** repositories of macOS
disk images, from a single Go binary with no distro tooling and no
containers.

> Status: alpha. All five formats publish. apt is tested end to end with
> real apt-get. RPM repodata is checked field for field against
> createrepo_c, Munki catalogs against Munki's own makecatalogs, and CI
> runs real dnf, pacman and Munki against them. RPM package header signing
> and a live GooGet client test are still to come. See [PLAN.md](PLAN.md).

## Install

Release packages are on the [releases page](https://github.com/jm2/crossdock/releases):

```sh
sudo dnf install ./crossdock-x86_64.rpm            # Fedora (or: dnf copr enable jmsqrd/crossdock)
sudo apt install ./crossdock-amd64.deb             # Debian, Ubuntu
sudo pacman -U crossdock-x86_64.pkg.tar.zst        # Arch (or the AUR's crossdock-bin)
go install github.com/jm2/crossdock/cmd/crossdock@latest   # anywhere, binary only
```

The packages install:

| | |
|---|---|
| `/usr/bin/crossdock` | the binary |
| `/etc/crossdock/crossdock.yaml` | config: `deb`, `arch`, `rpm` and `goo` repos named `local`, served on `:8080` (kept on upgrade) |
| `crossdock-serve.service` | the read-only server, as a throwaway `DynamicUser`, **LAN-only** |
| `crossdock-publish.service` / `.path` | republish when files land in `/var/lib/crossdock/incoming/{deb,arch,rpm,goo,munki}` |
| `crossdock` account (sysusers.d) | owns `/var/lib/crossdock/repo`; members of its group can upload |
| `/var/lib/crossdock` (tmpfiles.d) | `repo/` (published, world-readable) and `incoming/` (setgid, group-writable) |
| firewalld `crossdock` service | opens 8080/tcp |

Nothing is enabled at install.

## Run it as a service (no web server needed)

```sh
# 1. A signing key. Keep it root-only; systemd hands it to the publisher
#    as a credential, so the crossdock account itself can't read it.
sudo crossdock keygen -uid "My repo <repo@example.lan>" -out /etc/crossdock/signing.asc

# 2. Start serving and auto-publishing, then publish once.
sudo systemctl enable --now crossdock-serve crossdock-publish.path
sudo systemctl enable --now crossdock-publish.timer   # only if a deb repo sets valid_for
sudo systemctl start crossdock-publish
sudo firewall-cmd --permanent --add-service=crossdock && sudo firewall-cmd --reload   # Fedora

# 3. Upload. Use rsync (or copy to a dotfile and rename), so publish never
#    reads a half-written file.
sudo usermod -aG crossdock "$USER"     # log in again afterwards
rsync -av --no-g --chmod=F664 *.deb nas:/var/lib/crossdock/incoming/deb/
rsync -av --no-g --chmod=F664 *.pkg.tar.zst nas:/var/lib/crossdock/incoming/arch/
rsync -av --no-g --chmod=F664 *.rpm nas:/var/lib/crossdock/incoming/rpm/
rsync -av --no-g --chmod=F664 *.goo nas:/var/lib/crossdock/incoming/goo/
rsync -av --no-g --chmod=F664 --include='*.dmg' --include='*.dmg.pkginfo' --include='*.dmg.png' --exclude='*' ./ nas:/var/lib/crossdock/incoming/munki/
```

Clients then use `http://nas:8080/deb/local`,
`http://nas:8080/arch/$repo/$arch`, `http://nas:8080/rpm/local` and
`http://nas:8080/goo/local` (see [Clients](#clients)). The packaged
config has the Munki repo commented out: see [Munki](#munki-macos). Open
`http://nas:8080/` in a browser for a ready-to-paste setup snippet for each
repo, and for pages to download packages by hand (see
[Browsing and downloading by hand](#browsing-and-downloading-by-hand)).

**LAN only by default.** `crossdock-serve` listens on every interface on
port 8080, but systemd's IP filtering only accepts loopback, link-local,
RFC 1918, 100.64.0.0/10 (CGNAT/Tailscale) and IPv6 ULA clients. To change
the port, set `serve.listen` in the config. To allow other networks, use a
drop-in (`sudo systemctl edit crossdock-serve`):

```ini
[Service]
IPAddressAllow=203.0.113.0/24      # or: IPAddressAllow=any
```

To serve on port 80 without a proxy, set `"listen": ":80"` and add
`AmbientCapabilities=CAP_NET_BIND_SERVICE` and
`CapabilityBoundingSet=CAP_NET_BIND_SERVICE` in the same drop-in.

There's no TLS. apt and pacman verify the repos' signatures, so plain HTTP
is fine on a LAN. For the internet, put nginx or Caddy in front (see
[Serving](#serving)).

## Run it by hand

```sh
crossdock publish -c crossdock.yaml          # see examples/crossdock.yaml
crossdock serve -c crossdock.yaml
crossdock inspect some.deb some.pkg.tar.zst  # show parsed metadata as JSON
crossdock verify -keyring crossdock.gpg SHA256SUMS.asc SHA256SUMS   # check a repo's signed checksums
```

Each publish builds a fresh release directory, swaps `current` atomically,
and prunes old releases (`keep_releases`, default 3). If a publish fails,
the previous release stays live. Package payloads are deduplicated in
`<output>/store` and hardlinked into releases. Paths in the config can
use environment variables, e.g. `${CREDENTIALS_DIRECTORY}/signing.asc`.
The config is YAML. Unknown or duplicate keys are errors, reported with
the line and column. JSON is valid YAML, so a JSON config also works.

Publishing is incremental. `<output>/cache.json` remembers each package's
digest and parsed metadata by path, size and mtime, so an unchanged
package isn't reread, rehashed or copied. Republishing a 400 MiB package
takes milliseconds.

### Disk use

Package payloads live in `<output>/store`, hardlinked from the source
directory where possible, so a package normally takes no extra space
however many releases keep it. A hardlink needs all of these; otherwise
the package is copied, doubling its disk use, and publish logs a warning
once:

- The source and `<output>` are on the same file system and, for a
  sandboxed service, the same mount. `crossdock systemd-config` arranges
  this when they share a parent directory.
- The file is world-readable, since `serve` runs as another account.
- The publishing account owns the file or can write to it
  (`fs.protected_hardlinks`). Uploads into the packaged `incoming`
  directories get group `crossdock`, so keep that group and make them
  group-writable: `rsync -av --no-g --chmod=F664` (`--no-g` must follow
  `-a`).

A hardlinked store object is the same file as the source. Replace sources
by rename, as rsync and `mv` do. Don't overwrite one in place (`cp` onto an
existing file): that changes what's already published. It also means anyone
who can write to `incoming` can change published packages, so only give
trusted accounts upload access. Clients that verify signatures reject a
changed package.

Run one publish at a time per `output`: a second one waits for the first.

### Large repos

The first publish reads every package, and with hundreds of GiB that takes
a while, so `crossdock-publish.service` has no start timeout. Progress is
saved every minute and when a publish fails, so a publish that's stopped or
killed picks up where it left off.

An empty source is usually a storage problem, so a repo that has packages
won't be published empty: publish fails, for every repo, and the current
release stays live. If you really mean to empty one, set `allow_empty: true`
on that repo. A repo that has never had packages may stay empty.

Packages and their `.sig` files must be regular files. A symlink fails the
publish, because it could expose any file the publisher can read.

### Storing repos elsewhere

`output` and each repo's `source` can be anywhere the sandboxed services can
see, so not under `/home`, `/root`, `/run/user`, `/tmp` or `/var/tmp`. The packaged units,
path watch and tmpfiles entry assume `/var/lib/crossdock`, so after pointing
the config somewhere else, generate matching overrides:

```sh
sudo crossdock systemd-config -root /      # omit -root to preview
sudo systemd-tmpfiles --create /etc/tmpfiles.d/crossdock-paths.conf
sudo systemctl daemon-reload
```

This sets the publisher's `ReadWritePaths` and the path unit's watched
directories, adds `RequiresMountsFor` so the services wait for the disk, and
creates the directories. Put `output` and the sources under one parent, such
as `/media/data/crossdock/{repo,incoming/arch}`, so packages can be hardlinked.
That parent can't be a shared directory such as `/srv` or `/var/lib`, which
would open too much to the publisher. Rerun it whenever those paths change.

The disk must be in `/etc/fstab`, or `RequiresMountsFor` can't tell that it's
missing. The empty-repo check can't help when `output` is on that disk too:
with no previous release to compare with, it looks like a new repo.

Config options worth knowing:

| Option | Effect |
|---|---|
| `no_symlinks: true` | In-release links become hardlinks or copies, and the current release goes in `<output>/current.id`. Use it for SMB shares, object-store syncs, or anything that won't follow links. `crossdock serve` handles either; static web servers need symlinks. Windows always publishes this way. |
| `valid_for: 7d` (deb repos) | Adds `Valid-Until` to `Release`, so clients reject stale or replayed indexes. Enable `crossdock-publish.timer` so the repo is republished before it expires. |
| `passphrase_file` (signing) | Reads the key's passphrase from a file, e.g. a systemd credential. |
| `allow_empty: true` (any repo) | Lets a repo that has packages be published empty. See [Large repos](#large-repos). |
| `sign_packages: true` (arch repos) | Creates a `.sig` for each package without one. Off by default: with a signing key and clients requiring database signatures (`DatabaseRequired`), the database pins every package's SHA-256. It holds each package in memory and re-signs them all on every publish, so don't use it with multi-GiB packages. |
| `gnupg_home` + `key_id` (signing) | Signs through `gpg` with an existing keyring instead of `key_file`, for gpg-agent and smartcard keys. This is the only feature that needs `gpg` installed. |
| `serve.index: false` | Turns off directory listings and the landing page at `/`, which names every repo. On by default. Turn it off on a host the internet can reach. Each repo's own page and `SHA256SUMS` stay, since they list nothing the repo's index doesn't. `-index=false` on `serve` or `nginx-config` does the same for listings. |
| `catalog`, `site_default`, `manifests_source` (munki repos) | See [Munki](#munki-macos). |
| `serve.public_url` | The address clients reach the release root at, e.g. `https://repo.example`, for the pages' setup snippets. Set it behind a proxy that serves crossdock under a path, or when the pages are served by something other than `serve` or the generated nginx config. It may use letters, digits and `. _ ~ : / [ ] % + -` only, since the snippets paste it into shell commands. |

apt repos always set `Acquire-By-Hash: yes` and keep the previous
generation's indexes under `by-hash/`, so a client that read the old
`InRelease` just before a swap still gets matching indexes.

## Serving

The output is plain static files, so any web server or object store
works. crossdock ships two ways to serve it with the right headers:

```sh
crossdock serve -c crossdock.yaml                    # built-in, read-only, :8080
crossdock nginx-config -c crossdock.yaml -server-name repo.example > /etc/nginx/conf.d/crossdock.conf
```

Both are generated from one rules table (`internal/serve/rules.go`), so
they behave identically:

| Paths | Cache-Control |
|---|---|
| `InRelease`, `Release*`, `Packages*`, `repomd.xml*`, `*.db`/`*.files` (+`.sig`), GooGet `index`, Munki `catalogs/`, `manifests/`, `pkgsinfo/` and `icons/_icon_hashes.plist`, `/crossdock.{asc,gpg}`, `index.html`, `SHA256SUMS{,.asc}`, directory listings | `no-cache` (revalidate via ETag/Last-Modified) |
| `.deb`, `.rpm`, `.goo`, `.dmg`, `.pkg.tar.*` (+`.sig`) | `public, max-age=86400` |
| `…/by-hash/…` | `public, max-age=31536000, immutable` |
| everything else | `public, max-age=300` |

`serve` also:
- resolves `current` once per request, so a publish swaps in between
  requests and never during one. Each response carries
  `X-Crossdock-Release`.
- confines file access to the release with `os.Root`, so symlinks can't
  escape it, and refuses dotfiles and non-GET/HEAD methods.
- serves a directory's `index.html`, or else lists it (directories first,
  with sizes and UTC times). No JavaScript; dotfiles are never listed.
- supports range and conditional requests, an access log (`-q` turns it
  off), and graceful shutdown on SIGINT/SIGTERM.
- exposes `/_crossdock/healthz` and `/_crossdock/release` (JSON).

On a LAN, `serve` alone is enough (see
[Run it as a service](#run-it-as-a-service-no-web-server-needed)). On the internet, terminate TLS in
nginx or Caddy and either serve the directory there with the generated
config, or reverse-proxy to `serve`.

The generated nginx config needs `ngx_http_sub_module` (for `sub_filter`;
see below), which the Debian, Fedora, EL, Arch and nginx.org packages all
include.

### Browsing and downloading by hand

Every publish also writes, as plain files in the release:

- `index.html` at the root: the signing key's fingerprint, and a setup
  snippet for every repo (apt, pacman, dnf, GooGet, Munki). Left out with
  `serve.index: false`.
- `<format>/<repo>/index.html`: each package's version, architecture,
  size and SHA-256, with a download link. A deb split into `<name>-dataN`
  parts (each `.deb` holds at most about 9.3 GiB) is listed under its
  package with the one `apt install` line that needs them all.
- `<format>/<repo>/SHA256SUMS`, in `sha256sum` format, and
  `SHA256SUMS.asc`, a detached signature by the repo key. A file
  downloaded by hand checks with:

```sh
curl -fsSLO https://repo.example/crossdock.gpg -O https://repo.example/deb/jm2/SHA256SUMS -O https://repo.example/deb/jm2/SHA256SUMS.asc
gpgv --keyring ./crossdock.gpg SHA256SUMS.asc SHA256SUMS   # or: sqv --keyring crossdock.gpg SHA256SUMS.asc SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
```

On a Mac, use `shasum -a 256 -c --ignore-missing SHA256SUMS`; `gpgv` comes
with GnuPG (`brew install gnupg`). `crossdock verify -keyring crossdock.gpg
SHA256SUMS.asc SHA256SUMS` checks the signature too, on any system
crossdock runs on.

A Munki repo's `SHA256SUMS` also lists its catalogs, manifests and icons,
after the disk images, by their paths in the repo (`catalogs/all`). With
`--ignore-missing`, a check by hand skips them.

The snippets need the address clients use. With `serve.public_url` set,
it's written into the pages. Without it, the pages carry a
`http://<host>:8080` placeholder, which `serve` and the generated nginx
config replace with the address each request came to (its `Host` header,
if that's a plain host name). Behind a proxy that terminates TLS, `serve`
takes the scheme from `X-Forwarded-Proto`. Other servers and object
stores show the placeholder, so set `public_url` for those.

## Clients

The landing page at `/` has each of these snippets filled in for your
repos. crossdock targets current releases only: Debian stable (13) and newer,
Fedora 44 and 45, EL10.2 and newer, and Arch. CI runs each one's real
client against a signed crossdock repo: apt on Debian stable (Sequoia's
`sqv`) and Ubuntu 24.04 (`gpgv`), dnf5 on Fedora 44 and 45, dnf4 on
AlmaLinux 10, pacman on Arch, and Munki 7 on macOS. It also runs the
landing page's GooGet snippet on Windows, in Constrained Language Mode
(it installs GooGet, then a package from a crossdock repo), and its
munkitools install on macOS.

Keys from `crossdock keygen` are v4 Ed25519. Every one of those clients
accepts that format. The newer RFC 9580 v6 keys aren't used because
GnuPG, which pacman and EL10's dnf verify with, rejects them.

apt (`/etc/apt/sources.list.d/jm2.sources`):

```
Types: deb
URIs: https://repo.example/deb/jm2
Suites: stable
Components: main
Signed-By: /etc/apt/keyrings/crossdock.asc
```

pacman (`/etc/pacman.conf`):

```
[jm2]
SigLevel = Required DatabaseRequired PackageOptional
Server = https://repo.example/arch/$repo/$arch
```

The trusted database signature covers every package's SHA-256, which is why
`DatabaseRequired` matters here. `PackageOptional` is needed unless packages carry their own signatures (`sign_packages`, or
`makepkg --sign`).

dnf (`/etc/yum.repos.d/jm2.repo`). One RPM repo holds every architecture,
and dnf picks what it can install:

```ini
[jm2]
name=jm2
baseurl=https://repo.example/rpm/jm2
repo_gpgcheck=1
gpgcheck=0
gpgkey=https://repo.example/crossdock.asc
```

`repo_gpgcheck=1` verifies the signed `repomd.xml`, which pins every
package's SHA-256. crossdock doesn't sign RPM headers itself yet. To use
`gpgcheck=1`, sign packages at build time with `rpmsign` (or let COPR do
it).

**Fedora 45 needs signed packages.** Its rpm 6.1 defaults to
`%_pkgverify_level all`, which requires a valid signature on every
package, so unsigned RPMs from any repo won't install there. Sign them
with `rpmsign` and use `gpgcheck=1`. Fedora 44 and EL10 (`digest`) still
install unsigned packages with `gpgcheck=0`.

GooGet (Windows):

```
googet addrepo jm2 https://repo.example/goo/jm2
googet available
```

The index pins each package's SHA-256, but GooGet has no index
signatures. Serve it over HTTPS, or keep it on a trusted LAN. GooGet
skips `http://` repos unless `googet.conf` sets `allowunsafeurl: true`
(for every repo on the machine), so when the page comes over plain HTTP,
its snippet sets that too. `crossdock serve` and the config from
`crossdock nginx-config` leave those lines out over HTTPS (regenerate an
nginx config made by crossdock 0.3.0 or earlier); other servers show them,
so set an `https://` `public_url` there. Where
`googet` isn't installed, the landing page's snippet installs it first, in
an elevated PowerShell. It downloads GooGet 3.5.0-rc2's googet package
from the [jm2/googet release](https://github.com/jm2/googet/releases/tag/v3.5.0-rc2),
the x64 or ARM64 build to match the machine, pinned by SHA-256, and has the
`googet.exe` inside install it. google/googet's newest release on GitHub is
v2.20.0, from 2024. The snippet calls no .NET methods (`certutil` checks the
SHA-256, `setx` sets `GooGetRoot`), so it also runs in Constrained Language
Mode, as on a machine locked down with WDAC or AppLocker, and under the
Restricted execution policy.

All clients get the public key from `https://repo.example/crossdock.asc`.
For pacman, add it with `pacman-key --add` and `--lsign-key`.

Munki (macOS, munkitools 7 from
[Munki's releases](https://github.com/munki/munki/releases); where Munki
isn't installed, the landing page's snippet installs munkitools 7.4.2
first, pinned by SHA-256):

```sh
sudo defaults write /Library/Preferences/ManagedInstalls SoftwareRepoURL https://repo.example/munki/jm2
sudo defaults write /Library/Preferences/ManagedInstalls ClientIdentifier jm2
```

Munki doesn't check signatures, and a pkginfo can carry scripts that
Munki runs as root, so anyone who can tamper with the connection can run
code on the Macs. With a signed repo, install
[`examples/munki-preflight`](examples/munki-preflight), which checks the
catalogs and manifests against the signed `SHA256SUMS` before Munki reads
them (see [Checking catalogs on the client](#checking-catalogs-on-the-client)).
Otherwise, serve Munki over HTTPS (`tls internal` in Caddy plus
`SoftwareRepoCACertificate` on each Mac works on a LAN) or only on a
tailnet address. See [Munki](#munki-macos) for what to upload.

| Format | Layout under `current/` |
|---|---|
| apt | `deb/<repo>/dists/<suite>/…`, `deb/<repo>/pool/<component>/…` |
| pacman | `arch/<repo>/<arch>/<repo>.{db,files}` + packages |
| RPM | `rpm/<repo>/repodata/`, `rpm/<repo>/Packages/<l>/…` |
| GooGet | `goo/<repo>/index{,.gz}`, `goo/<repo>/packages/<name>.<arch>.<ver>.goo` |
| Munki | `munki/<repo>/{catalogs,manifests,pkgsinfo,icons}/`, `munki/<repo>/pkgs/<name>/<file>.dmg` |
| every repo | `<format>/<repo>/index.html`, `<format>/<repo>/SHA256SUMS{,.asc}` |

A pacman database holds one version of each package. When an `arch` source has several
versions of one name and architecture, crossdock publishes the newest (compared as pacman's
`vercmp` does) and logs the others as skipped. The apt, RPM, GooGet and Munki repos publish every
version. In every format, two different files with the same version stop the publish.

### Munki (macOS)

A `munki` repo publishes macOS disk images for Munki's `copy_from_dmg`
installs. crossdock doesn't look inside the images: it checks each one's
UDIF trailer (catching truncated uploads), and takes everything else from
a sidecar. Upload, into the repo's `source`:

- `<file>.dmg`, made with `hdiutil create`.
- `<file>.dmg.pkginfo`, a pkginfo plist as `makepkginfo` writes it. It must
  have `name` (letters, digits and `. _ + -`), `version`,
  `installer_type: copy_from_dmg`, `items_to_copy` (a relative
  `source_item` and an absolute `destination_path`) and `installed_size`.
  crossdock sets `installer_item_location`, `installer_item_hash`,
  `installer_item_size` and, with an icon, `icon_name`. `PackageURL` and
  `PackageCompleteURL` are refused. Everything else, scripts included,
  passes through, so only trusted accounts should be able to upload.
  Without `installs`, Munki can't tell an old copy from a new one, so
  publish warns.
- `<file>.dmg.png`, optionally, the item's icon.

A disk image with no sidecar, or with a sidecar whose
`installer_item_hash` or `installer_item_size` is another file's, is
published for download only: on the repo's page and in `SHA256SUMS`, but
in no catalog. rsync uploads `X.dmg` before `X.dmg.pkginfo`, so the next
publish adds it. Upload the image last if you can.

Every version is published, and Munki installs the newest (versions are
compared as Munki's `MunkiVersion` does). Sidecars without a `catalogs`
array go in the repo's `catalog` (default `production`). The output is what
Munki's `makecatalogs` would write, plus manifests:

```yaml
- name: games
  format: munki
  source: /var/lib/crossdock/incoming/munki
  catalog: production       # for sidecars without a catalogs array
  site_default: true        # also publish manifests/site_default
  manifests_source: /var/lib/crossdock/incoming/munki-manifests   # optional
```

- `manifests/<repo>` offers every item as an optional install, from every
  catalog (the repo's own first). Point `ClientIdentifier` at it.
  `site_default: true` publishes it as `manifests/site_default` too, which
  Munki falls back to when no manifest matches a Mac.
- `manifests_source` is a directory of hand-written manifests (for
  `managed_installs`, or a testing catalog for some Macs), published as
  they are after checking. Names that aren't in the catalogs, and missing
  included manifests, are logged as warnings.

A Munki client reads one `SoftwareRepoURL`, so use one Munki repo and
split it with catalogs and manifests. `crossdock inspect <file>.dmg`
prints the trailer and the pkginfo as publish would write it (except
`installer_item_hash`, which takes a full read).

#### Checking catalogs on the client

Munki doesn't check signatures, and a pkginfo can carry scripts that Munki
runs as root, so anyone who can change a catalog on its way to a Mac can
run code there. A signed repo's `SHA256SUMS` lists every catalog, manifest
and icon, and [`examples/munki-preflight`](examples/munki-preflight) checks
them before Munki reads them:

1. It fetches `SHA256SUMS` and `SHA256SUMS.asc` and checks the signature
   with `crossdock verify` against a key installed on the Mac (and,
   optionally, a pinned fingerprint).
2. It fetches every catalog, manifest and icon the list names into a
   staging directory, and `crossdock verify -dir` checks that every file
   there is listed, with its SHA-256.
3. Only then does it swap them into `/usr/local/crossdock/munki`, where
   Munki's `CatalogURL`, `ManifestURL` and `IconURL` point (`file://`
   URLs). Disk images still come from `SoftwareRepoURL`, and Munki checks
   each one against `installer_item_hash` in the checked catalog.

Set `ClientResourceURL` to a `file://` URL as well. Otherwise Munki asks the
server for Managed Software Center customizations, which crossdock doesn't
publish and nothing checks.

If any check fails, the script exits non-zero, and Munki skips that run. If
the server can't be reached, or takes too long, Munki goes on with the last
checked copy, so it can still install what it has downloaded.

Install it root-owned as `/usr/local/munki/preflight`, with crossdock's
darwin build and the repo's `crossdock.gpg` in `/usr/local/crossdock`, all
root-owned. Don't run a verifier from a directory your user can write to,
such as Homebrew's: the preflight runs as root. The script's comments list
the `defaults` to set, and a last step: deleting Munki's `InstallInfo.plist`.
It lists the pending updates from before setup, with scripts from unchecked
catalogs, and Munki installs from it without reading the catalogs again.

Get `crossdock.gpg` in a way that nobody on the network can change: copy it
over SSH, or check its fingerprint against the one `crossdock publish` logs
on the server. The landing page's fingerprint is no check on a key from the
same plain-HTTP server, since whoever can swap one can swap both.

The preflight doesn't stop an old, validly signed `SHA256SUMS` being
replayed, which can only offer what the repo offered then. CI runs it with
the real Munki client, including a catalog changed on the server, which it
refuses, and a server that's down.

## Requirements

None at run time. crossdock is one static binary. Signing, `crossdock
keygen` (via [ProtonMail/go-crypto](https://github.com/ProtonMail/go-crypto)),
xz and zstd decoding ([ulikunitz/xz](https://github.com/ulikunitz/xz),
[klauspost/compress](https://github.com/klauspost/compress)) and the
YAML config ([goccy/go-yaml](https://github.com/goccy/go-yaml)) are all
native Go. `gpg` is needed only for `gnupg_home` signing, so the packages
only suggest it.

Building needs Go 1.27.4 or newer (`go.mod`). Older `go` commands fetch it
themselves with `GOTOOLCHAIN=auto`.

## Development

```sh
make test        # vet + go test -race; the apt end-to-end test runs when dpkg-deb and apt-get exist,
                 # and the RPM tests check against createrepo_c when `pip install createrepo_c` is done
make cross       # dist/crossdock-<os>-<arch>
make deb ARCH=amd64
```

Packaging lives in `build-aux/`, and every package installs the same tree
through `build-aux/linux/install-tree.sh`. CI installs the `.deb` on a
runner with real systemd and runs `build-aux/ci/system-service-smoke.sh`.
That test does a path-triggered publish, then has apt install and upgrade
from `:8080`. `build-aux/ci/dnf-smoke.sh` and `pacman-smoke.sh` run the
real dnf and pacman against signed repos in Fedora 44/45, AlmaLinux 10 and
Arch containers, and check that a tampered index is rejected. Dependabot
checks Go modules and Actions daily, and auto-merges its grouped minor
and patch updates once the required checks pass. Major and security
updates wait for review. govulncheck scans `main` on every push and pull
request and daily, and daily the binaries in the latest release's packages
(`.github/workflows/govulncheck.yml`); a vulnerability in the release opens
an issue, fixed by a release built with a fixed Go and fixed modules.
Tagging `vX.Y.Z` with a matching `CHANGELOG.md` section
builds the archives, `.deb`, `.rpm` (Fedora 44) and Arch package, then
creates a draft release with `SHA256SUMS.txt` and provenance attestations.
It refuses to build unless `go.mod`'s go line names the newest patch of its
Go version.
The Arch job also syncs crossdock's own repo with real pacman.

## License

crossdock is free software: you can redistribute it and/or modify it under
the terms of the GNU General Public License as published by the Free
Software Foundation, either version 3 of the License, or (at your option)
any later version. See [LICENSE](LICENSE).

SPDX-License-Identifier: GPL-3.0-or-later

