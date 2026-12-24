# Runbook — deploying `ragstack-ctl` on coconut (PR-B)

Short form: [`ctl-quickstart.md`](ctl-quickstart.md).

What this covers: getting the control-plane binary onto coconut, adopting the
four live tenants into the registry, publishing the first **gateway
generation**, and running the daemon — plus how to undo each step.

Nothing here starts, stops or touches a tenant. Gateway publication changes
one symlink and sends one `SIGHUP`; every other step writes only to
`/rag/data/ctl`, `/rag/config/ctl` and `/rag/data/tenants/registry.json`.

**Accounts.** Build and install as `wilke`. Everything that writes control-plane
state runs as `svcbvbrc` through `/rag/bin/ctl-as-svc.sh` (sudo lives in
that one wrapper; the ctl has no sudo in any code path). Until the `svcbvbrc`
hand-over (PR-E) the nginx master is owned by whoever started the proxy — see
step 6, which refuses rather than guesses.

---

## Where production code lives

Plan decision (2026-09-15): **nothing in production may reference a home
directory.** Every path production runs from is under `/rag`; a developer's
`~/Development/ragstack` is where the code is *written*, never where it
*runs from* or is *built for a deploy*. A deploy is built from **a tagged
checkout** of the release (row "build checkout" below).

> **`/rag/repos/ragstack` is frozen.** It is a pre-security checkout at
> `6d6fcf6` (`STATUS.md`), 435 commits behind `main` at `cdcf737`. Nothing is built, run
> or `make`d from it, and nothing is checked out in it.

