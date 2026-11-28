# g10kng

Fast, atomic, worktree/slot-based r10k replacement for Puppet environments.

Each environment is built into a fresh slot (a git worktree hardlinked from a
pristine `seed` slot, with only changed files replaced) and swapped in with an
atomic symlink rename, so puppetserver never reads a half-deployed environment.
The same binary runs per-host on puppet VMs and as a single run against a
shared RWX volume in Kubernetes.

## Usage

```
g10kng deploy [env...]   build and swap in changed environments, then gc
                         (--no-gc skips the gc)
g10kng status            show current and retired slots
g10kng gc                remove expired retired slots and failed builds
```

`--config` defaults to `/etc/puppetlabs/r10k/r10k.yaml`.

## Output

Logs go to stderr, the results table to stdout. Global flags:

| flag | effect |
|---|---|
| `--log-format text\|json` | log encoding (default `text`) |
| `-v`, `--verbose` | debug detail: fetches, module builds, every hook, full shas |
| `-q`, `--quiet` | warnings and errors only; no `deploy`/`gc` table |

A deploy where one environment's post hook fails (timestamps trimmed):

```
level=INFO msg="deploy started" sources=puppet envs=3 workers=8 module_mode=store seed_mode=hardlink
level=INFO msg="seed updated" source=puppet slot=2 prev=1 sha=cb9903b60828 took=1.15s modules_changed=1 modules=puppetlabs-stdlib@9.7.0
level=ERROR msg="hook failed" env=broken slot=2 hook=generate-types took=10ms err="exit status 1"
  | Error: Could not autoload puppet/type/widget
  |   in site/profile/lib/puppet/type/widget.rb:12
level=ERROR msg="deploy failed" env=broken slot=2 sha=4ec1982a8215 err="post hook generate-types: exit status 1"
level=INFO msg=deployed env=production slot=2 prev=1 sha=cb9903b60828 took=357ms modules_changed=1 modules=puppetlabs-stdlib@9.7.0
level=INFO msg="collected slot" env=broken slot=2 reason="failed build"
level=INFO msg="deploy finished" deployed=1 restored=0 unchanged=1 failed=1 removed=0 collected=1 took=1.664s
ENV          ACTION     SLOT  SHA
broken       failed     2     4ec1982a8215
feature      unchanged  1     13454f024ee4
production   deployed   2     cb9903b60828
seed/puppet  deployed   2     cb9903b60828
g10kng: 1 of 3 environments failed: broken
```

`prev` is the slot the swap retired. `modules_changed` counts Puppetfile
modules added, changed or removed (`-name`) against it, listing at most five.
Unchanged environments and successful hooks log only at debug; a hook running
over 30s logs at info. A failing hook's output tail follows its error line
prefixed `  | `, or is the `output` field in JSON. Shas are 12 characters
everywhere except debug. `gc` prints `TYPE NAME SLOT SHA` rows of type `slot`
or `module` (a store key).

## Configuration

Standard r10k keys (`cachedir`, `sources.<name>.remote|basedir|prefix`,
`forge.baseurl`) are honoured, with or without Ruby-symbol (`:key:`) spelling;
other r10k keys are ignored. g10kng settings live in their own block, where
unknown keys are rejected. `cachedir` defaults to `<data_dir>/.cache`.

```yaml
sources:
  puppet:
    remote: https://git.example.com/puppet.git
    basedir: /etc/puppetlabs/code/environments
g10kng:
  data_dir: /data/g10kng       # default
  retired_retention: 1h        # default; 0 also means default
  workers: 8                   # default; must be >= 1
  seed_mode: hardlink          # default; or checkout
  module_mode: store           # default; or inline
  pre_hooks: []                # run before Puppetfile modules deploy
  post_hooks:                  # run after modules, before the swap
    - name: generate-types
      command: ["/opt/puppetlabs/bin/puppet", "generate", "types",
                "--environment", "{{env}}", "--environmentpath", "{{environmentpath}}"]
      timeout: 5m              # default
  puppetserver_flush:
    enabled: false             # default
    url: https://localhost:8140
    cert: /etc/puppetlabs/puppet/ssl/certs/host.pem
    key: /etc/puppetlabs/puppet/ssl/private_keys/host.pem
    ca: /etc/puppetlabs/puppet/ssl/certs/ca.pem
```

`seed_mode: hardlink` populates each slot by hardlinking the seed slot and
rewriting only differing files; `checkout` does a full checkout of the target
sha from the cache instead (the seed is still built and kept).

`module_mode: store` builds each resolved module once into a shared,
read-only store and links it into every slot that uses it; `inline` gives
each slot its own module trees, hardlinked from the seed where unchanged.
Switching mode rebuilds every environment on the next deploy.

`cachedir` must be on the same volume as `data_dir` when `data_dir` is
shared: each slot's `.git` file holds the absolute path of its cache.

Environment links, the seed's `current` link and the hook
`{{environmentpath}}` link are relative to the link's own directory, so
`basedir` and `data_dir` should share a mounted parent (e.g. one RWX volume
holding both) for the links to keep resolving when that volume is mounted at
another path. When the two share no parent below `/` the links are absolute.
Absolute links left by older versions are still honoured and are rewritten
relative, atomically, the next time their environment is reconciled.

Remote URLs are passed to git per fetch and never written to the cache's
config.

Sources are processed in the order they are declared. Sources may share a
`basedir` only with distinct prefixes, otherwise their environment names would
collide.

Environment names are the branch with every non-word character replaced by `_`
(`benvin/foo-bar` -> `benvin_foo_bar`), prefixed with `<prefix>_` when the
source sets `prefix` (`true` uses the source name).

## Git credentials

`g10kng.credentials` supplies HTTP credentials for control repo sources and
Puppetfile git modules whose remote URL falls under `match`: scheme and
host:port must be equal, and the `match` path is a directory prefix, so
`https://github.com/IUCLabs` covers `https://github.com/IUCLabs/r.git` but
not `https://github.com/IUCLabsEvil/r.git`. The longest matching path wins.
`match` and `api_url` must be https (http only to a loopback host).
Remotes whose path holds an encoded `/` or a backslash match no rule.
A password embedded in a remote URL takes precedence over any rule; a
username alone is dropped and the matching rule applies. Credentials reach
git as an `Authorization` header through the environment, never on argv, on
disk, in metadata or in logs.

Credentialed fetches do not follow HTTP redirects, so a credentialed remote
must use its canonical URL: when a repository is renamed or moved, update
its URL in the Puppetfile or r10k sources.

```yaml
g10kng:
  credentials:
    - match: https://github.com/IUCLabs/
      github_app:
        app_id: 123456
        installation_id: 7890123        # optional; else looked up per repo
        private_key_file: /etc/puppetlabs/r10k/github-app.pem
        api_url: https://api.github.com # default; GHES: https://<host>/api/v3
    - match: https://git.example.com/
      credential_helper: ["/usr/bin/some-helper"]
```

`github_app` signs a JWT with the App key (PKCS#1 or PKCS#8 PEM, re-read on
every mint) and exchanges it for an installation token, cached in memory
and renewed 5 minutes before expiry. Tokens are requested with
`contents: read` only; a looked-up installation the mint reports as gone
is looked up once more. `credential_helper` is run with `get` per fetch,
speaking git's credential-helper protocol (`protocol`, `host`, `path` on
stdin; `username`, `password` on stdout); remotes whose host or path holds
a newline or NUL are refused.

To set up a GitHub App: create it with only the **Contents: read**
repository permission and no webhook, install it on the org with access to
the control repo and module repos, then generate a private key. On VMs,
manage the key as a Puppet file (`0400`, owned by the user running
g10kng); in Kubernetes, mount it from a Secret and point
`private_key_file` at the mount.

## Hooks

`pre_hooks` run after the checkout and before Puppetfile modules deploy,
`post_hooks` after modules; both run before metadata is written and the link
swapped. They never run in the seed. Each hook is exec'd without a shell, in
order, with the slot dir as cwd. These placeholders are expanded in every
argument and exported as `G10KNG_<NAME>`:

| placeholder | value |
|---|---|
| `{{env}}`, `{{branch}}`, `{{sha}}`, `{{source}}` | environment being built |
| `{{slot}}`, `{{slot_dir}}` | slot number and its directory |
| `{{environmentpath}}` | temp dir whose `<env>` links to the new slot |

The basedir link still names the old slot while hooks run, so tools that
resolve environments by name (`puppet generate types`) must be pointed at
`{{environmentpath}}` to write into the new slot. Unknown placeholders are
rejected at config load.

Hooks run wherever g10kng runs (host or pod), against the paths as g10kng
sees them. A hook such as `puppet generate types` must therefore run where
those paths resolve and the puppet binary exists: in Kubernetes run g10kng in
the same pod and image as puppet with the volume mounted at the same path, or
wrap the hook to translate paths.

A hook exceeding its `timeout`, or a cancelled deploy, gets SIGTERM sent to its
process group, then SIGKILL 10s later. A failing hook fails the slot: no
metadata, no swap, the old slot stays current; the last 64KiB of its output
is logged.

In `store` mode module dirs are read-only symlinks into the shared store:
hooks must not write inside modules. `puppet generate types` writes
`<env>/.resource_types`, outside every module, so it is unaffected.

Hooks must only create new files (unlink and create, never write in place):
slots share inodes with the seed slot, so an in-place edit would corrupt the
seed and sibling slots. `puppet generate types` is safe as long as
`.resource_types` is not committed to the control repo: in a fresh slot it
only creates files.

## Garbage collection