| What | Lives at | How it gets there |
|---|---|---|
| `ragstack-ctl` binary | `/rag/bin/ragstack-ctl-<ver>` (+ `ragstack-ctl` symlink) | `make install-ctl`, built from a tagged checkout (row "build checkout") |
| daemon/wrapper scripts + snapshot helper | `/rag/bin/{ctl-daemon.sh,ctl-as-svc.sh,restore.sh,pre-reboot.sh,snapshot.sh,verify.sh,render_inventory.py}` | `make install-ops` (source: `ops/coconut/` in the repo) |
| the bare mirror | `/rag/repos/ragstack.git` | `git clone --mirror` once ([PR-D § 4](#4-the-bare-mirror-wilke--done)); `git fetch` after every push — never worked in. **Hazard:** its refspec is `+refs/*:refs/*` (`remote.origin.mirror=true`), so a fetch force-overwrites local refs from origin and a `--prune` fetch (`remote update --prune`) deletes every ref origin lacks; a bare `git push` run **inside it, or inside any worktree of it** (`/rag/repos/tenants/<name>` are `git worktree add --detach` off the mirror and share its config) pushes to GitHub as `--mirror` and can delete refs there. Keep no branches in it; never `git push` from it or its worktrees — push from a clone, with an explicit URL and refspec. |
| tenant worktrees | `/rag/repos/tenants/<name>`, checked out **from the mirror** | `tenant create` / `tenant rebase-worktree` (§ below) |
| build checkout | a fresh clone at the tag, e.g. `~/Development/worktrees/deploy-<tag>`, or `/rag/repos/tenants/<tenant>` when that tenant is already on the tag | `git clone --branch <tag> https://github.com/wilke/ragstack.git ~/Development/worktrees/deploy-<tag>` — detached at the tag, disposable; `make install-ctl install-ops` run here. Never `/rag/repos/ragstack` (frozen, above) and never a developer's working checkout |
| prepared artifacts | `/rag/data/ctl/artifacts/<tag>-<sha>/worktree` | `fleet artifact prepare --tag <ref>` |
| Python env(s) tenants run under | `/rag/envs/ragstack` (or a per-artifact env under `/rag/data/ctl/artifacts/…`) | `make install-python` / the artifact's own env |
| node (for `npm ci` / frontend builds) | `/rag/tools/node/<ver>`, `/rag/tools/node/current` symlink | `make install-node NODE_VERSION=vX.Y.Z`; `ctl.env`: `CTL_NODE_BIN=/rag/tools/node/current/bin/node`, `CTL_NPM_BIN=/rag/tools/node/current/bin/npm` (already the ctl's compiled-in defaults — `drivers/real.go`'s `defaultNodeBin`/`defaultNpmBin`) |

**Deploy sequence**, once code is reviewed and tagged:

```bash
git push https://github.com/wilke/ragstack.git refs/tags/<tag>:refs/tags/<tag>   # from wherever the tag was cut
git -C /rag/repos/ragstack.git fetch --all --tags         # the mirror picks it up (tenant worktrees come from it)
B=~/Development/worktrees/deploy-<tag>
git clone -q --branch <tag> https://github.com/wilke/ragstack.git "$B"   # a fresh checkout AT the tag
cd "$B" && git describe --tags --exact-match              # -> <tag>; `git status --short` empty
make install-ctl install-ops                              # binary + daemon/wrapper scripts + render_inventory.py onto /rag/bin
/rag/bin/ctl-daemon.sh stop && /rag/bin/ctl-daemon.sh start   # restart onto the new binary
```

`make check-ops` is install-ops's own gate (`bash -n` on the six scripts,
`ast.parse` on render_inventory.py, plus a grep that fails the build if any
of the seven references `/home/` or `~/` outside a comment) —
`install-ops` runs it first, so a file that regressed into referencing a
home directory never reaches `/rag/bin`.

The five tenant worktrees checked out under `~/Development/ragstack/.git/
worktrees/<t>` before this plan (`doctor`'s `worktree_outside_mirror`) are
moved onto the mirror with `ragstack-ctl tenant rebase-worktree <name>` — see
that command's own `--help` for what it does and does not touch. It is a
**local, direct-only** action (no daemon route): run it as the worktree's
OWNER (today, wilke), not through `ctl-as-svc.sh`.

`doctor`'s `home_path_in_production` finding (warn, never blocks an op) is
the standing check that this table stays true: it flags a registry
`data_dir`/`worktree`/`python_env`, a prepared artifact's worktree, a
`ctl.env` host-tool value, or a tenant's live API process cwd/argv[0], if any
of them is still under `/home` or starts with `~`.

---

## 0. Prerequisites

| Thing | Check | If missing |
|---|---|---|
| Go toolchain | `make go-mode` → `GO_MODE=container` (or `host`) | `make golang-sif` pulls `golang:1.23.12` (the `toolchain` line of `go/go.mod`) into `/rag/apptainer/images/golang.sif`; coconut has no Go on `PATH`, so the ctl targets build inside that image. A host toolchain still works: `GO=~/sdk/go1.23.12/bin/go`. |
| `/rag/config/ctl`, `/rag/data/ctl` | `ls -ld /rag/config/ctl /rag/data/ctl` | Step 3. |
| `coconut-proxy` change deployed | `ls -l /rag/config/proxy/conf.d/05-tenants.generated.conf` | Step 1 — do it first (see the ordering note there). |
| sudo to `svcbvbrc` from a tty | `/rag/bin/ctl-as-svc.sh version` | Ask the admin for the `(svcbvbrc) NOPASSWD: ALL` rule (it exists today). |

The root items of the ansible `coconut-host` role (linger, the
`user@<uid>` drop-in, the proxy unit, the sysctl) are **not done yet**. That is
why step 7 runs the daemon with `/rag/bin/ctl-daemon.sh` instead of
`systemctl --user`. Nothing else in this runbook depends on them.

---

## 1. Deploy the coconut-proxy change FIRST

The ctl publishes into two include paths:

```
/rag/config/proxy/conf.d/05-tenants.generated.conf
/rag/config/proxy/snippets/tenants-ui-static.generated.conf
```

Those paths have to exist in the proxy configuration: `routes.conf` includes
the static snippet and reads `$tenants_names_json` / `$tenants_json` in its
four literal lists, and `00-maps.conf` drops the three `map $tenant …` tables.
That change is on the `coconut-proxy` repo's `main` (PR #1, merged 2026-09-12 as
14baa1b):

```bash
cd ~/Development/coconut-proxy
git checkout main && git pull --ff-only
./deploy.sh --dry-run          # shows what would be copied + any deployed-tree drift
./deploy.sh                    # rsync into /rag/config/proxy, then reload (first run ever: --force)
./proxy.sh status              # same master pid, still listening on 9000/9443
curl -s localhost:9000/ragstack/tenants
```

`deploy.sh` ships a committed **bootstrap copy** of each generated include, so
the proxy loads before the ctl has ever published. Those two files arrive as
regular files; `gateway apply` takes them over and replaces each with the
symlink into `/rag/data/ctl/gateway/current/` — but only when their content is
**byte-identical to the generation being published**, i.e. the first publish is
the semantic no-op of step 6. A regular file at either path with any other
content is refused as a hand edit ("neither the generation being published nor
the one currently published"). So publish the no-op generation *before* adopting
a new tenant; if you already adopted one, move both copies aside
(`mv …generated.conf …generated.conf.bootstrap.bak-<date>`) and publish — that
is what the coconut migration of 2026-09-14 had to do.

**Order.** Deploy first, publish second — but the two are not a trap if you get
them the wrong way round. Measured on this host (2026-09-12, `nginx.sif`):
nginx does **not** reject a second `map` for a variable that already has one.
It accepts the configuration and the map loaded LAST wins, and
`conf.d/*.conf` is loaded in glob order, so `05-tenants.generated.conf` wins
over `00-maps.conf`. Publishing before the deploy therefore routes through the
generated maps (whose rows are identical today — `gateway diff` proves it) and
leaves the old tables as dead weight until the deploy removes them. What
publishing first does NOT give you is the static snippet include or the
`$tenants_json` lists in `routes.conf`: those come with the deploy.

Verified both ways with the real `nginx -t` inside `nginx.sif`, on a staged
copy of each tree:

```bash
ragstack-ctl gateway apply --dry-run                                        # deployed tree: passes
ragstack-ctl gateway apply --dry-run --proxy-dir ~/Development/coconut-proxy # branch checkout: passes
```

**Rollback:** `git checkout main && ./deploy.sh` in `~/Development/coconut-proxy`,
then `./proxy.sh reload`. Do that *after* `gateway rollback`/removing the
symlinks if a generation is already published (step 6 rollback).

---

## 2. Build off-host and install

Build from **a tagged checkout of the release being deployed** (today `/rag/repos/tenants/<tenant>` or a fresh clone at the tag; `/rag/repos/ragstack` is frozen)
(see "Where production code lives" above) — not a developer's
`~/Development/ragstack`, which is where the code is EDITED, not where a
deploy is BUILT from. Push the tag, let the mirror pick it up, then make a
fresh checkout at the tag where the build runs:

```bash
# on the machine that pushes (a dev checkout, or CI): push the tag with an
# explicit URL and refspec (never from /rag/repos/ragstack.git or one of its
# worktrees under /rag/repos/tenants/: there a bare `git push` behaves as --mirror)
git -C ~/Development/ragstack push https://github.com/wilke/ragstack.git refs/tags/<tag>:refs/tags/<tag>

# on coconut, as wilke: the mirror picks up the tag for the tenant worktrees
# (it is a clone of the same remote, fetched — never worked in — see below)
git -C /rag/repos/ragstack.git fetch --all --tags

# the build checkout: fresh, detached at the tag. NOT /rag/repos/ragstack (frozen at 6d6fcf6).
B=~/Development/worktrees/deploy-<tag>
git clone -q --branch <tag> https://github.com/wilke/ragstack.git "$B"
cd "$B" && git describe --tags --exact-match     # -> <tag>
make golang-sif        # once per toolchain bump: pulls golang:1.23.12 → /rag/apptainer/images/golang.sif (~290 MB)
make go-mode           # -> GO_MODE=container  (host `go` on PATH would win: GO_MODE=host)
make build-ctl         # go/bin/ragstack-ctl, static, -trimpath, built inside the image
make test-ctl          # race detector; must be green before installing
make install-ctl       # /rag/bin/ragstack-ctl-<ver> + symlink
make install-ops       # /rag/bin/{ctl-daemon.sh,ctl-as-svc.sh,restore.sh,pre-reboot.sh,snapshot.sh,verify.sh,render_inventory.py}, 0755
/rag/bin/ragstack-ctl version
```

The image is the exact `toolchain go1.23.12` that `go/go.mod` pins and that CI's
`actions/setup-go` reads from the same file, so a coconut build and a CI build
use the same compiler. Module and build caches live under `/rag/cache/go`, not
in the NFS home. `GO_MODE=host GO=~/sdk/go1.23.12/bin/go` builds with a host
toolchain instead; `GO_MODE=container` forces the image even when a host `go`
exists. Only *building and testing* happen in the container: the ctl binary
itself always runs on the host, because a rootless Apptainer user namespace
cannot read `/proc/<pid>/{cwd,exe,fd}` of processes outside it, and adopt,
doctor and the gateway preflight all need those.

**Rollback:** `ln -sfn ragstack-ctl-<previous> /rag/bin/ragstack-ctl`. The
versioned binaries are kept, so this is instant and needs no rebuild.

---

## 3. State and config directories (as `svcbvbrc`)

Everything that writes control-plane state goes through `ctl-as-svc.sh`, this
runbook included. A bare `sudo -u svcbvbrc …` is not equivalent: sudo on coconut
has `requiretty`, so it fails outright from a pipeline or a non-pty terminal,
and it does not set `XDG_RUNTIME_DIR` / `DBUS_SESSION_BUS_ADDRESS` (needed the
moment a step touches `systemctl --user`). The wrapper is also where the exit
status is preserved — see the note at the end of this section.

The wrapper runs `$CTL_BIN` with the arguments it is given, so pointing
`CTL_BIN` at a shell is how a one-off command runs as the service account
through the same single sudo path:

```bash
/rag/bin/ctl-as-svc.sh version              # proves the sudo path works

CTL_BIN=/bin/bash /rag/bin/ctl-as-svc.sh -c '
    mkdir -p /rag/data/ctl/{home,locks,gateway,goldens,tmp,artifacts,ui/dist,apptainer/{cache,config}} \
             /rag/config/ctl/{units,templates}
    chmod 2770 /rag/data/ctl /rag/config/ctl
    chmod 0700 /rag/data/ctl/tmp
'
```

Two of those directories are new and are not optional:

| Directory | Why |
|---|---|
| `/rag/data/ctl/tmp` (0700) | where `gateway apply` stages its throwaway copy of the proxy tree. That copy contains `tls/`, so on an account that CAN read `proxy.key` it is a readable private key; it is deliberately not in `/tmp`. |
| `/rag/data/ctl/goldens` | the four golden gateway bodies — see step 3a. |

### 3a. Install the golden bodies

`gateway apply --expect-bodies DIR` compares four responses byte-for-byte and is
PR-B's go/no-go. `DIR` must be a directory that exists **on coconut and is
readable by `svcbvbrc`**. `/rag/repos/ragstack` is frozen at `6d6fcf6`
(`STATUS.md`) and must not be used for this.

Copy the set out of the tagged checkout you built from (`$B`, step 2), once:

```bash
G=$B/go/internal/ctl/testdata/live-2026-09-10/gateway
CTL_BIN=/bin/bash /rag/bin/ctl-as-svc.sh -c "
    install -m 0644 -D -t /rag/data/ctl/goldens $G/root.json $G/tenants.json \
        $G/api-unknown-404.json $G/catchall-404.json
    ls -l /rag/data/ctl/goldens
"
# -> root.json tenants.json api-unknown-404.json catchall-404.json
```

(`$B` must be readable by `svcbvbrc` for that to work; if it is
not, `cp` the four files to `/tmp` first and install them from there.)

From here every `gateway apply` in this runbook passes
`--expect-bodies /rag/data/ctl/goldens`. Running without it is allowed and the
CLI prints a loud `--expect-bodies was NOT passed` banner in the plan, before the
confirmation prompt — that banner means the publish will not check the one thing
it exists to prove.

**Rollback:** the directories are empty at this point; `rmdir` them.

---

## 4. `ctl.env` and `ctl-secrets.env`

`ctl.env` is public (0640), `ctl-secrets.env` holds the API keys (0600). Both
follow the envfile grammar: `KEY=value`, no `export`, no `$`, no trailing
comments. The authoritative key list is `go/internal/ctl/api/env.go`; the
ansible templates (`ops/ansible/roles/ragstack-ctl/templates/`) render exactly
that set and are reconciled by a test.

Both files are **created by `svcbvbrc` itself**, with their content carried
through `ctl-as-svc.sh`'s stdin — never through a `wilke`-owned temp file that
gets `install`ed or `cp`'d into place, and never as a command-line argument
(arguments are visible to any local user via `ps`, and land in the sudo log).
A file written as `wilke` under `umask 077` is 0600 and owned by `wilke`;
`svcbvbrc` cannot read it, so installing it AS `svcbvbrc` fails outright — the
values never reach `/rag/config/ctl` at all, and this is not hypothetical: it
is exactly what the previous version of this step did, and it failed this way.

**Transport: base64 over stdin.** `ctl-as-svc.sh` runs its command on a pty
(`script -qec` — see the wrapper's own header comment for why), and stdin IS
piped through to the far side unchanged; verified on this host:
`printf 'A=1\nB=x\n' | script -qec 'cat > f' /dev/null` reproduces the input
byte-for-byte in `f`, with no CR added. (The pty's line discipline affects the
child's *output* — the typescript, which this runbook already discards to
`/dev/null` — not what the child reads from stdin.) What raw envfile content
cannot safely cross a pty as-is is: a control character (an API key can
contain one), and canonical mode's 4095-byte line cap, which silently drops
anything longer. `base64 -w76` sidesteps both — 76 fixed printable-ASCII
columns per line — and round-trips the exact original bytes back out the
other side.

```bash
# wilke-only staging dir — never /tmp/ctl.env, which any local user can see.
D=$(mktemp -d /tmp/ctl-secrets.XXXXXX)
chmod 0700 "$D"

# Mint two keys. Print them ONCE, paste them into the file, clear the scrollback.
openssl rand -hex 32     # operator key
openssl rand -hex 32     # viewer key

umask 077
cat > "$D/ctl.env" <<'EOF'
CTL_LISTEN=127.0.0.1:23990
CTL_RAG_ROOT=/rag
CTL_STATE_DIR=/rag/data/ctl
CTL_CONFIG_DIR=/rag/config/ctl
CTL_REGISTRY=/rag/data/tenants/registry.json
CTL_ADMIN_SUBJECTS='["bvbrc:<you>@patricbrc.org"]'
CTL_LOG_LEVEL=info
CTL_LOG_FORMAT=json
CTL_EXTERNAL_STORE_PORTS=6333,6343,9200
APPTAINER_CACHEDIR=/rag/data/ctl/apptainer/cache
APPTAINER_CONFIGDIR=/rag/data/ctl/apptainer/config
EOF

cat > "$D/ctl-secrets.env" <<'EOF'
CTL_API_KEYS='["<operator-key>","<viewer-key>"]'
CTL_API_KEY_ROLES='{"<operator-key>":"operator","<viewer-key>":"viewer"}'
EOF

# Install both AS svcbvbrc: svcbvbrc decodes its own stdin, writes atomically
# (tmp + mv, so a killed transfer never leaves a half-written file at the real
# path) and sets its own mode. wilke never gets write access to the installed
# path and never needs read access to svcbvbrc's copy.
# `>/dev/null` on the wrapper is LOAD-BEARING: the pty ECHOES everything it
# reads on stdin back out through script's stdout, so without it the base64 of
# your secrets is printed to the terminal — and into any scrollback, log or
# session transcript. Verified on this host 2026-09-14 (it happened). The exit
# status still comes through; verification is the separate command below.
# Incomplete on its own, though: the redirect also discards stderr from the
# base64 -d/mv/chmod chain (the child's stderr lands on the same pty stdout),
# so a failure here is a bare non-zero exit with no reason. To diagnose,
# re-run the same command WITHOUT `>/dev/null` using a dummy payload —
# never the real secrets.
base64 -w76 <"$D/ctl.env" | CTL_BIN=/bin/bash /rag/bin/ctl-as-svc.sh -c '
    umask 077
    base64 -d > /rag/config/ctl/ctl.env.tmp &&
    mv /rag/config/ctl/ctl.env.tmp /rag/config/ctl/ctl.env &&
    chmod 0640 /rag/config/ctl/ctl.env
' >/dev/null
base64 -w76 <"$D/ctl-secrets.env" | CTL_BIN=/bin/bash /rag/bin/ctl-as-svc.sh -c '
    umask 077
    base64 -d > /rag/config/ctl/ctl-secrets.env.tmp &&
    mv /rag/config/ctl/ctl-secrets.env.tmp /rag/config/ctl/ctl-secrets.env &&
    chmod 0600 /rag/config/ctl/ctl-secrets.env
' >/dev/null

# Verify WITHOUT ever printing content: ownership/mode, ACL if this host has
# one, and a line-count / key-prefix sanity check. Asserts, so a bad install
# fails this command rather than silently passing.
CTL_BIN=/bin/bash /rag/bin/ctl-as-svc.sh -c '
    set -e
    stat -c "%U:%G %a %n" /rag/config/ctl/ctl.env /rag/config/ctl/ctl-secrets.env
    if command -v getfacl >/dev/null 2>&1; then
        getfacl -p /rag/config/ctl/ctl.env /rag/config/ctl/ctl-secrets.env
    fi
    [ "$(stat -c %a /rag/config/ctl/ctl.env)" = 640 ]
    [ "$(stat -c %a /rag/config/ctl/ctl-secrets.env)" = 600 ]
    wc -l /rag/config/ctl/ctl.env /rag/config/ctl/ctl-secrets.env
    [ "$(grep -c "^CTL_" /rag/config/ctl/ctl.env)" -ge 5 ]
    [ "$(grep -c "^CTL_" /rag/config/ctl/ctl-secrets.env)" -ge 2 ]
' &&
# Remove the wilke-side copies ONLY once the verification above exited 0 —
# chained with `&&` on purpose: an install that failed partway must leave the
# only prepared copies on disk, not have them shredded out from under it.
shred -u "$D/ctl.env" "$D/ctl-secrets.env" && rmdir "$D"
```

**Optional `ctl.env` rows: where the host programs are.** The real drivers run
programs by absolute path and never search `PATH`. Each variable below is
optional; unset takes the default. Add a row only when this host differs —
coconut's node does, which is the reason these exist.

| Variable | Default | What it is |
|---|---|---|
| `CTL_SYSTEMCTL_BIN` | `/usr/bin/systemctl` | the `systemctl --user` the unit verbs run. |
| `CTL_GIT_BIN` | `/usr/bin/git` | the `git` that resolves refs and manages artifact worktrees. |
| `CTL_NODE_BIN` | `/rag/tools/node/current/bin/node` | the node that runs `vite build` for a tenant UI. |
| `CTL_NPM_BIN` | `/rag/tools/node/current/bin/npm` | the npm `fleet artifact prepare` installs an artifact's frontend with. |
| `CTL_APPTAINER_BIN` | `/usr/bin/apptainer` | the apptainer the gateway and the store drivers exec. |
| `CTL_MIRROR` | `<rag-root>/repos/ragstack.git` | the BARE mirror artifacts are prepared from. The ctl never creates it — see the root items. |
| `CTL_NPM_CACHE` | `<rag-root>/cache/npm` | the npm cache an artifact install writes through (never `~/.npm`). |
| `CTL_API_BIND_ROOTS` | `/rag/cache:rw,/scout/containers:ro,/rag/config:ro` | extra directories an apptainer instance (a server-image API, PR-F) may bind beyond the approved roots. Comma-separated `<path>[:ro\|:rw]`, a bare path is read-only; a read-only root refuses a writable bind under it. Absolute, no `..`, not `/`; a malformed value refuses the daemon's start. |
| `CTL_STORE_DATA_ROOTS` | *(unset: none)* | directories a tenant's **moved** store data may live under (`stores.qdrant.data_dir`; on coconut `/qdrant`, the store volume). Comma-separated absolute, clean paths with **no** `:ro`/`:rw` suffix — a store root is read/write by definition, and a suffix refuses the start. They become write roots of the files and instance drivers only (never git, build or proc), under the approved roots' strict rule: strictly under, never the root itself, no symlink at the leaf. `/`, relative paths, `..`, duplicates, nested roots, and any root that equals, contains or lies under an approved root or a `CTL_API_BIND_ROOTS` entry refuse the daemon's start (and a `--direct` run). A `--direct` run with the variable unset reads it out of `ctl.env`. `ctl-daemon.sh` parses `ctl.env` when the daemon **starts**: after adding or changing this row, restart the daemon (`sudo -n -u svcbvbrc /rag/bin/ctl-daemon.sh restart`, wrapped in `script -qec "…" /dev/null` for the tty). |
| `CTL_ALLOWED_ENDPOINT_HOSTS` | `127.0.0.1,::1,localhost,<hostname>` | the hosts an executable-surface URL may name (#714: `env set-surface`, `tenant create --set` under `--direct`, doctor's `endpoint_host_not_allowed`). Comma-separated host names or IP literals — no scheme, port or wildcard; a configured list REPLACES the default (list loopback again if you want it). A malformed value refuses the start. A `--direct` run with the variable unset reads it out of `ctl.env` (ctl-as-svc.sh does not load that file). On coconut: `CTL_ALLOWED_ENDPOINT_HOSTS=127.0.0.1,::1,localhost,coconut,mango.cels.anl.gov,p3.theseed.org`. |

Never `cat`, `echo` or `grep` `ctl-secrets.env` into a terminal afterwards.
`ctl-daemon.sh` PARSES both files (`KEY=VALUE`, one pair of surrounding quotes
stripped, nothing expanded — the same rule systemd's `EnvironmentFile` applies)
and prints nothing from them; a line that does not match is reported by line
NUMBER, never by content.

**Rollback:** delete both files — but know what that actually does. The daemon
does **not** refuse to start without `ctl.env`: `serve` takes its settings from
the environment, so with the file gone it binds the default
`127.0.0.1:23990`, serves the anonymous `/health`, and answers every
authenticated operation `401 auth_required` because no key is configured. It
looks up and is unusable. Stop it with `/rag/bin/ctl-daemon.sh stop` rather
than relying on it to fall over.

---

## 5. Adopt the four live tenants

Adoption runs **as wilke**, not through the wrapper: it reads every tenant's
`tenant.env` (0600, wilke-owned) to classify keys and fingerprint secrets, which
svcbvbrc cannot do until the handover (PR-E). The registry it writes is
`0660 wilke:cels`, which is all the daemon needs to read it. `adopt-all
--commit` also rewrites `manifest.tsv` itself, at `0664`, every time it runs.

Rehearse against a scratch registry first — `--preview` writes nothing at all:

```bash
/rag/bin/ragstack-ctl adopt-all --preview --registry /tmp/preview.json
/rag/bin/ragstack-ctl adopt-all --commit  --registry /tmp/preview.json
# --commit writes the registry file named above AND its sibling projection,
# which is always called manifest.tsv — so /tmp/manifest.tsv, not
# /tmp/preview.tsv.
diff <(cut -f1-8 /tmp/manifest.tsv) /rag/data/tenants/manifest.tsv    # projection identical

/rag/bin/ragstack-ctl adopt-all --commit           # the real registry
/rag/bin/ragstack-ctl doctor
```

**This commit is the point of no return for `new-tenant.sh`:** from here the
registry is the allocator, and `apptainer/new-tenant.sh` refuses to allocate a
port block (PR-A added that `die`). Allocation happens through the ctl.

**Rollback:** `rm /rag/data/tenants/registry.json` (and `registry.json.lock`,
`.generation`). `manifest.tsv` is untouched by a rollback — it was reconciled,
not rewritten — and `new-tenant.sh` allocates again as soon as the registry is
gone.

### The relational store in the registry (`stores.postgres`)

Every tenant row carries `stores.postgres`, the ACL / job / collection store,
in one of the three shapes `new-tenant.sh` provisions and records in
`config/provision.env` as `TENANT_STORE_KIND`:

| `kind` | provisioned by | row |
|---|---|---|
| `sqlite` | the default (no `--postgres`) | `ownership: exclusive`; `url`/`port`/`instance`/`sif`/`data_dir` all null — the state is files under `<data_dir>/state`. |
| `local` | `--postgres local` | a dedicated apptainer instance `postgres-<name>` from `postgres.sif`, bound to 127.0.0.1 on the block's **+5** port (`ports.pg`), data at rest under `<data_dir>/postgres`. `ownership: exclusive`. |
| `external` | `--postgres <admin-dsn>` | a database and role in a server somebody else runs. `ownership: external`, `url` names the server, and nothing else is claimed. |

`url` is **host and port only** (`postgresql://<host>:<port>`) — the schema's
pattern refuses a userinfo, a database name and a query string. The three DSNs
the tenant actually connects with (`USER_STORE_DSN`, `JOB_STORE_DSN`,
`COLLECTION_STORE_DSN`) carry a password and stay `secret_refs` entries, name
and file only, like every other secret-class key.

Only `kind: local` binds the +5 port, so only there does `doctor` treat a
listener on it as the tenant's own; a listener on the +5 port of a `sqlite` or
`external` tenant is still an `unexpected_listener`. A `local` tenant that is
`active` with nothing on that port raises `postgres_not_listening` (warn) —
its user, job and collection stores are all in that server.

**A registry written before this field existed** (anything committed before
2026-09-14) has no `postgres` member. It still loads: the missing row is
filled with the `sqlite` default rather than refusing the file, because
refusing it would take the whole control plane down on a binary upgrade. That
default is wrong for a `--postgres local` tenant, and the symptom is exactly
the `unexpected_listener` warning on its +5 port that `doctor` was already
raising. The fix is to re-adopt — `adopt-all --preview` shows the `postgres`
line per tenant, `--commit` records it — after which the warning clears.

### Where a tenant's qdrant keeps its data (`stores.qdrant.data_dir`)

By default a tenant's own qdrant keeps `storage/` and `snapshots/` under
`<data_dir>/qdrant`. An **exclusive** qdrant row may name another HOST
directory in the optional `stores.qdrant.data_dir`; every path the ctl
derives for that store — the unit's binds, `up.sh` (`QDIR`), backups,
`--confirm-stores`, `fleet` disk usage, `doctor` — then uses it, and
`ops/coconut/restore.sh` binds it too. Absent means the default, and the
default is spelled only by absence: the contract refuses a row that names
`<data_dir>/qdrant` explicitly, a path that equals or contains the row's
`data_dir`, and (fleet-wide) two rows sharing one dir or one row's dir nested
under another tenant's `data_dir` or qdrant dir. A row without the field
serialises byte-identically, so an older daemon still reads the registry.

The contract also refuses a dir under `<data_dir>/qdrant`, and a dir that is
inside **or contains** a directory the row's own layout owns: the provisioned
dirs (`elasticsearch/data`, `state`, `postgres/data`, …), `logs/`, `ui/dist`,
and the store parents `elasticsearch/`, `postgres/`, `ui/` — so
`<data_dir>/elasticsearch` and `<data_dir>/postgres/x` are both refused. A
sibling such as `<data_dir>/qdrant-b` is legal.

**Setting it.** `ragstack-ctl tenant set-store-dir <name> --store qdrant --dir <dir>` (or `--clear` to go back to `<data_dir>/qdrant`) writes the field and `restart_pending`, CLI-only and `--direct` only; it refuses unless the qdrant is exclusive and stopped and the dir holds `storage/` + `snapshots/` on a mounted volume under the roots below — the procedure with rollback is [qdrant-data-dir.md](qdrant-data-dir.md). Set it
only after **every** ctl binary on the host — the daemon, the CLI, and anything
cron runs — is a build that knows the field: an older binary refuses a
registry carrying an unknown member, which would take the whole control plane
down. `ragstack-ctl registry validate` (read-only: it loads the file the way
every reader does and writes nothing) checks the registry with the binary you
run it as.

**Where the dir may be (PR2).** A row's `stores.qdrant.data_dir` is honoured
only when it is **strictly under** a `CTL_STORE_DATA_ROOTS` entry (see the
`ctl.env` table above) or strictly under the row's own `data_dir`. Anything
else — under another ctl root (backups, repos, state), a home directory, the
store root itself — is refused: `tenant start`/`restart` (both supervisors)
and a backup that takes store snapshots refuse at plan time, before the fence.
`doctor` reports `qdrant_data_dir_outside_roots` as a **warn**, raised to an
error (red) for `start`, `restart` and `backup` only — so `stop` and the
repair ops stay possible on that tenant.

Ways out of a row that is outside every root:

- add the volume to `CTL_STORE_DATA_ROOTS` in `ctl.env`. The daemon needs a
  restart to see it; a `--direct` run re-reads `ctl.env` on **every** call,
  so a one-off `ops/coconut/ctl-as-svc.sh <verb> … --direct` works at once
  without restarting the daemon;
- or hand-edit the row back (remove `stores.qdrant.data_dir`, after moving
  the store back) and check it with `ragstack-ctl registry validate`;
- or, to stop a qdrant by hand, **as svcbvbrc** (the `ctl-as-svc.sh` sudo
  pattern): `APPTAINER_CONFIGDIR=/rag/data/ctl/apptainer/config apptainer
  instance stop qdrant-<manifest_name>` — the ctl's instances are registered
  under its own config dir, and without it the stop looks in an empty
  registry and reports nothing to stop. (`tenant stop` itself is not blocked
  by this finding.)

`CTL_STORE_DATA_ROOTS` itself is checked by `doctor` with the same code the
daemon refuses its start with: `store_data_roots_invalid` (error) for a value
that does not parse or overlaps an approved or bind root — compared both as
written and as resolved on disk, so `/qdrant -> /rag/data/tenants/x` is
refused while `/qdrant -> /mnt/vol` is fine. `ctl.env` on coconut is
`svcbvbrc:cels 0640`; an account that cannot read it does not silently see
"no store roots": a `--direct` run refuses with "could not read …/ctl.env",
`doctor` raises `store_data_roots_unreadable` (warn), and `fleet grant` names
the file when it refuses a store path. An absent `ctl.env` still means none.

A moved tenant whose store volume vanished (`qdrant_data_dir_root_not_mounted`)
or whose dir chain holds a symlink (`qdrant_data_dir_symlink`) is still
stoppable: `stop` tolerates both, without `--force-with-doctor-diff`; they stay
errors for every other op.

**No symlink below a store root.** Nothing between a store root and a
store's files may be a symlink: the files and instance drivers refuse a path
under a store root that crosses one (and a path elsewhere that resolves INTO a
store root), the pre-start check walks every component from the store root (or
the row's `data_dir`) down to the dir, and `doctor` raises
`qdrant_data_dir_symlink` (error) for a link anywhere on that chain. The store
root itself may be a symlink (`/qdrant -> /mnt/vol`): the mount check resolves
it first, so the volume's mount is what is checked. A store root that really
is on the root filesystem is still refused.

Whoever can write a store root can plant such a link (`ln -s
/rag/data/tenants/<victim> /qdrant/tenants`). `doctor` raises
`store_data_root_writable` (warn) for a store root its group or everybody may
write, whether or not a row uses it yet, and for any existing directory
between a store root and a row's moved dir (e.g. `/qdrant/tenants`). Host fact (2026-11-10): `/qdrant` is
`2775 svcbvbrc:cels` — writable by every one of the ~1869 cels members.
**Before any move, tighten it.**

For `/qdrant` on coconut, in order:

1. As svcbvbrc (via the `ctl-as-svc.sh` sudo pattern), create the layout the
   ctl will use — `/qdrant/tenants/<manifest_name>` per tenant and
   `/qdrant/shared/…` for the shared stores — then tighten the volume root to
   `2750` (or `0755`) so no other account can create entries in it. Do not
   leave a cels-writable root.
2. Add `CTL_STORE_DATA_ROOTS=/qdrant` to `/rag/config/ctl/ctl.env` (hand-edited
   on coconut, as svcbvbrc) and restart the daemon. A malformed or
   overlapping value refuses the daemon's start and says which entry is
   wrong.
3. svcbvbrc OWNS `/qdrant`, so it needs no grant to write there. `fleet grant`
   is for giving ANOTHER account access, and it must be run by the path's
   owner — here svcbvbrc, through `ctl-as-svc.sh`:
   `ops/coconut/ctl-as-svc.sh fleet grant --user wilke --roots /qdrant/tenants/<name>`.
   `--roots` accepts a path under the rag root, or one that equals or is
   under a store data root read from the environment or `<ctl config
   dir>/ctl.env`; anything else is a usage error (and an unreadable
   `ctl.env` is reported as such). The grant writes the named entry and a
   DEFAULT ACL that also names the directory's owner. When the owner is the
   granted account the owner entry adds nothing — so without such a grant,
   wilke has **no** access to the files svcbvbrc creates under `/qdrant`.
   Grant per tenant dir rather than making the root group-writable.
4. Move the store and repoint the row with `tenant set-store-dir`
   ([qdrant-data-dir.md](qdrant-data-dir.md)).

**Before a start (instance supervisor).** For a row whose qdrant dir is off the
default layout, the start step checks — before the instance is run, and
starting nothing on failure — that every component from the store root (or the
row's `data_dir`) down to the dir, and `storage/` and `snapshots/`, exist, are
directories and are not symlinks, and, for a dir outside `/rag`, that the
deepest mount holding it (resolved through a symlinked store root) is not `/`
(the store volume is mounted). A dir under the row's `data_dir` is on /rag's
mount and skips the mount check.

The settings surface (`env set-surface`, `create --set`) denies every row's
`stores.qdrant.data_dir` and every store data root, as it denies the ctl's own
dirs and other tenants' data dirs: no `*_STORE_PATH` may point into, or
contain, a store tree.

The qdrant unit keeps its single `ConditionPathIsMountPoint=/rag` and its
`ConditionPathIsDirectory=<dir>/storage`; no mount condition is emitted for
the moved dir's own filesystem. Instead `doctor` raises
`qdrant_data_dir_root_not_mounted` (error) when the dir is outside `/rag` and
the deepest mount holding it is the root filesystem, and the instance
supervisor refuses the start on the same fact. Other findings:
`qdrant_data_dir_outside_roots` (warn; red for start/restart/backup, above),
`qdrant_data_dir_missing` (no `<dir>/storage`; red for start/restart),
`qdrant_data_dir_symlink` (error, anywhere below the store root),
`store_data_roots_invalid` (error), `store_data_root_writable` (warn),
and, on a re-adoption whose qdrant leg is no longer exclusive,
`qdrant_data_dir_dropped` (warn: the field is not carried over and the dir is
no longer named).

`tenant decommission` **refuses** a row that sets the field (the quarantine
renames the data tree and would strand the moved dir); move the store back
and remove the field first. Supporting it is a later PR.

**restore.sh and a tenant's own `bin/up.sh`.** `restore.sh` starts a moved
qdrant from the row (`$qdir/storage`, `$qdir/snapshots`) and refuses it unless
the path is clean (no `..`) and the dir and its `storage/` are real directories
(not symlinks). The postgres leg of a `--postgres local` tenant is started
through the tenant's `bin/up.sh`, because that script holds the generated
password — and the same script starts qdrant too. On a row with
`stores.qdrant.data_dir`, `restore.sh` runs that up.sh **only if it is the one
rendered for the row's current dir**: the line `QDIR="<data_dir>"` and both
`"$QDIR/storage:/qdrant/storage"` / `"$QDIR/snapshots:/qdrant/snapshots"` binds,
byte-for-byte. Any other up.sh (the provision-time `$TDIR/qdrant` one, a
literal path, one left from an earlier move) is refused: postgres is reported
NOT started and the run exits nonzero, because run blindly it would bring
qdrant up on the wrong, possibly empty, directory.

To regenerate it: `ragstack-ctl render up-sh <name> --store postgres-local >
up.sh.new`. The CLI never has the tenant's secrets, so it renders
`POSTGRES_PASSWORD=<GENERATED:PG_PASSWORD>`: splice the real value back from
the old up.sh, then replace it keeping the old file's mode and owner. Do **not** re-run
`new-tenant.sh` — it writes `$TDIR/qdrant` back.

The SHARED qdrant (:6333) and qdrant2 (:6343) dirs are `restore.sh`'s:
`SHARED_QDRANT_DIR` / `SHARED_QDRANT2_DIR` from the environment, else from the
optional `/rag/config/stores.env` (KEY=VALUE, parsed — never sourced), else
`/rag/data/qdrant` and `/rag/data/qdrant2`. `stores.env` must be a regular
readable file owned by the account running `restore.sh` (or root) and not
group- or world-writable; anything else that exists at that path, a malformed
line, or a value that is not a plain absolute path stops the run (exit 2). An
absent file means the defaults.

### Where a tenant's own stores listen (`stores.bind`)

Advisory: GHSA-w4w3-v9g6-hx87. The rules:

- A tenant's **own** (exclusive) qdrant and elasticsearch listen on
  **loopback** unless its row says otherwise. Every launch description renders
  it the same way — the units, the instance supervisor, `render up-sh`,
  `ops/coconut/restore.sh` and `apptainer/new-tenant.sh`:
  qdrant gets `QDRANT__SERVICE__HOST=127.0.0.1` (its HTTP and gRPC listeners),
  elasticsearch gets `-Enetwork.host=_local_` (its HTTP and transport listeners,
  on 127.0.0.1 and ::1). A local postgres already binds 127.0.0.1.
- `stores.bind` in the row is the choice: absent (the default, and how
  every existing row reads) means `loopback`; `all` means every interface
  (0.0.0.0). Change it with
  `ragstack-ctl tenant set-store-bind <t> loopback|all` (CLI-only, registry
  only, sets `restart_pending`). A row with `stores.bind` is refused by an
  older ctl binary, so set `all` only once every ctl on the host knows the
  field.
- The SHARED stores (:6333, :6343, :9200) are not a tenant's and are not
  changed by this.
- Every client of a tenant store on this host connects to
  `http://localhost:<port>` or `127.0.0.1` (the registry's store URLs are
  loopback by contract), and all of those keep working on loopback. A client
  on another host does not: find one before restarting (step 1 below).
- **Installing the ctl restarts nothing.** A running store keeps its address
  until it is next started: `tenant start|restart`, the zombie heal inside a
  start step, `fleet start --all` at boot (it starts only what is not
  running), or systemd's `Restart=on-failure` for a systemd-supervised unit.
  After the next host reboot every tenant's own stores come back on loopback.
- `ragstack-ctl doctor <t>` raises `store_listens_non_loopback` (warn, blocks
  no op) for an own store whose listener is not loopback while the row says
  `loopback`. It reads the kernel's socket table and does not contact the
  store.

Rolling one tenant (`<t>`; its ports are in `tenant show <t>`: qdrant http +1,
grpc +2, es http +3, transport +4 of the block base):

```bash
# 0. which of its stores still listen on a non-loopback address
ops/coconut/ctl-as-svc.sh doctor <t>        # store_listens_non_loopback rows
ss -ltnH '( sport = :<qhttp> or sport = :<qgrpc> or sport = :<eshttp> or sport = :<estransport> )'

# 1. no peer may come from another host (every peer address must be 127.0.0.1 / ::1)
ss -tnH state established '( sport = :<qhttp> or sport = :<qgrpc> or sport = :<eshttp> )'

# 2. restart the two store legs; the API answers 503 for the store while it is down
ops/coconut/ctl-as-svc.sh tenant restart <t> --only qdrant,es --dry-run
ops/coconut/ctl-as-svc.sh tenant restart <t> --only qdrant,es

# 3. verify: 127.0.0.1:<port> (and [::1]:<port> for es) only — no 0.0.0.0, *, or [::]
ss -ltnH '( sport = :<qhttp> or sport = :<qgrpc> or sport = :<eshttp> or sport = :<estransport> )'
ops/coconut/ctl-as-svc.sh doctor <t>        # no store_listens_non_loopback
curl -fsS http://localhost:<qhttp>/readyz && curl -fsS "http://localhost:<eshttp>/_cluster/health?wait_for_status=yellow&timeout=30s"
```

A tenant that is still hand-started (`supervisor: manual`) gets the bind at
its next `restore.sh --tenant <t> --only stores` start of a stopped store.
To go back for one tenant: `tenant set-store-bind <t> all`, then step 2.

---

## 6. Publish the first gateway generation

```bash
# a) the diff must be a SEMANTIC NO-OP: the generated maps route exactly what
#    the hand-written ones route today.
/rag/bin/ctl-as-svc.sh gateway diff
#    -> semantic_noop: true

# b) the dry run stages a temp copy of /rag/config/proxy with the generation's
#    two files in place and runs the REAL nginx -t inside nginx.sif.
#    It switches nothing and signals nothing, and writes nothing outside the
#    throwaway staging dir (not even a generation dir or txn.json).
#    Run as an account that cannot read tls/proxy.key it reports substituting a
#    throwaway self-signed pair IN THE STAGED COPY — otherwise nginx -t would
#    fail on file ownership rather than on the change under test.
/rag/bin/ctl-as-svc.sh gateway apply --dry-run

# c) publish. The four golden bodies are compared byte-for-byte: this is
#    PR-B's go/no-go. The directory is the one installed in step 3a.
/rag/bin/ctl-as-svc.sh gateway apply --expect-bodies /rag/data/ctl/goldens

/rag/bin/ctl-as-svc.sh gateway status
ls -l /rag/config/proxy/conf.d/05-tenants.generated.conf   # -> …/gateway/current/…
/rag/bin/verify.sh <snapshot>                           # ALL GOOD
```

`apply` runs, in this order:

1. render the next generation;
2. **verify the nginx master's `/proc` identity** — it exists, it is nginx, it
   is owned by this account. This happens *before* anything is written, so a
   proxy owned by someone else is refused (exit 3) with nothing on disk touched;
3. write `gen-<N>`;
4. stage a throwaway copy of the proxy tree under `/rag/data/ctl/tmp` and run
   the real `nginx -t` against it;
5. record the current state of both include paths in `txn.json`, then switch the
   `current` symlink;
6. `SIGHUP`, then **confirm the master took it**: the worker set must change and
   `run/logs/error.log` must carry no `[emerg]`/`[alert]` written after the
   signal. nginx answers a configuration it cannot use by logging `[emerg]` and
   keeping the old one — the signal itself always "succeeds";
7. probe from the desired state (tenant list, per-tenant health, the four
   bodies);
8. `txn.json: verified`, record the generation as verified, prune to the last
   five.

A failure at 1–4 leaves `current` untouched (`txn.json: failed`). A failure at
5–7 **reverts**: `current` goes back to the previous generation, both include
paths are restored to the content they had before the switch, and the master is
HUPed again (`txn.json: reverted`).

What a revert never does is leave an include *missing*. `routes.conf` includes
the static snippet and `10-gateway.conf` reads `$tenant_api`, so a missing
include or a symlink into a deleted `current` is an nginx that will not start at
its next reload. Concretely, on a failed **first** publish:

* a path that was a coconut-proxy bootstrap copy gets those exact bytes written
  back, as a regular file;
* a path that did not exist at all gets the just-rendered generation's bytes
  written there as a **regular file**, and the result says so in its warnings.
  A configuration nobody verified but that loads beats a gateway that cannot
  start; remove it by hand or re-run `gateway apply` once the cause is fixed.

Only one `apply`, `rollback` or `repair` can run at a time — they take an
exclusive `flock` on `/rag/data/ctl/gateway/.lock` for their whole duration, and
a second one is refused immediately (exit 3) rather than queued.

If the reload is refused with *"nginx master is owned by uid N; run as that
account"*, the proxy is running as someone else (today: `wilke`). Either run
the apply as that account (`CTL_USER=wilke /rag/bin/ctl-as-svc.sh …`, or
just `/rag/bin/ragstack-ctl gateway apply` as `wilke`) or restart the proxy
under `svcbvbrc` first. The ctl will not signal a process it does not own.

**Rollback (in order of preference):**

1. `/rag/bin/ctl-as-svc.sh gateway rollback` — stages the target generation
   and runs `nginx -t` on it, repoints `current`, HUPs, confirms the reload, and
   probes the gateway against **the target generation's own** tenant list (not
   today's registry: an old generation routes what it routed). On any failure
   after its switch it goes back to the generation it started from.
   Refused (exit 3) when there is no previous generation, when the target is not
   on disk, or when the target never reached `verified` — a generation that was
   published and reverted is on disk and was never a state this host served.
2. First publish, nothing to roll back to: remove the two symlinks, restore the
   bootstrap copies from the proxy repo, reload.
   ```bash
   CTL_BIN=/bin/rm /rag/bin/ctl-as-svc.sh \
       /rag/config/proxy/conf.d/05-tenants.generated.conf \
       /rag/config/proxy/snippets/tenants-ui-static.generated.conf
   cd ~/Development/coconut-proxy && ./deploy.sh && ./proxy.sh reload
   ```
3. Whole gateway change: back to the hand-written maps.
   **Remove the two symlinks FIRST, before the deploy** — the order matters and
   is not obvious:
   ```bash
   CTL_BIN=/bin/rm /rag/bin/ctl-as-svc.sh \
       /rag/config/proxy/conf.d/05-tenants.generated.conf \
       /rag/config/proxy/snippets/tenants-ui-static.generated.conf
   cd ~/Development/coconut-proxy && git checkout main && ./deploy.sh && ./proxy.sh reload
   ```
   `deploy.sh` rsyncs the tracked files in; it does not delete a file that is no
   longer tracked. So a `main` that has no `05-tenants.generated.conf` leaves the
   ctl's symlink exactly where it is — and `conf.d/*.conf` loads in glob order,
   so `05-…` still wins over the `00-maps.conf` the deploy just restored. You
   would have "rolled back" to a tree still routed by the generated maps, with
   nothing on screen saying so. Removing the symlinks first makes the deploy the
   only source of routing again.

If a publish is interrupted (a killed shell, a reboot), `gateway status` reports
`txn_state: incomplete`. It does **not** fix anything: `status` is a read — it
is a viewer operation, and it used to move `current` from a dashboard poll, with
no lock, possibly while somebody's `apply` was mid-flight. Putting the pointer
back on the last verified generation is `gateway repair`, which takes the lock
and which an operator runs:

```bash
/rag/bin/ctl-as-svc.sh gateway repair    # moves `current`, acknowledges the txn
/rag/config/proxy/proxy.sh reload           # repair does NOT signal; this is what makes it live
```

`repair` deliberately sends no signal — it only makes the pointer honest — and
prints the reload command to run after it. The running workers keep serving the
old configuration until that reload.

---

## 7. Run the daemon

Root has not installed the linger + `user@<uid>` drop-in yet, so the user unit
cannot start at boot. Until then:

```bash
/rag/bin/ctl-daemon.sh start
/rag/bin/ctl-daemon.sh status          # pid + GET /health
curl -s -H "X-API-Key: <operator-key>" localhost:23990/v1/gateway | head -c 400
tail -f /rag/data/ctl/ctl.log
```

`start` sets the same `umask 0002`, `HOME=/rag/data/ctl/home` and working
directory the user unit does, and the daemon writes its own pidfile
(`serve --pidfile`) once it is listening — so the pidfile's existence means
"up", and `stop` only signals a process that is this binary running `serve`. An
in-flight `ragstack-ctl gateway apply` is never mistaken for the daemon.

The daemon binds loopback only. It is reachable from outside exclusively
through the gateway's `/ragstack/admin/api/` mount, which is added by the
generated static snippet **only when the registry says
`ctl.gateway_enabled: true`** — it is `false` today, so PR-B publishes no admin
mount at all.

Once root has done its part, switch to the supervised form:

```bash
CTL_BIN=/usr/bin/install /rag/bin/ctl-as-svc.sh -m 0644 \
    ops/systemd/ragstack-ctl.service /rag/config/ctl/units/
/rag/bin/ctl-daemon.sh stop
CTL_BIN=/bin/systemctl /rag/bin/ctl-as-svc.sh --user daemon-reload
CTL_BIN=/bin/systemctl /rag/bin/ctl-as-svc.sh --user enable --now ragstack-ctl.service
```

(The `systemctl --user` calls are exactly why `ctl-as-svc.sh` exports
`XDG_RUNTIME_DIR` and `DBUS_SESSION_BUS_ADDRESS`: a plain `sudo -u` session has
neither, and systemd answers "Failed to connect to bus", which reads like a
broken systemd rather than a missing variable.)

**Rollback:** `/rag/bin/ctl-daemon.sh stop` — it signals only a process whose
executable is this binary and whose `argv[1]` is `serve`; never `pkill`, and
never a pid that merely has "ragstack-ctl" somewhere in its command line.
Nothing else depends on the daemon: every CLI verb works without it.

### Job engine unavailable (#716)

Symptom: `GET /health` answers `"engine": "unavailable"`, every mutation is
refused with 409 `refused`, reads keep working, and `ctl.log` has

```
job engine unavailable; … err="job store /rag/data/ctl/jobs.db: jobs: migrating: attempt to write a readonly database (8)"
```

The usual cause: **some other account opened `jobs.db` with SQLite**
(`sqlite3`, a python one-liner, a diagnostic agent "just reading"). SQLite in
WAL mode leaves its own `jobs.db-shm`/`jobs.db-wal` beside the database, owned
by that account; the daemon (`svcbvbrc`) cannot write them, so it cannot open
its own store read-write. `--direct` cannot cause this — it refuses another
account's state dir before opening anything (`api.CheckStateDirOwnership`) —
and nothing in the ctl can stop a foreign SQLite client. On 2026-10-09 the
pair was `jobs.db-shm` 32 KiB + `jobs.db-wal` 0 B, `wilke:cels 0644`.

The daemon says so itself: when a sidecar's owner differs from its own uid,
the WARN line carries `sidecars="…jobs.db-shm owned by wilke (uid …, 32768
bytes); … Recovery: …"` (so does the operator-only 409), `/health` says
only "foreign-owned SQLite sidecar(s)" in `engine_detail` (it is anonymous:
no account, uid, size or path), and `ragstack-ctl doctor` raises `job_engine_unavailable`
with the files, owner, sizes and recovery.

Recovery:

```bash
ls -ln /rag/data/ctl/jobs.db*                  # who owns the sidecars, and is the -wal empty?
fuser /rag/data/ctl/jobs.db* 2>&1              # nothing but the daemon may hold them (it does not, here)
# WAL is 0 bytes: remove both, AS THE ACCOUNT THAT OWNS THEM (e.g. wilke)
rm /rag/data/ctl/jobs.db-shm /rag/data/ctl/jobs.db-wal
# WAL is NOT empty: it holds committed transactions — copy it aside first
d=~/jobs-sidecars-$(date +%s) && mkdir -p "$d" && cp -p /rag/data/ctl/jobs.db-shm /rag/data/ctl/jobs.db-wal "$d"/ \
  && rm /rag/data/ctl/jobs.db-shm /rag/data/ctl/jobs.db-wal
# alternative that keeps everything: as the owner, chmod g+w /rag/data/ctl/jobs.db-*
curl -s localhost:23990/health | jq '.engine, .engine_detail'
```

**No restart is needed.** Since #716 the daemon retries opening the store
indefinitely (logging every attempt up to the 9th, then one line saying it now
retries every 2m0s, then only when the error changes or every 30 attempts) and
opens the mutation surface the moment the store is writable. Never delete a
`-wal` the daemon has open; here it has none open, because it never opened
the store.

**The rule: never open `jobs.db` with `sqlite3`/python as any account but
the daemon's** — not even "read-only" (a read-only open still creates the
sidecars). The sanctioned reads are:

```bash
ragstack-ctl job list [--tenant T] [--state S] [--limit N]
ragstack-ctl job show <id>
ragstack-ctl audit list [--tenant T] [--since 2026-10-09T09:00:00-05:00] [--limit N]   # operator key; args redacted
```

---

### Running the conformance suite against the deployed daemon

The daemon's production rate limiter counts credential-less failures in one
shared `anon` bucket (20 per minute, then 429). The black-box suite
`conformance/ctl` deliberately sends more anonymous failures than that, so a
run against a real-driver daemon answers 429 where the contract says 401 and
nine tests fail. That is the limiter working, not a defect. For a verification
run, start a **second** daemon on another loopback port with the limiter
disabled and point the suite at it — never relax the limiter on the daemon
the gateway routes to:

```bash
CTL_RATE_LIMIT_PER_CREDENTIAL=-1 /rag/bin/ragstack-ctl serve --listen 127.0.0.1:23998 &
RAGSTACK_CTL_URL=http://127.0.0.1:23998 RAGSTACK_CTL_API_KEY=<operator> \
RAGSTACK_CTL_API_KEY_VIEWER=<viewer> pytest -q conformance/ctl
```

Expected: everything passes except the unlisted-bearer case, which needs the
fixture key server that only `--fake-drivers` provides, and — until the job
engine is wired — the engine-gated half of `conformance/ctl/test_ops.py`. That
half skips with a reason naming the probe it made: on a daemon whose engine
did not build, every mutation answers `409 refused` with "not wired" in the
detail, and the suite says so rather than asserting against a surface that
performs nothing. The authorization, envelope-validation and viewer-reduction
tests in that module run either way. Verified 2026-09-12 on coconut over a
scratch registry adopted from the four live tenants: 105 passed, 2 skipped.

## PR-D: root items and the boot rehearsal

PR-D is the release in which the control plane stops planning and starts
running: `tenant create`, `backup --fence`, `restore --as`, `decommission` and
`selftest` all touch the host. Four things have to be true on coconut before
they can, and three of them are **root** items this runbook cannot do for you.
The fourth — the mirror — is a `wilke` item, and it is already done.

Nothing below changes a tenant. Every step is either a root action on the
`svcbvbrc` account or a read.

### 1. Linger for `svcbvbrc` (root)

```bash
sudo loginctl enable-linger svcbvbrc
ls -l /var/lib/systemd/linger/svcbvbrc     # the file IS the state
```

Without it there is no `user@10078.service` unless somebody is logged in as
`svcbvbrc`, so `systemctl --user` fails with "Failed to connect to bus" and
**nothing comes back after a reboot**. This is why PR-D's acceptance runs as
`wilke` through `--direct`: same engine, same flock files, a user manager that
exists. The daemon path needs this.

The ansible `coconut-host` role does it (`--tags root -K`, section 2).

### 2. The `user@10078.service.d` drop-in (root)

```ini
# /etc/systemd/system/user@10078.service.d/ragstack.conf
[Unit]
RequiresMountsFor=/rag
After=remote-fs.target network-online.target
[Service]
Environment=SYSTEMD_UNIT_PATH=/rag/config/ctl/units:
```

```bash
sudo systemctl daemon-reload
sudo systemctl restart user@10078.service     # ONLY PID 1 re-reads this file
sudo -u svcbvbrc XDG_RUNTIME_DIR=/run/user/10078 systemctl --user show -p UnitPath --value
```

Two facts, both load-bearing:

* **`RequiresMountsFor=/rag`** — every rendered unit carries
  `ConditionPathIsMountPoint=/rag`. A manager that starts before `/rag` is
  mounted finds the condition false, *skips* each unit, and exits 0. Nothing
  fails; the tenants are simply not there.
* **`SYSTEMD_UNIT_PATH=/rag/config/ctl/units:`** (the trailing colon keeps the
  default search path) — the ctl writes units into its own config tree, which
  the manager does not search. Until the drop-in is in effect the ctl works
  around it by `systemctl --user link`-ing each rendered unit, which is
  idempotent and harmless but leaves the manager's view depending on a link
  somebody could remove.

`SYSTEMD_UNIT_PATH` is a *process* environment variable of the manager, so a
`daemon-reload` does not pick it up — only a restart of `user@10078.service`
does. The ansible role asserts the variable actually reached the manager
rather than trusting that the file was written.

The ansible `coconut-host` role writes it (`--tags root -K`, section 3).

### 3. The ops group — the outstanding decision (root)

There is no `ragops` group on coconut. Everything is group **`cels`, with 1869
members**. And:

```
drwxr-xr-x  wilke  cels   /rag/data/tenants
drwxr-xr-x  wilke  cels   /rag/repos/tenants
-rw-rw----  wilke  cels   /rag/data/tenants/registry.json
```

Both tenant roots are **`wilke` 755**, so the `svcbvbrc` daemon **cannot create
a tenant**: `tenant create` makes `<data_dir>` and `<worktree>` under them, and
svcbvbrc may not write either. That is the whole of the gap — the ctl itself is
ready.

The ctl will not work around it. It never `chmod`s a parent it did not create
(the `Files.MkdirAll` contract says so in as many words), because "fixing" the
mode of a directory shared with 1869 accounts is not a repair, it is a change
nobody asked for. New tenant trees the ctl creates are 2770 with the setgid bit
so the group is inherited; the parents are somebody's to decide.

**The decision, stated plainly:** a small group has to own
`/rag/data/tenants` and `/rag/repos/tenants` — say `ragops`, containing `wilke`
and `svcbvbrc` — and those two directories have to become `2775` (or `2770`)
group `ragops`. `cels` is not that group: giving 1869 accounts write access to
every tenant's data directory is a larger change than the one being avoided.
Until it is made, run PR-D's verbs as `wilke` through `--direct` (which is what
the acceptance does) and treat the daemon's create path as undeployed.

The ansible `coconut-host` role creates the group and enrols both accounts; the
`ragstack-ctl` role's "group pass" then chgrps the trees. Neither has run.

### 4. The bare mirror (wilke — done)

```bash
git clone --mirror https://github.com/wilke/ragstack.git /rag/repos/ragstack.git
git -C /rag/repos/ragstack.git config core.sharedRepository group
```

`fleet artifact prepare` REQUIRES it: an artifact is a worktree checked out of
the mirror at a reviewed sha, and every tenant runs its own checkout at a
pinned sha (MEMORY: "tenant code isolation"). The ctl never creates the
mirror — cloning it is a deploy-time act, and a control plane that could
create its own code source would be a control plane that decides what code it
runs.

It exists on coconut since 2026-09-14. Before it, tenant worktrees hung off
`~/Development/ragstack` and `doctor` reported `worktree_outside_mirror`.

Keep it current: `git -C /rag/repos/ragstack.git remote update --prune`. That
prune deletes every ref origin lacks, and a bare `git push` run in the mirror or
in one of its worktrees acts as `--mirror` — so never keep a branch in it (see "Where production code lives"). The
`ragstack-ctl` ansible role clones it if it is absent (section 3, check-mode
safe: it stats first and the clone carries `creates:`).

### 5. node — `CTL_NODE_BIN` / `CTL_NPM_BIN`

`fleet artifact prepare` runs `npm ci` and `tenant create` runs `vite build`,
both by absolute path. The defaults are `/rag/tools/node/current/bin/{node,npm}`
— where the ansible role unpacks the pinned tarball. **That tree does not exist
on coconut yet.** The only node here is the operator's own:

```bash
ls -l ~wilke/.local/bin/node      # v26.7 today
```

So until the role's node block has run, set both explicitly in
`/rag/config/ctl/ctl.env` (or `host_vars`, which templates them):

```
CTL_NODE_BIN=/home/wilke/.local/bin/node
CTL_NPM_BIN=/home/wilke/.local/bin/npm
```

`CTL_MIRROR` and `CTL_NPM_CACHE` are templated alongside them and default to
`/rag/repos/ragstack.git` and `/rag/cache/npm`.

Note that `frontend/package.json` pins no `engines` range, so "which node" is
currently an operator decision rather than a checked one. Pinning it is the
follow-up; `node_version` in `group_vars/all.yml` is a placeholder until then.

### 6. The selftest, as `wilke`

`ragstack-ctl selftest` is the acceptance of everything above. It creates a
**sandbox** tenant — ports 26000–26099, name `ctltest-<stamp>` — ingests
`/rag/documents/test_api.md` into it, takes a fenced backup, stops it, restores
the bundle into a second sandbox, quarantines both and then proves the host is
clean. It touches no other tenant: every op it submits names a `ctltest-` name,
`registry.Allocate` never hands out a sandbox block, and `Allocate` ignores
sandbox rows and tombstones so the production index does not move.

It runs the engine **in this process**. There is no `--server`, deliberately: a
run pointed at a daemon would create tenants on that daemon's host and then
look for the evidence on this one.

```bash
cd ~/Development/ragstack                       # or wherever the checkout is
ragstack-ctl --direct fleet artifact prepare --tag $(git rev-parse HEAD)
ragstack-ctl fleet artifact list                # note the id

ragstack-ctl selftest                           # sqlite state, no gateway
ragstack-ctl selftest --postgres local          # the tenant's own postgres on +5
ragstack-ctl selftest --with-gateway            # publishes and drops a ctltest-* route
/rag/bin/verify.sh                           # must still say ALL GOOD
```

Run the first form **three times**; the plan's acceptance is three green runs
in a row, which is what catches a leftover the previous run did not clean up.

Exit codes: `0` everything green · `3` refused (no prepared artifact, a **red
doctor**, a `--boot` checklist with a FAIL) · `4` a job failed or a check FAILED.

What happens to the sandboxes at the end depends on WHICH of the two kinds of
exit-4 it was:

* **a JOB failed** — the run stops where it failed and leaves the sandbox in
  place for inspection (it may still be running, or half-decommissioned). It
  says so, and you remove it afterwards with `ragstack-ctl selftest --sweep`.
* **every job succeeded and a CHECK failed** — both sandboxes were
  decommissioned and quarantined before the check ran, so there is nothing live
  to look at, and they are **swept**. The FAIL is in the report and the exit
  code is still 4. (Leaving them behind used to exhaust the five sandbox blocks
  in three runs — which is exactly the acceptance below.)
* **`--keep`** — nothing is swept, whatever the outcome, and the run says how
  to remove what it kept.

```bash
ragstack-ctl selftest --sweep
```

`--sweep` is the only deletion the control plane performs, and it is guarded on
every axis at once. A directory is removed only if its name matches one of two
patterns **and** its resolved path (after `EvalSymlinks`) sits **directly**
under one of three roots:

| pattern | what it is |
|---|---|
| `^ctltest-[0-9a-z-]+\.quarantined-[0-9A-Za-z-]+$` | what `decommission` renames a sandbox's tree to |
| `^ctltest-[0-9a-z-]+$` — **only when no registry row of that name exists** | an orphan: a rolled-back create left the tree and no row. With a row it is a tenant, and the sweep refuses it |
| `^ctltest-[0-9a-z-]+\.failed-[0-9A-Za-z-]+$` | the tree a **rolled-back create or restore renames aside**, holding whatever the stores wrote. No row can ever name it (a registry name has no dot) |

The three roots are `/rag/data/tenants` (the data trees), `/rag/repos/tenants`
(the worktrees) and `/rag/backups/tenants` (a sandbox's own bundle directories).
Registry rows are removed only when the row's **port block** is in the sandbox
range AND its state is `quarantined`: a row named `ctltest-*` on a production
block is refused and reported rather than deleted, and a sandbox that is not
quarantined is refused with "decommission it first" — the sweep once deleted the
row of a live sandbox and orphaned its units.

A `.failed-` or orphan tree belonging to a PRODUCTION tenant is not sweepable by
any of these rules and never will be: removing one is an operator's own `rm -rf`
after looking at it.

Two things the selftest reports as named checks rather than as job failures,
because the job succeeds either way and the difference only shows up later:

* **`es stopped gracefully`** — the tail of
  `/rag/data/tenants/<t>/logs/es-<t>.log` has to end with a `stopped`/`closed`
  line. A JVM that was killed instead of stopping may not have flushed its
  translog, and a bundle taken next would be a bundle of that.
* **`es journal has no SIGKILL`** — `journalctl --user -u ragstack-<t>-es.service
  --since <run start>` must not contain `SIGKILL`. Systemd reports a unit
  "stopped" whether it exited or was killed after `TimeoutStopSec`.

Either check reports `n/a` when the evidence is not there to read (no ES log,
no journalctl), which is not the same as FAIL and does not fail the run.

The op-scoped doctor gates every job. coconut is permanently **yellow** (drift
on an adopted tenant, and so on), so the selftest quotes the doctor hash back —
exactly as an operator would with `--force-with-doctor-diff` — and records in
its report that it did. A **red** doctor is never forced: the run refuses with
exit 3 and names the hash, and that is a finding to act on before anything else
in PR-D is trusted.

### 7. The boot rehearsal

```bash
ragstack-ctl selftest --boot
```

Checklist only — it creates nothing. Exit `3` on any FAIL, because a host that
will not bring its tenants back is a host this command declines to certify.

| Check | What it reads | FAIL means |
|---|---|---|
| `linger` | `/var/lib/systemd/linger/<current user>` | item 1 above has not been done for this account |
| `user@ drop-in` | `/etc/systemd/system/user@<uid>.service.d/*.conf` | item 2: no `RequiresMountsFor=/rag`, or no `SYSTEMD_UNIT_PATH` |
| `<target>: is-enabled` | `systemctl --user is-enabled` per target | the registry says `desired_boot: enabled` and systemd says disabled — that tenant will not come back |
| `default.target pulls in every enabled tenant` | `systemctl --user list-dependencies default.target` | the symlink exists but the manager does not agree it is in the boot graph |

The drop-in row reports `n/a` for any account other than `svcbvbrc`: it is a
root item on the **daemon** account, and a FAIL against `wilke`'s own manager
would be a finding nobody can act on. Run it as `wilke` for the linger and
target rows; run it as `svcbvbrc` (`/rag/bin/ctl-as-svc.sh selftest --boot`)
for the drop-in row, where today it correctly reports linger and drop-in FAIL
until root has run the `coconut-host` role.

`--boot` reads the **live fleet**: it checks every tenant whose registry row
says `desired_boot: enabled`. A sandbox is never one of those for long —
`decommission` sets `desired_boot: disabled` before the run ends, so even
`selftest --keep && selftest --boot` shows no sandbox target, and the pairing
proves nothing. There is nothing to arrange here.

On a host whose adopted tenants are **hand-started** (the state coconut is in
today), no row says `desired_boot: enabled`, so the checklist is the first two
rows plus one that reads:

```
desired_boot targets   n/a   no tenant's row says desired_boot enabled, so there is nothing that should come back
```

That `n/a` is **not a gap and not a FAIL** — it exits 0 — it is the registry
saying that no tenant is claimed to come back by itself, which is true until the
tenants are handed over. The rows that matter today are `linger` and the `user@`
drop-in; the `is-enabled` and `default.target` rows start reporting the moment a
handed-over tenant's row says `desired_boot: enabled`.

### PR-D verification summary

| Item | Command | Expected |
|---|---|---|
| linger | `ls -l /var/lib/systemd/linger/svcbvbrc` | the file exists |
| drop-in | `sudo -u svcbvbrc XDG_RUNTIME_DIR=/run/user/10078 systemctl --user show -p UnitPath --value` | contains `/rag/config/ctl/units` |
| group | `stat -c '%U %G %a' /rag/data/tenants /rag/repos/tenants` | a small ops group, mode 277x — **open decision** |
| mirror | `git -C /rag/repos/ragstack.git rev-parse --verify HEAD^{commit}` | a 40-hex sha |
| node | `$CTL_NODE_BIN --version` | a version, from an absolute path |
| artifact | `ragstack-ctl fleet artifact list` | at least one prepared id |
| selftest | `ragstack-ctl selftest` ×3 | exit 0, every step `succeeded`, every check PASS or n/a |
| selftest | `ragstack-ctl selftest --postgres local` | exit 0 |
| selftest | `ragstack-ctl selftest --with-gateway` then `/rag/bin/verify.sh` | exit 0, then ALL GOOD |
| boot | `ragstack-ctl selftest --boot` | exit 0 once items 1–2 are done |
| no collateral | `ragstack-ctl doctor` · `jq .generation /rag/data/tenants/registry.json` | the five adopted tenants unchanged; the generation advanced only by the selftest's own writes; no new tombstones |

## PR-D2: Grant the service account access with ACLs (no root)

`svcbvbrc` (uid 10078) has to read and write the three managed roots, which
`wilke` owns. This week there is no root on coconut, so `chown` is not
available — and `chmod g+w` is not an option either, because svcbvbrc's only
group is `cels`, which has **1869 members**. A named POSIX ACL entry names one
account and nobody else, and `/rag` is ext4 with ACLs honoured (proven
2026-09-15: a default ACL set via `setxattr` let svcbvbrc create a file in a
wilke-owned directory).

There is no `setfacl` and no `getfacl` on this host, so the ctl writes the
`system.posix_acl_access` / `system.posix_acl_default` xattrs itself
(`go/internal/ctl/acl`). Nothing below runs as root, uses sudo, chmods, chowns
or follows a symlink.

### What `fleet grant` does

It is a **local CLI action** — no job, no daemon, no `op_request`. Only a
path's owner may set its ACL, and the daemon runs as the account being
granted, so it must be run **as `wilke`**.

Per path, it sets the access ACL and — for a directory — the same list again
as the **default** ACL, so everything created inside later inherits the grant:

| path | entries written |
|---|---|
| a directory | `user::<unchanged>` `user:svcbvbrc:rwx` `group::---` `mask::rwx` `other::---` |
| a regular file | `user::<unchanged>` `user:svcbvbrc:rw-` `group::---` `mask::rw-` `other::---` |
| `secrets.env`, `ctl-secrets.env`, `*.bak-*` | `user:svcbvbrc:r--` — the account loads credentials, it never rewrites them |

Three rules make this safe to run over a live tree:

- **The owner's bits are carried across, never chosen.** Writing an access ACL
  rewrites `st_mode`'s owner/group/other bits as a kernel side effect, so the
  owner triple is read out of what is already there and written back
  unchanged. An executable keeps its `x`.
- **`group::` is zeroed only when the owning group is `cels` (gid 20001)** —
  the entire point. Any other owning group keeps its bits. `other::` is always
  zeroed: a tenant data root was never meant to be world-readable.
- **A path you do not own is reported and skipped**, symlinks are never
  followed, and the walk never crosses onto another filesystem.

Zeroing `other::` takes world read away from the managed roots (today they are
`0755`). Check that nothing outside the grant was relying on it: on coconut
nginx runs **as `svcbvbrc`** (`ps -eo user,comm | grep nginx`), so the named
entry covers it and the static UI keeps serving. Any *other* account that has
to read a subtree gets its own run — `fleet grant --user <them> --roots <dir>`
— not a restored `other::` bit.

> **`ls -l` will look different, and it is not what you think.** Once a path
> carries a mask, the group triple `ls` prints IS THE MASK, not the owning
> group's permission. A granted directory shows `drwxrwx---` while `group::`
> is `---` and the group has nothing. `doctor` knows this (it reads the ACL,
> not the mode); a human reading `ls` should look for the trailing `+`.

### Run it — dry run first

```bash
# as wilke, from anywhere
/rag/bin/ragstack-ctl fleet grant --user svcbvbrc --dry-run
```

The default roots are `/rag/data/tenants`, `/rag/repos/tenants` and
`/rag/backups/tenants` (`--roots A,B,C` overrides; every entry must be
absolute). `--recursive` is on by default. The dry run prints the whole
before → after table and writes nothing — **read it**, particularly the skip
lines at the end, then:

```bash
/rag/bin/ragstack-ctl fleet grant --user svcbvbrc
/rag/bin/ragstack-ctl fleet grant --user svcbvbrc --json | jq '{changed, skipped}'   # for a script
```

Exit codes: `0` ok · `1` error · `2` usage · **`3` refused — a root you do not
own**; the message names the owner and prints the command for them to run.
Re-running is a no-op: a path that already carries the grant is reported `ok`.

### Read the doctor findings

```bash
/rag/bin/ragstack-ctl doctor            # or: doctor --json | jq '.findings[] | select(.code|startswith("acl"))'
```

| code | level | means |
|---|---|---|
| `acl_grant_present` | info | svcbvbrc holds `rwx` on the listed roots through an ACL. This is the goal state. If it adds "*carry no DEFAULT ACL*", the grant reached today's files but **not** tomorrow's — re-run without `--recursive=false`. |
| `ctl_account_no_access` | warn (**error** for `create`, `backup`, `restore`) | svcbvbrc neither owns the root nor has a grant on it. Those three ops would fail partway with `EACCES`, so they are refused instead. The finding's `repair` field is the exact `fleet grant` command. |
| `acl_grants_others` | **error** | a named ACL entry gives **write** to someone who is neither the service account nor the path's owner — or gives it to a named **group** at all. The mode bits cannot show this, which is why the check exists. Revoke it (below). |

A root that svcbvbrc *owns* raises neither of the first two: ownership already
carries everything an ACL could add. That is what the sysadmin migration will
leave behind.

### Revoke

```bash
/rag/bin/ragstack-ctl fleet grant --user svcbvbrc --revoke --dry-run
/rag/bin/ragstack-ctl fleet grant --user svcbvbrc --revoke
```

Revoke removes only that account's named entries, and drops the `mask` once no
named entry is left for it to cap — folding the mask into `group::` on the way
out, so removing one account's grant can never *widen* the owning group's
access. To revoke somebody else's grant that `acl_grants_others` found, pass
their name and the root it sits under: `--user <them> --revoke --roots <dir>`.

### One thing to know before relying on inheritance

The kernel clamps an inherited ACL's **mask** by the *group* bits of the mode
a file is created with. A file created `0644` (umask `0022`) inside a granted
directory leaves svcbvbrc with `r--`, however `rwx` the default ACL said; a
file created `0664` (umask `0002`) leaves it `rw-`. The instance supervisor
spawns tenant processes with umask `0002` for exactly this reason. Anything
created by hand with a default umask needs a `fleet grant` re-run, which is
cheap and idempotent.

### This is temporary

`plan-svcbvbrc-systemd-migration-2026-09-15.md` replaces every one of these
grants with plain **ownership** once the machine is dedicated and root is
available. At that point `fleet grant --revoke` removes the ACLs and
`acl_grant_present` stops appearing — its absence, with no
`ctl_account_no_access` beside it, is how you will know the migration landed.

---

## PR-D2: Interim — the instance supervisor and crontab boot

This section describes how the control plane runs tenants on coconut **as it is
today**: no root, no `linger`, no user manager for `svcbvbrc`, and cron jobs
that get no logind session (`common-session-noninteractive`, no `pam_systemd`)
and therefore cannot drive `systemctl --user` at all.

The systemd path is untouched and is still what
`plan-svcbvbrc-systemd-migration-2026-09-15.md` migrates to. Everything here is
the interim, and every part of it is reversible by a re-render.

### What `supervisor: instance` is

A tenant row's `supervisor` is `systemd`, `instance` or `manual`. Under
`instance` the ctl starts and stops the tenant **itself**:

| leg | systemd | instance |
|---|---|---|
| qdrant / elasticsearch / postgres | `apptainer run` from a unit's `ExecStart` | `apptainer instance run --no-home … <name>` |
| instance name | n/a | `<kind>-<manifest_name>` — `qdrant-dev`, `elasticsearch-hackathon` |
| api | a unit, `EnvironmentFile=` tenant.env + secrets.env | a detached uvicorn, pidfile `<data_dir>/api-<name>.pid`, log `<data_dir>/logs/api-<name>.log` |
| stop | `systemctl --user stop` | `apptainer instance stop` / SIGTERM → port free → SIGKILL |
| "is it running" | `systemctl is-active` | `apptainer instance list --json` / pidfile + `/proc` + the port's owner |
| boot | `WantedBy=default.target` | `desired_boot: enabled` + `fleet start --all` |
| unit files | five, written and linked | **none** |

The **command is the same command**. `render.StoreArgv` renders what the unit's
`ExecStart` renders, and the two differ in `run` versus `instance run <name>`
and in nothing else — a golden test asserts it. A bind added to one is added to
both.

Two things the instance supervisor does that the unit got for free:

* it **seeds the elasticsearch config bind** from the image before starting ES,
  which is the unit's `ExecStartPre=… es-seed-config`. The bind shadows the
  image's own `/usr/share/elasticsearch/config`, and an empty host directory is
  an Elasticsearch that exits before it logs why. A directory that already
  holds anything is left strictly alone.
* it reads the **postgres password** out of `secrets.env` at run time and passes
  it as `APPTAINERENV_POSTGRES_PASSWORD` in apptainer's own environment.
  It is never in a plan, a job log, a checkpoint or an argv — `/proc/<pid>/cmdline`
  is 0444 on a host with 1869 members in `cels`.

A **`dev`-mode UI is refused** under `instance`: a Vite dev server is not
something this supervisor watches. Use `ui_mode: static` (nginx serves
`<data_dir>/ui/dist`) or put the tenant on units.

### Making it the default

```bash
# /rag/config/ctl/ctl.env
CTL_DEFAULT_SUPERVISOR=instance
```

Read by the daemon and by every `--direct` run, through the same helper, so the
two create the same kind of tenant. It decides only what a `create` that names
**no** supervisor gets; `tenant create … --supervisor systemd|instance` always
wins, and the contract's default when the variable is unset is `systemd`.

Switching an EXISTING row between supervisors is not an operation yet
(`tenant set-supervisor` is PR-E). `handover` still lands on units.

```bash
# prove it before relying on it
/rag/bin/ragstack-ctl selftest --supervisor instance                 # sqlite
/rag/bin/ragstack-ctl selftest --supervisor instance --postgres local
/rag/bin/ragstack-ctl selftest --supervisor instance --with-gateway
```

Under `--supervisor instance` the selftest's post-checks read the instance
table and the pidfile instead of `systemctl show`, and the journal SIGKILL
check is `n/a` — there is no unit to have a journal. The Elasticsearch **log**
check is unchanged and is the evidence that matters: `apptainer instance stop`
sends SIGTERM exactly as systemd does.

### Starting and stopping the fleet

```bash
/rag/bin/ragstack-ctl fleet start --all --direct
/rag/bin/ragstack-ctl fleet stop  --all --yes-destructive all --direct
```

* One ordinary tenant job per tenant — same plans, same locks, same audit rows
  as `ragstack-ctl tenant start <name>`. There is no fleet-wide plan and no
  lock held across tenants.
* `start` acts on rows whose `desired_boot` is `enabled`; `stop` on every row
  the ctl supervises, in reverse display order.
* `supervisor: manual` rows are **skipped**, with the reason printed. The ctl
  did not start those tenants and will not start them; `tenant handover` is
  what changes that.
* A tenant that fails is reported and the run **continues**; the command exits
  `4` at the end. Leaving the four tenants behind a broken one down is not a
  service to anybody.
* It is **idempotent**: a running instance and a live pidfile are both no-ops
  that say "already running". That is what makes the watchdog below safe.

Each run mints a fresh idempotency key per tenant, on purpose. The derived key
every other command uses would make the second `fleet start --all` a replay of
the first — right for a retried command, exactly wrong for a periodic sweep
that has to start what died since the last one.

### Boot

```bash
/rag/bin/ragstack-ctl fleet enable-boot --cron --dry-run   # look first
/rag/bin/ragstack-ctl fleet enable-boot --cron
crontab -l                                                 # confirm by eye
```

It installs ONE line in **this account's** crontab:

```cron
@reboot /rag/bin/ctl-daemon.sh start && /rag/bin/ragstack-ctl fleet start --all --direct  # ragstack-ctl boot
```

* Every other line is copied through untouched — the gateway's own `@reboot
  start-proxy.sh` lives in the same crontab.
* Installing twice changes nothing; a line whose command has drifted is
  rewritten in place; **two** lines carrying the marker is a refusal, not a
  cleanup (remove the extra by hand with `crontab -e`).
* `--no-cron` removes it.
* `ctl-daemon.sh` stays the launcher. The ctl has no `--daemonize`: one way to
  start the daemon is enough.

`doctor` learns about it from `<CtlStateDir>/boot.json`, which this command
writes — `boot_cron_present` (info) when a line is recorded, `boot_cron_missing`
(warn) when the account has neither `linger` nor a recorded line. **doctor never
runs `crontab -l`**: a diagnostic that shells out to read an account's boot
configuration fails differently on every host and needs the right account to be
asked from. The cost is stated in the finding: a line you added by hand is
invisible to it, and `fleet enable-boot --cron` is what makes it visible.

### The watchdog (suggested, not installed)

There is **no restart-on-failure** in instance mode. `fleet start --all` is
idempotent, so a periodic run of it is the watchdog — and it is a line the
operator adds deliberately, not something the ctl installs:

```cron
*/5 * * * * /rag/bin/ragstack-ctl fleet start --all --direct >>/rag/data/ctl/boot-watchdog.log 2>&1
```

Run it only once a `fleet start --all` by hand has been seen to be clean.

### What instance mode does NOT give you

| systemd gives | instance mode |
|---|---|
| `Restart=on-failure`, `RestartSec` | nothing. A dead leg comes back at the next `fleet start --all` |
| `StartLimitBurst` / crash-loop protection | nothing |
| `journalctl --user -u …` | the tenant's own log files under `<data_dir>/logs` only |
| `systemctl --user status` | `apptainer instance list`, the pidfile, and `ragstack-ctl tenant show` |
| ordering and `Requires=` between legs | the ctl's own start order plus the readiness gate |
| `KillMode=mixed`, cgroup cleanup | SIGTERM to the instance / the API's process group |

If any of those matter for a tenant, that tenant belongs on units — which is
what the sysadmin migration is for.

---

## Executable-surface keys — `env set-surface` (#714)

`env set` takes PUBLIC keys only, for every caller. The keys that decide where a
tenant's API connects or which files it loads — `LLM_ENDPOINT`, `GOWE_URL`,
`WORKSPACE_URL`, the store URLs (`QDRANT_URL`, `ELASTICSEARCH_URL`, `NEO4J_URI`,
`REDIS_URL`, the sidecars, `OTEL_EXPORTER_OTLP_ENDPOINT`), `EMBEDDING_ENDPOINTS`,
`MODEL_URL_ALLOWLIST`, the two `*_COLLECTION_ROUTES` tables, the path settings
(`COLLECTIONS_FILE`, `PROMPT_TEMPLATES_FILE`, `INGEST_ROOT`, the `*_STORE_PATH`s, …),
`GOWE_IMAGE_DIRS` and, on a worktree row, the three CWL paths — go through
`env set-surface`, which runs **only on the host, with `--direct`** (implied; `--server`
is refused, the daemon answers 422 for the verb, and its planner refuses any engine but a
direct one):

```bash
# plan first: the preview shows the new tenant.env, KEY=VALUE in the clear
ops/coconut/ctl-as-svc.sh env set-surface clark \
    LLM_ENDPOINT=http://mango.cels.anl.gov:8003 --dry-run
ops/coconut/ctl-as-svc.sh env set-surface clark LLM_ENDPOINT=http://mango.cels.anl.gov:8003 --yes
ops/coconut/ctl-as-svc.sh tenant restart clark --yes-destructive clark   # it is pending until then

ops/coconut/ctl-as-svc.sh env unset-surface clark LLM_ENDPOINT --yes-destructive clark
```

What is refused, and why (the table is `go/internal/ctl/settings/surface.go`):

| Key class | Rule |
|---|---|
| `PYTHONPATH` `PATH` `HF_HOME` `PORT` `ROOT_PATH` | never — the unit, the argv or the gateway owns them. On an image row also the three CWL keys (the image's unit environment overrides them). `unset-surface` may still remove them. |
| URL keys | absolute; `http`/`https` (`NEO4J_URI`: `bolt`, `neo4j`, `+s`/`+ssc`; `REDIS_URL`: `redis`/`rediss`); **no `user:password@`** (credentials belong in the secret key in `secrets.env`); no `#fragment`; the host (case-folded, port ignored) in `CTL_ALLOWED_ENDPOINT_HOSTS`. Empty is refused — use `unset-surface`. |
| `EMBEDDING_ENDPOINTS` `MODEL_URL_ALLOWLIST` | comma list or JSON array, every element a URL as above; written back as a comma list. |
| path keys (+ CWL on a worktree row) | absolute, clean, `[A-Za-z0-9._/-]`; strictly under the tenant's data dir or a `CTL_API_BIND_ROOTS` entry (CWL: its worktree or data dir); never named `secrets.env`/`ctl-secrets.env`; never inside — or containing — the ctl config dir, the ctl state dir, the backups dir or another tenant's data dir. On an image row the API instance's bind derivation and start-time path probe must pass (a sqlite `*_STORE_PATH` in a read-only bind is refused). |
| `GOWE_IMAGE_DIRS` | comma list, each absolute and under a `CTL_API_BIND_ROOTS` entry. |
| `QDRANT_COLLECTION_ROUTES` `ES_COLLECTION_ROUTES` | a JSON object; keys are physical store names (`^[a-z0-9][a-z0-9._-]*$`), values URLs as above. |

The job is `env set`'s: the tenant lock, `tenant.env.bak-env-set-surface-<ts>` beside the
file, an atomic rewrite, and a registry step that sets `restart_pending: true` and the new
`env_file_sha256` (since #714 `env set` / `env unset` do that too, so the job's own edit is
no longer reported as `env_file_changed`). Surface keys never enter the row's `settings{}`.

`tenant create --set KEY=VALUE` accepts the same keys under the same rules when run with
`--direct`; without it (and over HTTP) a surface key is refused as before.
`--template-from` and `restore --as` stay public-only.

**The idempotency key is derived from the request.** Re-running the same `set-surface`
returns the EARLIER job — even when a hand edit has since reverted what it did. Pass
`--new-key` to run it again on purpose.

**An interrupted job is resumed on the CLI**: `ragstack-ctl job resume <id> --direct` (as
the ctl account). Over HTTP, `POST /v1/jobs/<id>/resume|continue|cancel` answers 409
`refused` for a job of any CLI-only verb.

**Doctor** reports `endpoint_host_not_allowed` (warn) for every existing URL setting whose
host is outside the allowlist, so put the hosts the fleet already uses into `ctl.env`
before relying on the verb.

---

## Verification summary

| Step | Command | Expected |
|---|---|---|
| 1 | `curl -s localhost:9000/ragstack/tenants` | the four tenants, unchanged |
| 2 | `/rag/bin/ragstack-ctl version` | the version just built |
| 5 | `ragstack-ctl doctor` | 0 red |
| 5 | `diff` of the manifest projection | identical |
| 6 | `gateway diff` | `semantic_noop: true` |
| 6 | `gateway apply --dry-run` | `nginx -t` passes on the staged tree |
| 3a | `ls /rag/data/ctl/goldens` | the four `*.json` bodies |
| 6 | `gateway apply --expect-bodies /rag/data/ctl/goldens` | `verified`, same master pid, four bodies identical, `confirm reload` ok |
| 6 | `ls -l /rag/config/proxy/{conf.d/05-tenants,snippets/tenants-ui-static}.generated.conf` | both symlinks into `…/gateway/current/` |
| 6 | `/rag/bin/verify.sh` | ALL GOOD |
| 7 | `ctl-daemon.sh status` | `running (pid …)` + `{"status":"ok",…}` |
| PR-D2 | `fleet grant --user svcbvbrc --dry-run` (as wilke) | a before → after table; nothing written |
| PR-D2 | `fleet grant --user svcbvbrc` then `doctor` | `acl_grant_present` info listing the three roots; no `ctl_account_no_access`, no `acl_grants_others` |
| PR-D2 | `selftest --supervisor instance` | every step `succeeded`, no check `FAIL`; the journal check reads `n/a` |
| PR-D2 | `fleet stop --all --yes-destructive all` then `fleet start --all` | every managed row stopped and started; `manual` rows skipped with a reason |
| PR-D2 | `fleet start --all` a second time | the same rows, every leg "already running", exit 0 |
| PR-D2 | `fleet enable-boot --cron --dry-run` then `crontab -l` | one marked `@reboot` line; every pre-existing line intact |
| PR-D2 | `doctor` after `enable-boot --cron` | `boot_cron_present` (info), no `boot_cron_missing` |

**Exit codes.** Every step above is checkable in a script: `0` ok, `1` error,
`2` usage, `3` refused. `ctl-as-svc.sh` passes the ctl's status through
(`script -qec`); it did not before, so a failed step used to read as success.
Its output comes off a pty, so pipe it through `tr -d '\r'` before any
line-exact comparison.