`g10kng gc`, and every `deploy` unless `--no-gc`, takes the deploy lock and
removes slots no link points at that either have no metadata (failed builds)
or were retired more than `retired_retention` ago; links are re-read before
each removal. A slot dir is renamed aside before it is deleted and its
metadata removed last, so a crash mid-gc never leaves a half-deleted slot
that could be restored; the next gc finishes the job. A module store entry
is removed once no slot metadata (current or retired, seed included) and no
metadata-less slot links it, and it was created more than
`retired_retention` ago; references are re-read right before removal and the
entry is renamed to `.gc-<key>` first. Caches get
`git worktree prune`. Env dirs and their `.last-slot` are never removed, so a
recreated branch never reuses a slot number.

## Puppetserver cache flush

With `puppetserver_flush.enabled`, once all environments are built every
swapped or removed environment gets
`DELETE <url>/puppet-admin-api/v1/environment-cache?environment=<env>` using
the client cert/key and CA given (at most `workers` in flight). A failed flush
is logged as a warning and never fails the deploy; after the first connect or
timeout error the rest of the run's flushes are skipped.

## Puppetfile modules

Each slot's `Puppetfile` is parsed without Ruby: `forge`, `moduledir` and
`mod` with `=>` or `key:` options, over multiple lines. `moduledir` must
precede every `mod`. Anything else fails the slot with the offending line.

```ruby
moduledir 'external_modules'                 # relative to the environment
mod 'puppetlabs-stdlib', '9.7.0'              # or 'puppetlabs/stdlib', :latest
mod 'bind', :git => 'https://git.example.com/bind.git', :tag => '1.0'
mod 'hiera', git: 'https://git.example.com/hiera.git',
  branch: :control_branch, default_branch: 'main'
```

Git modules take one of `:ref`, `:tag`, `:branch` or `:commit` (default: the
remote's default branch) plus `:install_path`; they are exported from a bare
cache without `.git`. Forge modules download from `forge.baseurl`, which
wins over the Puppetfile's `forge` line; a differing host logs a warning
(`forge.puppetlabs.com`, `forgeapi.puppetlabs.com` and `forgeapi.puppet.com`
count as one). Releases are cached under `<cachedir>/forge/` and must match
the sha256 (else md5) the API advertises; a release with neither, or larger
than the unpack cap, fails. A Forge module
without a version keeps the version it already has and only resolves the
latest release when new. Tarball entries escaping the module, symlinks
resolving outside it (through earlier links too), absolute paths and device
files are rejected.

Every slot records its resolved modules, and in `store` mode each module's
store key, in its metadata. In `store` mode every module path is a relative
symlink to its store entry (parent dirs such as `external_modules/` are real
dirs in the slot); the seed's links are never copied, each slot links its own
modules. In `inline` mode a module resolving the same as in the seed stays
hardlinked; changed and new ones are unlinked and deployed fresh, removed
ones deleted. Each module remote and release is
fetched at most once per run. An environment whose control sha is unchanged
is still rebuilt when a module branch, tag or `:latest` release moved.

## Layout

```
<basedir>/<env> -> <data_dir>/<env>/<N>     relative symlink, swapped atomically
<data_dir>/
  .lock                                     flock, one run per data_dir
  .cache/                                   bare git repos per source/module
  .hooks/                                   per-hook environmentpath, temporary
  .modules/<name>/<key>/                    module store entry, read-only
  .modules/<name>/.tmp-<key>-*/             entry being built
  .modules/<name>/.gc-<key>/                entry being deleted by gc
  seed/<source>/<N>/                        pristine default branch, no hooks
  seed/<source>/current -> <N>              seed's current slot, never in basedir
  <env>/<N>/                                slot (worktree + modules)
  <env>/<N>.yaml                            slot metadata, written on success
  <env>/.last-slot                          highest slot number ever allocated
  <env>/.gc-<N>/                            slot being deleted by gc
```

A slot is `git worktree add --no-checkout` from the bare cache, hardlinked
from the current seed slot, then `git read-tree --reset -u` against the seed's
index so only differing paths are unlinked and recreated. Metadata is written
only for a fully built slot; the basedir symlink is the source of truth and
metadata is reconciled to it at the start of every run and around every swap.
A branch deleted on the remote has its symlink removed and its slots retired;
a source that fails to fetch, has no branches or no default branch removes
nothing.
The env name `seed` is reserved.

A store key is `<type>-<hash>-<suffix>` under the module's sanitised name:
the hash is the first 16 hex digits of the sha256 of type, credential-free
source (git remote or Forge host), name and resolved sha or version; the
suffix (12 chars of the sha, or the version) is only for humans. An entry is
built into a `.tmp-` dir, made read-only (no write bits on files or dirs),
synced and renamed into place, so it is complete or absent; each entry is
built at most once per run and never changes afterwards. Read-only bits do
not stop root, so nothing running as root may write through a module link.

## Development

```
make pre-commit test lint build
make rpm                 # local snapshot of the release artifacts
make patch|minor|major   # draft a release and push the tag
```
