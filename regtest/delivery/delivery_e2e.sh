#!/bin/bash
# replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
# Copyright 2017-2026 SIGNAL18 CLOUD SAS
# This source code is licensed under the GNU General Public License, version 3.
#
# delivery_e2e.sh: end-to-end test of how an instance receives and runs its plugins (#2522).
# Runs against one release (or release candidate) and prints one line per scenario,
# PASS / FAIL / SKIP, with the evidence written under $DLV_WORKDIR/evidence/.
# Design and how to run it: doc/implementation/regtest/DELIVERY_E2E.md.
#
#   delivery_e2e.sh                 run the scenarios of DLV_SCENARIOS (default: all)
#   delivery_e2e.sh cleanup         remove the test instances (apps) and test projects
#
# It needs: bash, git, curl, python3, mysql client, go (sigcheck), jq (fetched when missing).
# It never prints a secret: tokens and passwords come from the environment and go to files
# (0600) or to the API, never to the command line of a printed command.
set -o pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
SRC_ROOT="$(cd "$HERE/../.." && pwd)"

# ------------------------------------------------------------------------- settings
: "${DLV_VERSION:?DLV_VERSION: the release under test, e.g. v4.0.3}"
DLV_PREV_VERSION=${DLV_PREV_VERSION:-}           # the release before it (scenario 4)
DLV_SCENARIOS=${DLV_SCENARIOS:-"1 2 3 4 5 6 7"}
DLV_WORKDIR=${DLV_WORKDIR:-/var/tmp/delivery-e2e}
DLV_ARCH=${DLV_ARCH:-amd64}
DLV_RUN_ID=${DLV_RUN_ID:-$(date -u +%Y%m%dT%H%M%SZ)}

# Artifacts of the release under test (scenario 1). Defaults: what the release published.
DLV_IMAGE_REPO=${DLV_IMAGE_REPO:-signal18/replication-manager}
DLV_IMAGES=${DLV_IMAGES:-"docker://$DLV_IMAGE_REPO:$DLV_VERSION docker://$DLV_IMAGE_REPO:$DLV_VERSION-pro docker://$DLV_IMAGE_REPO:$DLV_VERSION-rootless docker://$DLV_IMAGE_REPO:$DLV_VERSION-pro-rootless"}
DLV_EXTRA_IMAGES=${DLV_EXTRA_IMAGES-"docker://$DLV_IMAGE_REPO:dev docker://$DLV_IMAGE_REPO:dev-rootless docker://$DLV_IMAGE_REPO:nightly docker://$DLV_IMAGE_REPO:nightly-rootless"}
DLV_PKG_REPO=${DLV_PKG_REPO:-https://repo.signal18.io}
DLV_PACKAGES=${DLV_PACKAGES:-}                   # URLs or paths; default: the package repository
DLV_ARCHIVES=${DLV_ARCHIVES:-}                   # URLs or paths; default: the GitHub release assets
DLV_GITHUB_REPO=${DLV_GITHUB_REPO:-signal18/replication-manager}
DLV_PRO_IMAGE=${DLV_PRO_IMAGE:-$DLV_IMAGE_REPO:$DLV_VERSION-pro}
DLV_PREV_PRO_IMAGE=${DLV_PREV_PRO_IMAGE:-${DLV_PREV_VERSION:+$DLV_IMAGE_REPO:$DLV_PREV_VERSION-pro}}

# The development repman that provisions the instances under test (apps), through its API.
DLV_REPMAN_API=${DLV_REPMAN_API:-https://127.0.0.1:10005}
DLV_CLUSTER=${DLV_CLUSTER:-delivery-e2e}         # the dev cluster holding the test apps
DLV_APP_DOMAIN=${DLV_APP_DOMAIN:-svc.cloud18}    # <app>.<cluster>.<domain> reaches an app
DLV_PKG_IMAGE_DEB=${DLV_PKG_IMAGE_DEB:-debian:12}

# The test git group (Cloud18 domain) of the instances' config and -pull repositories.
DLV_GITLAB_URL=${DLV_GITLAB_URL:-https://gitlab.signal18.io}
DLV_GITLAB_GROUP=${DLV_GITLAB_GROUP:-delivery-e2e}
DLV_ZONE=${DLV_ZONE:-fr}

# The back office: its real scripts, a test database, a test branch of the plugin store.
DLV_BO_DIR=${DLV_BO_DIR:-}
DLV_BO_DB_HOST=${DLV_BO_DB_HOST:-}
DLV_BO_DB_USER=${DLV_BO_DB_USER:-root}
DLV_BO_DB_NAME=${DLV_BO_DB_NAME:-bo_delivery_e2e}
DLV_SIGNER_BRANCH=${DLV_SIGNER_BRANCH:-}
DLV_PULL_WAIT=${DLV_PULL_WAIT:-300}              # seconds an instance gets to pull and load

W="$DLV_WORKDIR/$DLV_RUN_ID"
EV="$W/evidence"
RESULTS="$W/results.tsv"
mkdir -p "$EV" "$W/bin" "$W/art" && chmod 700 "$DLV_WORKDIR" "$W"
: > "$RESULTS"
export PATH="$W/bin:$PATH"

log() { echo "[$(date -u +%H:%M:%S)] $*" >&2; }
die() { log "ERROR: $*"; exit 2; }
# result <n> <name> <PASS|FAIL|SKIP> <one-line evidence>
result() {
    printf '%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" >> "$RESULTS"
    log "scenario $1 ($2): $3 - $4"
}
want() { [[ " $DLV_SCENARIOS " == *" $1 "* ]]; }
json() { python3 -I -c "import json,sys; d=json.load(sys.stdin); $1"; }

need_jq() {
    command -v jq >/dev/null && return
    log "jq missing (the back-office script needs it): fetching jq 1.7.1"
    curl -fsSL -o "$W/bin/jq" "https://github.com/jqlang/jq/releases/download/jq-1.7.1/jq-linux-$DLV_ARCH" && chmod 755 "$W/bin/jq" || die "no jq"
}

# ------------------------------------------------------------------------- reference sets
# The enterprise plugin names: every plugin module of the plugin store's source/ (what the build
# compiles: a go.mod and a main.go), and what sits in an enterprise/ directory.
SIGNER="$W/signer"
signer_clone() {
    [ -d "$SIGNER/.git" ] && return
    : "${DLV_SIGNER_TOKEN:?DLV_SIGNER_TOKEN: read access to the plugin store}"
    : "${DLV_SIGNER_REPO:?DLV_SIGNER_REPO: the plugin store repository URL}"
    local branch=${DLV_SIGNER_BRANCH:-main}
    log "cloning the plugin store, branch $branch"
    git -c "http.extraHeader=Authorization: Basic $(printf '%s:%s' "${DLV_SIGNER_USER:-x-access-token}" "$DLV_SIGNER_TOKEN" | base64 -w0)" \
        clone --quiet --branch "$branch" "$DLV_SIGNER_REPO" "$SIGNER" || die "cannot clone the plugin store"
}
enterprise_names() {
    # DLV_ENTERPRISE_NAMES (space separated) replaces the store's list, for a run without the store
    if [ -n "${DLV_ENTERPRISE_NAMES:-}" ]; then printf '%s\n' $DLV_ENTERPRISE_NAMES | sort -u; return; fi
    { find "$SIGNER/plugins" -path '*/enterprise/*' -type f 2>/dev/null | xargs -r -n1 basename | sed 's/\.manifest\.json$//' | grep -v -E '\.(sig|pub)$'
      # a plugin module, as the build takes them (a go.mod and a main.go; cdc-formats is a library)
      for d in "$SIGNER"/source/*/; do [ -f "$d/main.go" ] && basename "$d"; done
    } | sort -u
}
# The release's own set in the store: its release symlink (what the back office resolves).
signer_release_dir() {  # <version> -> dir or empty
    [ -d "$SIGNER" ] || return 0
    local l="$SIGNER/linux-$DLV_ARCH/replication-manager-$1"
    [ -L "$l" ] && (cd "$SIGNER/linux-$DLV_ARCH" && readlink -f "replication-manager-$1")
}

# ------------------------------------------------------------------------- scenario 1
default_packages() {
    local line=${DLV_VERSION#v}; line=${line%.*}; local v=${DLV_VERSION#v} p rpm_list
    for p in client osc pro arbitrator; do
        echo "$DLV_PKG_REPO/deb/pool/$line/r/replication-manager-$p/replication-manager-${p}_${v}_$DLV_ARCH.deb"
    done
    rpm_list=$(curl -fsS -m 30 "$DLV_PKG_REPO/centos/9/x86_64/" 2>/dev/null | grep -o "replication-manager-[a-z]*-${v}-[^\"]*x86_64\.rpm" | sort -u)
    for p in $rpm_list; do echo "$DLV_PKG_REPO/centos/9/x86_64/$p"; done
}
default_archives() {
    curl -fsS -m 30 "https://api.github.com/repos/$DLV_GITHUB_REPO/releases/tags/$DLV_VERSION" 2>/dev/null \
        | json 'print("\n".join(a["browser_download_url"] for a in d.get("assets",[]) if a["name"].endswith((".tar.gz",".tgz",".zip"))))'
}
# A server artifact ships repman itself, so it must ship every plugin signature.
is_server_artifact() {
    case "$1" in
        *-arb*|*arbitrator*|*-cli-*|*replication-manager-client*) return 1 ;;
    esac
    return 0
}
slug() { echo "$1" | sed -e 's#^docker://##' -e 's#^https\?://##' -e 's#[^A-Za-z0-9._-]#_#g' | tail -c 120; }

scenario1() {
    local n=1 name="public artifacts: no enterprise binary, every signature" a s fails=() missing_art=()
    local arts=() ent
    [ -n "${DLV_ENTERPRISE_NAMES:-}" ] || signer_clone
    ent=$(enterprise_names)
    echo "$ent" > "$EV/s1-enterprise-names.txt"
    for a in $DLV_IMAGES $DLV_EXTRA_IMAGES; do arts+=("$a"); done
    for a in ${DLV_PACKAGES:-$(default_packages)}; do arts+=("$a"); done
    for a in ${DLV_ARCHIVES:-$(default_archives)}; do arts+=("$a"); done
    : > "$EV/s1-artifacts.tsv"
    for a in "${arts[@]}"; do
        s=$(slug "$a")
        log "listing $a"
        if ! python3 -I "$HERE/artifacts.py" extract "$a" "$W/art/$s" > "$W/art/$s.list" 2> "$W/art/$s.err"; then
            missing_art+=("$a: $(tail -1 "$W/art/$s.err")")
            printf '%s\tMISSING\t%s\n' "$a" "$(tail -1 "$W/art/$s.err")" >> "$EV/s1-artifacts.tsv"
            continue
        fi
        printf '%s\t%s\t%s\n' "$a" "$s" "$(is_server_artifact "$a" && echo server || echo other)" >> "$EV/s1-artifacts.tsv"
    done
    # The expected signatures: every plugin any server artifact of this release signs, every
    # enterprise plugin, every plugin of the release's set in the store.
    local rel; rel=$(signer_release_dir "$DLV_VERSION")
    { echo "$ent"
      for a in "${arts[@]}"; do s=$(slug "$a"); is_server_artifact "$a" && ls "$W/art/$s" 2>/dev/null | sed -n 's/\.sig$//p'; done
      [ -n "$rel" ] && find "$rel" -type f ! -name '*.*' -printf '%f\n'
    } | grep -v '^$' | sort -u > "$EV/s1-expected-signatures.txt"
    : > "$EV/s1-findings.txt"
    for a in "${arts[@]}"; do
        s=$(slug "$a"); [ -f "$W/art/$s.list" ] || continue
        # an enterprise binary anywhere in the artifact (the name, without extension)
        while IFS=$'\t' read -r p _; do
            b=$(basename "$p")
            if grep -qxF "$b" <<< "$ent"; then
                echo "$a: enterprise binary $p" >> "$EV/s1-findings.txt"
            fi
        done < "$W/art/$s.list"
        is_server_artifact "$a" || continue
        [ -f "$W/art/$s/plugin-signing.pub" ] || echo "$a: no plugin-signing.pub" >> "$EV/s1-findings.txt"
        local miss; miss=$(while read -r p; do [ -f "$W/art/$s/$p.sig" ] || echo "$p"; done < "$EV/s1-expected-signatures.txt")
        [ -n "$miss" ] && echo "$a: missing $(echo "$miss" | wc -l) signature(s): $(echo $miss)" >> "$EV/s1-findings.txt"
    done
    # every server artifact signs the same binary: one build, one signature per plugin
    local p ref_sum sums
    while read -r p; do
        sums=$(for a in "${arts[@]}"; do s=$(slug "$a"); is_server_artifact "$a" || continue
                   [ -f "$W/art/$s/$p.sig" ] && printf '%s %s\n' "$(sha256sum < "$W/art/$s/$p.sig" | cut -c1-12)" "$a"; done)
        [ "$(echo "$sums" | awk 'NF{print $1}' | sort -u | wc -l)" -gt 1 ] && \
            echo "$p: the artifacts sign different binaries: $(echo "$sums" | awk '{printf "%s=%s ", $2, $1}')" >> "$EV/s1-findings.txt"
    done < "$EV/s1-expected-signatures.txt"
    for a in "${missing_art[@]}"; do echo "artifact not readable or not published: $a" >> "$EV/s1-findings.txt"; done
    if [ -s "$EV/s1-findings.txt" ]; then
        result $n "$name" FAIL "$(wc -l < "$EV/s1-findings.txt") finding(s), first: $(head -1 "$EV/s1-findings.txt" | cut -c1-300) (s1-findings.txt)"
    else
        result $n "$name" PASS "${#arts[@]} artifacts, $(wc -l < "$EV/s1-expected-signatures.txt") signatures each, no enterprise binary"
    fi
}

# ------------------------------------------------------------------------- dev repman API
DEV_TOKEN=""
dev_login() {
    [ -n "$DEV_TOKEN" ] && return
    : "${DLV_REPMAN_USER:?DLV_REPMAN_USER}"; : "${DLV_REPMAN_PASSWORD:?DLV_REPMAN_PASSWORD}"
    DEV_TOKEN=$(python3 -I -c 'import json,os; print(json.dumps({"username":os.environ["DLV_REPMAN_USER"],"password":os.environ["DLV_REPMAN_PASSWORD"]}))' \
        | curl -sk -m 30 -X POST -H 'Content-Type: application/json' --data @- "$DLV_REPMAN_API/api/login" | json 'print(d.get("token",""))')
    [ -n "$DEV_TOKEN" ] || die "login to the development repman refused"
}
# dev <method> <path> [json-body-file]: prints the body, returns non-zero on HTTP >= 400
dev() {
    local m=$1 p=$2 body=${3:-} out code
    dev_login
    out=$(mktemp)
    if [ -n "$body" ]; then
        code=$(curl -sk -m 120 -o "$out" -w '%{http_code}' -X "$m" -H "Authorization: Bearer $DEV_TOKEN" -H 'Content-Type: application/json' --data @"$body" "$DLV_REPMAN_API$p")
    else
        code=$(curl -sk -m 120 -o "$out" -w '%{http_code}' -X "$m" -H "Authorization: Bearer $DEV_TOKEN" "$DLV_REPMAN_API$p")
    fi
    cat "$out"; rm -f "$out"
    [ "$code" -lt 400 ] || { log "dev API $m $p -> HTTP $code"; return 1; }
}
dev_cluster() {
    dev GET "/api/clusters/$DLV_CLUSTER" >/dev/null 2>&1 && return
    log "creating the test cluster $DLV_CLUSTER on the development repman"
    dev POST "/api/clusters/actions/add/$DLV_CLUSTER" >/dev/null || die "cannot create cluster $DLV_CLUSTER"
    sleep 10
}
dev_app_set() {  # <app> <setting> <value>
    local v; v=$(python3 -I -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$3")
    dev POST "/api/clusters/$DLV_CLUSTER/apps/$1/settings/actions/set/$2/$v" >/dev/null
}
dev_app_id() {  # <app-name> -> the app id the settings endpoints take
    dev GET "/api/clusters/$DLV_CLUSTER/topology/apps" | json '
import sys
for a in d or []:
    if a.get("name") == sys.argv[1] or a.get("host") == sys.argv[1]:
        print(a.get("id", "")); break' "$1"
}

# ------------------------------------------------------------------------- GitLab (test group)
gl() {  # <method> <path> [json-body-file]
    local m=$1 p=$2 body=${3:-}
    : "${DLV_GITLAB_TOKEN:?DLV_GITLAB_TOKEN: owner of the test group}"
    if [ -n "$body" ]; then
        curl -fsS -m 60 -X "$m" -H "PRIVATE-TOKEN: $DLV_GITLAB_TOKEN" -H 'Content-Type: application/json' --data @"$body" "$DLV_GITLAB_URL/api/v4$p"
    else
        curl -fsS -m 60 -X "$m" -H "PRIVATE-TOKEN: $DLV_GITLAB_TOKEN" "$DLV_GITLAB_URL/api/v4$p"
    fi
}
urlenc() { python3 -I -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$1"; }
gl_group_id() { gl GET "/groups/$(urlenc "$DLV_GITLAB_GROUP")" | json 'print(d["id"])'; }
# gl_project <name>: (re)created empty, prints its id. A run starts from empty repositories.
gl_project() {
    local name=$1 gid pid body
    pid=$(gl GET "/projects/$(urlenc "$DLV_GITLAB_GROUP/$name")" 2>/dev/null | json 'print(d["id"])' 2>/dev/null)
    if [ -n "$pid" ]; then
        gl DELETE "/projects/$pid" >/dev/null
        # deletion is asynchronous (and may be delayed): wait until the path is free
        for _ in $(seq 1 30); do gl GET "/projects/$pid" >/dev/null 2>&1 || break; sleep 2; done
        gl DELETE "/projects/$pid?permanently_remove=true&full_path=$(urlenc "$DLV_GITLAB_GROUP/$name")" >/dev/null 2>&1
        sleep 3
    fi
    gid=$(gl_group_id)
    body=$(mktemp)
    python3 -I -c 'import json,sys; print(json.dumps({"name":sys.argv[1],"path":sys.argv[1],"namespace_id":int(sys.argv[2]),"visibility":"private","initialize_with_readme":True}))' "$name" "$gid" > "$body"
    pid=$(gl POST /projects "$body" | json 'print(d["id"])')
    rm -f "$body"
    [ -n "$pid" ] || die "cannot create project $DLV_GITLAB_GROUP/$name"
    echo "$pid"
}
# gl_project_token <pid> -> a project token as a registered instance holds (written to stdout,
# the caller keeps it in a 0600 file). Ends after the renewal window: no renewal during the test.
gl_project_token() {
    local body; body=$(mktemp)
    python3 -I -c 'import json,sys,datetime; print(json.dumps({"name":"delivery-e2e","scopes":["api","read_repository","write_repository"],"access_level":40,"expires_at":(datetime.date.today()+datetime.timedelta(days=60)).isoformat()}))' > "$body"
    gl POST "/projects/$1/access_tokens" "$body" | json 'print(d["token"])'
    rm -f "$body"
}
git_auth() {  # git with the test group token, never in a URL or on a printed line
    git -c "http.extraHeader=Authorization: Basic $(printf 'oauth2:%s' "$DLV_GITLAB_TOKEN" | base64 -w0)" "$@"
}

# ------------------------------------------------------------------------- instances under test
# instance <sub> <mode image|package> <image-or-pkg-urls> <plan>
# A registered instance as a client runs it: its own config, its git tokens, a Cloud18 URI in the
# test group; provisioned as an app of the development repman. Writes $W/inst/<sub>/{api,cluster}.
instance() {
    local sub=$1 mode=$2 what=$3 plan=$4 d="$W/inst/$1" main pull mpid ppid mtok ptok pw
    mkdir -p "$d/etc/cluster.d" && chmod 700 "$d"
    log "instance $sub: $mode $what, plan $plan"
    mpid=$(gl_project "$sub-$DLV_ZONE") && ppid=$(gl_project "$sub-$DLV_ZONE-pull") || return 1
    mtok=$(gl_project_token "$mpid") && ptok=$(gl_project_token "$ppid") || return 1
    pw=$(head -c 18 /dev/urandom | base64 | tr -d '/+=')
    umask 077
    printf '%s' "$pw" > "$d/api-password"
    cat > "$d/etc/config.toml" <<EOF
[Default]
http-server = true
http-bind-address = "0.0.0.0"
api-port = "10005"
api-credentials = "admin:$pw"
monitoring-save-config = true
monitoring-datadir = "/var/lib/replication-manager"
monitoring-confdir = "/etc/replication-manager"
include = "/etc/replication-manager/cluster.d"
cloud18 = true
cloud18-domain = "$DLV_GITLAB_GROUP"
cloud18-sub-domain = "$sub"
cloud18-sub-domain-zone = "$DLV_ZONE"
cloud18-gitlab-user = "delivery-e2e"
cloud18-subscription-plan = "$plan"
cloud18-git-project-id = $mpid
cloud18-git-pull-project-id = $ppid
oauth-provider = "$DLV_GITLAB_URL"
git-acces-token = "$mtok"
git-pull-access-token = "$ptok"
EOF
    cat > "$d/etc/cluster.d/e2e.toml" <<EOF
[e2e]
title = "e2e"
db-servers-hosts = "127.0.0.1:3306"
db-servers-credential = "root:none"
cloud18-subscription-plan = "$plan"
EOF
    umask 022
    printf '%s\n' "$mpid" > "$d/main-project-id"; printf '%s\n' "$ppid" > "$d/pull-project-id"
    # the app: the official image as is, or a plain OS image that installs the official package
    local img=$what pkgs=""
    [ "$mode" = package ] && { img=$DLV_PKG_IMAGE_DEB; pkgs=$what; }
    dev_cluster
    dev DELETE "/api/clusters/$DLV_CLUSTER/apps/$sub" >/dev/null 2>&1
    local body; body=$(mktemp); echo '{}' > "$body"
    dev POST "/api/clusters/$DLV_CLUSTER/actions/addserver/$sub/10005/app/$(urlenc "$img")" "$body" > "$EV/inst-$sub-add.json" || { rm -f "$body"; return 1; }
    sleep 5
    local id; id=$(dev_app_id "$sub"); [ -n "$id" ] || { log "app $sub not found after add"; return 1; }
    echo "$id" > "$d/app-id"
    dev_app_set "$id" prov-app-docker-cmd "bash -c 'printenv DLV_BOOT | base64 -d > /tmp/dlv_boot.sh && exec bash /tmp/dlv_boot.sh'"
    dev_app_set "$id" prov-app-memory 2048
    dev_app_set "$id" prov-app-cpu-cores 1
    dev_app_set "$id" prov-app-start-timeout 10m
    # the variables: the boot script, the mode, the packages, the configuration (secret)
    python3 -I - "$d" "$mode" "$pkgs" "$HERE/instance_boot.sh" > "$body" <<'PY'
import base64, io, json, sys, tarfile
d, mode, pkgs, boot = sys.argv[1:5]
buf = io.BytesIO()
with tarfile.open(fileobj=buf, mode="w:gz") as t:
    t.add(d + "/etc", arcname=".")
rows = [
    {"name": "DLV_BOOT", "type": "env", "value": base64.b64encode(open(boot, "rb").read()).decode(), "locked": False},
    {"name": "DLV_MODE", "type": "env", "value": mode, "locked": False},
    {"name": "DLV_PKG_URLS", "type": "env", "value": pkgs, "locked": False},
    {"name": "DLV_ETC_B64", "type": "secret", "value": base64.b64encode(buf.getvalue()).decode(), "locked": False},
]
print(json.dumps(rows))
PY
    dev POST "/api/clusters/$DLV_CLUSTER/apps/$sub/deployment/variables/add" "$body" > /dev/null || { rm -f "$body"; return 1; }
    rm -f "$body"
    dev POST "/api/clusters/$DLV_CLUSTER/apps/$sub/actions/provision" > "$EV/inst-$sub-provision.json" || return 1
    echo "https://$sub.$DLV_CLUSTER.$DLV_APP_DOMAIN:10005" > "$d/api"
}
# inst_api <sub> <method> <path>
inst_api() {
    local d="$W/inst/$1" tok
    tok=$(cat "$d/token" 2>/dev/null)
    if [ -z "$tok" ]; then
        tok=$(python3 -I -c 'import json,sys; print(json.dumps({"username":"admin","password":open(sys.argv[1]).read()}))' "$d/api-password" \
            | curl -sk -m 20 -X POST -H 'Content-Type: application/json' --data @- "$(cat "$d/api")/api/login" | json 'print(d.get("token",""))' 2>/dev/null)
        [ -n "$tok" ] || return 1
        (umask 077; echo "$tok" > "$d/token")
    fi
    curl -sk -m 60 -X "$2" -H "Authorization: Bearer $tok" "$(cat "$d/api")$3"
}
wait_instance() {  # <sub>: its API answers and it pushed its cluster state to its config repo
    local sub=$1 t=0 limit=${2:-1200}
    while [ $t -lt "$limit" ]; do
        if inst_api "$sub" GET /api/clusters/e2e >/dev/null 2>&1 \
           && gl GET "/projects/$(cat "$W/inst/$sub/main-project-id")/repository/files/$(urlenc e2e/clusterstate.json)?ref=main" >/dev/null 2>&1; then
            log "instance $sub up, its state pushed"
            inst_api "$sub" GET /api/monitor > "$EV/inst-$sub-monitor.json" 2>/dev/null
            return 0
        fi
        sleep 15; t=$((t + 15))
    done
    log "instance $sub not up after ${limit}s"
    dev GET "/api/clusters/$DLV_CLUSTER/apps/$sub" > "$EV/inst-$sub-app.json" 2>/dev/null
    return 1
}

# ------------------------------------------------------------------------- back office
BO_REPOS="$W/bo/repos"
bo_db() { MYSQL_PWD="$DLV_BO_DB_PASSWORD" mysql -h"$DLV_BO_DB_HOST" -u"$DLV_BO_DB_USER" "$@"; }
bo_setup() {
    : "${DLV_BO_DIR:?DLV_BO_DIR: a checkout of the back-office repository}"
    : "${DLV_BO_DB_HOST:?DLV_BO_DB_HOST: a test MariaDB}"; : "${DLV_BO_DB_PASSWORD:?DLV_BO_DB_PASSWORD}"
    [ "$DLV_BO_DB_NAME" = dbaas ] && die "DLV_BO_DB_NAME must be a test database, not the back office's"
    [ -n "$DLV_SIGNER_BRANCH" ] && [ "$DLV_SIGNER_BRANCH" != main ] || die "DLV_SIGNER_BRANCH must be a test branch of the plugin store, never main"
    need_jq
    bo_db -e "DROP DATABASE IF EXISTS \`$DLV_BO_DB_NAME\`; CREATE DATABASE \`$DLV_BO_DB_NAME\`" || die "test database not reachable"
    # the back office's own tables (its DDL), the three the delivery reads
    python3 -I - "$DLV_BO_DIR/scripts/dbass-ddl.sql" > "$W/bo-ddl.sql" <<'PY' || die "no back-office DDL"
import re, sys
sql = open(sys.argv[1]).read()
for t in ("clusters", "clusters_config", "clusters_state"):
    m = re.search(r"CREATE TABLE IF NOT EXISTS `%s` \(.*?\) ENGINE=[^;]*;" % t, sql, re.S)
    print(m.group(0))
PY
    bo_db "$DLV_BO_DB_NAME" < "$W/bo-ddl.sql" || die "cannot create the back-office tables"
    mkdir -p "$BO_REPOS/$DLV_GITLAB_GROUP"
}
# bo_harvest: what the back office harvests from the instances' config repositories, for the
# test instances only: clone or pull every repository of the test group, then the rows
# inject_db_from_git.sh extracts (clusters, clusters_config: same SQL), then the real
# inject_cluster_state.sh (clusters_state).
bo_harvest() {
    local name
    for name in $(gl GET "/groups/$(urlenc "$DLV_GITLAB_GROUP")/projects?per_page=100" | json 'print("\n".join(p["path"] for p in d))'); do
        local dir="$BO_REPOS/$DLV_GITLAB_GROUP/$name"
        if [ -d "$dir/.git" ]; then git_auth -C "$dir" pull -q --ff-only || log "pull of $name failed"
        else git_auth clone -q "$DLV_GITLAB_URL/$DLV_GITLAB_GROUP/$name.git" "$dir"; fi
        # the push of inject_plugins.sh uses the remote of the clone: the same header
        git -C "$dir" config http.extraHeader "Authorization: Basic $(printf 'oauth2:%s' "$DLV_GITLAB_TOKEN" | base64 -w0)"
    done
    # from <bo>/scripts, as the back office runs it: paths "../repos/<domain>/<name>/..."
    mkdir -p "$BO_REPOS/../scripts"
    ( cd "$BO_REPOS/../scripts" || exit 1
      find ../repos/ -mindepth 3 -maxdepth 3 -type d 2>/dev/null | grep -v '\.git' | while read -r line; do
          printf "REPLACE into clusters(name) select REPLACE('%s', '../repos/','');" "$line"; done
      echo "TRUNCATE clusters_config;"
      find ../repos/ -mindepth 3 -maxdepth 4 -name "*.toml" 2>/dev/null | while read -r path; do
          while read -r line; do echo "$path = $line"; done < "$path" | grep -v '\[' | sed 's/\"//g' \
            | awk -F" = " '{printf "REPLACE INTO clusters_config( path,variable,value) VALUES(\"%s\", \"%s\",\"%s\");", $1 , $2 , $3}'
      done
    ) | bo_db "$DLV_BO_DB_NAME" || log "harvest SQL failed"
    bo_env bash "$DLV_BO_DIR/scripts/inject_cluster_state.sh" > "$EV/bo-cluster-state-$(date +%s).log" 2>&1
}
bo_env() {
    env DB_HOST="$DLV_BO_DB_HOST" DB_USER="$DLV_BO_DB_USER" DB_NAME="$DLV_BO_DB_NAME" DB_PASSWORD="$DLV_BO_DB_PASSWORD" \
        REPOS_DIR="$BO_REPOS" SIGNER_CLONE="$W/bo/signer" BO_STATE_DIR="$W/bo/state" SIGNER_BRANCH="$DLV_SIGNER_BRANCH" \
        PLUGIN_SIGNER_REPO="$DLV_SIGNER_REPO" PLUGIN_SIGNER_USER="${DLV_SIGNER_USER:-x-access-token}" PLUGIN_SIGNER_TOKEN="$DLV_SIGNER_TOKEN" \
        "$@"
}
# bo_deliver <tag>: the real inject_plugins.sh, its output and status table kept as evidence
bo_deliver() {
    log "back office: inject_plugins.sh ($1)"
    bo_env bash "$DLV_BO_DIR/scripts/inject_plugins.sh" > "$EV/bo-inject-$1.log" 2>&1
    cp "$W/bo/state/plugins.status" "$EV/bo-plugins-status-$1.tsv" 2>/dev/null
}
pull_head() {  # <sub>: the -pull repository's HEAD on GitLab
    gl GET "/projects/$(cat "$W/inst/$1/pull-project-id")/repository/branches/main" | json 'print(d["commit"]["id"])'
}

# ------------------------------------------------------------------------- checks on an instance
# art_sigdir <image-or-package>: the signatures the instance's artifact ships (from scenario 1,
# or extracted now)
art_sigdir() {
    local a=$1 s; case "$a" in http*|docker://*) ;; *) a="docker://$a" ;; esac
    s=$(slug "$a")
    [ -d "$W/art/$s" ] || python3 -I "$HERE/artifacts.py" extract "$a" "$W/art/$s" 2> "$W/art/$s.err"
    echo "$W/art/$s"
}
SIGCHECK=""
sigcheck() {
    if [ -z "$SIGCHECK" ]; then
        SIGCHECK="$W/bin/sigcheck"
        (cd "$SRC_ROOT" && go build -o "$SIGCHECK" ./regtest/delivery/sigcheck) || die "cannot build sigcheck"
    fi
    "$SIGCHECK" "$@"
}
# check_instance <n> <name> <sub> <artifact> <expect-enterprise yes|no>
check_instance() {
    local n=$1 name=$2 sub=$3 art=$4 ent_expected=$5 f="$EV/s$1-$3" probs=()
    local pull="$BO_REPOS/$DLV_GITLAB_GROUP/$sub-$DLV_ZONE-pull" sigdir ent
    ent=$(enterprise_names)
    git_auth -C "$pull" pull -q --ff-only 2>/dev/null
    ls "$pull/plugins" 2>/dev/null | grep -v '\.' | sort > "$f-delivered.txt"
    # 1. what was delivered, against what this release signs
    sigdir=$(art_sigdir "$art")
    ls "$sigdir" 2>/dev/null | sed -n 's/\.sig$//p' | sort > "$f-signed.txt"
    local pub_missing ent_missing ent_present
    pub_missing=$(comm -23 <(grep -vxF -f <(echo "$ent") "$f-signed.txt") "$f-delivered.txt")
    ent_present=$(comm -12 <(echo "$ent" | sort) "$f-delivered.txt")
    [ -n "$pub_missing" ] && probs+=("public plugins signed by the release but not delivered: $(echo $pub_missing)")
    if [ "$ent_expected" = yes ]; then
        ent_missing=$(comm -23 <(echo "$ent" | sort) "$f-delivered.txt")
        [ -n "$ent_missing" ] && probs+=("enterprise plugins not delivered: $(echo $ent_missing)")
    elif [ -n "$ent_present" ]; then
        probs+=("enterprise plugins delivered to a plan without them: $(echo $ent_present)")
    fi
    # 2. what the instance's signature check says of each delivered binary (repman's function)
    if [ -s "$f-delivered.txt" ]; then
        sigcheck "$pull/plugins" "$sigdir" "$sigdir/plugin-signing.pub" > "$f-sigcheck.txt" 2>&1
        local refused; refused=$(grep -c '^REFUSED' "$f-sigcheck.txt")
        [ "$refused" -gt 0 ] && probs+=("$refused delivered plugin(s) fail the release's signature check, e.g. $(grep -m1 '^REFUSED' "$f-sigcheck.txt" | sed "s#$W/##g" | cut -c1-160)")
    fi
    # 3. what the instance itself reports
    inst_api "$sub" POST /api/clusters/e2e/plugins/reload >/dev/null 2>&1
    sleep 20
    inst_api "$sub" GET /api/clusters/e2e/topology/alerts > "$f-alerts.json" 2>/dev/null
    inst_api "$sub" GET /api/clusters/e2e/plugins > "$f-plugins.json" 2>/dev/null
    local w206; w206=$(grep -o 'WARN0206[^"]*"[^}]*' "$f-alerts.json" 2>/dev/null | head -3 | tr '\n' ' ')
    [ -n "$w206" ] && probs+=("instance reports WARN0206: $(echo "$w206" | cut -c1-200)")
    local loaded; loaded=$(json 'print("\n".join(sorted(p["name"] for p in (d or []) if p.get("manifest"))))' < "$f-plugins.json" 2>/dev/null)
    echo "$loaded" > "$f-loaded.txt"
    local not_loaded; not_loaded=$(comm -23 <(grep '^plugin-' "$f-delivered.txt") <(echo "$loaded" | sort))
    [ -n "$not_loaded" ] && probs+=("$(echo "$not_loaded" | wc -l) delivered log plugin(s) not loaded by the instance, e.g. $(echo "$not_loaded" | head -3 | tr '\n' ' ')")
    [ -s "$f-delivered.txt" ] || probs+=("nothing delivered: $(grep -m1 -i 'kept its plugins' "$EV"/bo-inject-*.log | sed 's/^.*inject_plugins: //' | cut -c1-200)")
    printf '%s\n' "${probs[@]}" > "$f-problems.txt"
    if [ ${#probs[@]} -gt 0 ]; then
        result "$n" "$name" FAIL "$(printf '%s; ' "${probs[@]}" | cut -c1-700)(s$n-$sub-*)"
    else
        result "$n" "$name" PASS "$(wc -l < "$f-delivered.txt") plugins delivered, signature check OK, no WARN0206, $(echo "$loaded" | grep -c .) loaded"
    fi
}

# ------------------------------------------------------------------------- scenarios 2, 3, 4, 7
pkg_urls() {  # the server package and its client package, deb, of the release under test
    local line=${DLV_VERSION#v}; line=${line%.*}; local v=${DLV_VERSION#v}
    if [ -n "${DLV_PKG_DEBS:-}" ]; then echo "$DLV_PKG_DEBS"; return; fi
    echo "$DLV_PKG_REPO/deb/pool/$line/r/replication-manager-client/replication-manager-client_${v}_$DLV_ARCH.deb $DLV_PKG_REPO/deb/pool/$line/r/replication-manager-pro/replication-manager-pro_${v}_$DLV_ARCH.deb"
}
plant_enterprise() {  # <sub>: an enterprise plugin in its -pull repo before the delivery (scenario 3)
    local pull="$BO_REPOS/$DLV_GITLAB_GROUP/$1-$DLV_ZONE-pull" e
    e=$(enterprise_names | head -1); [ -n "$e" ] || return
    mkdir -p "$pull/plugins" && printf 'planted by the delivery test\n' > "$pull/plugins/$e"
    git -C "$pull" add "plugins/$e" && git -C "$pull" -c user.name=delivery-e2e -c user.email=delivery-e2e@localhost commit -q -m "delivery test: enterprise plugin present before the delivery" \
        && git_auth -C "$pull" push -q
    echo "$e" > "$W/inst/$1/planted"
}

scenarios_instances() {
    local s2i=s2img s2p=s2pkg s3=s3free s4=s4prev subs=() up=()
    want 2 && subs+=("$s2i:image:$DLV_PRO_IMAGE:support" "$s2p:package:$(pkg_urls):support")
    want 3 && subs+=("$s3:image:$DLV_PRO_IMAGE:free")
    if want 4; then
        if [ -n "$DLV_PREV_PRO_IMAGE" ]; then subs+=("$s4:image:$DLV_PREV_PRO_IMAGE:support")
        else result 4 "previous release keeps its own set" SKIP "DLV_PREV_VERSION not set"; fi
    fi
    [ ${#subs[@]} -gt 0 ] || { want 7 && result 7 "no churn" SKIP "needs scenario 2, 3 or 4 instances"; return; }
    signer_clone; bo_setup
    local e sub mode what plan
    for e in "${subs[@]}"; do
        IFS=: read -r sub mode what plan <<< "${e//https:/https%3A}"
        what=${what//https%3A/https:}
        instance "$sub" "$mode" "$what" "$plan" && up+=("$sub") || log "instance $sub not provisioned"
    done
    for sub in "${up[@]}"; do wait_instance "$sub" || true; done
    bo_harvest
    for sub in "${up[@]}"; do [ "$sub" = "$s3" ] && plant_enterprise "$sub"; done
    # the delivery as the back office runs it, then the instances pull it
    bo_deliver first
    for sub in "${up[@]}"; do git -C "$BO_REPOS/$DLV_GITLAB_GROUP/$sub-$DLV_ZONE-pull" rev-parse HEAD > "$W/inst/$sub/head-after-first" 2>/dev/null; done
    log "waiting ${DLV_PULL_WAIT}s for the instances to pull and load"
    sleep "$DLV_PULL_WAIT"
    local ok
    ok() { [[ " ${up[*]} " == *" $1 "* ]]; }
    if want 2; then
        ok $s2i && check_instance 2 "support plan, -pro image ($DLV_PRO_IMAGE)" $s2i "$DLV_PRO_IMAGE" yes \
               || result 2 "support plan, -pro image" FAIL "instance not provisioned or not up (inst-$s2i-*)"
        local pkg_art; pkg_art=$(echo "$(pkg_urls)" | awk '{print $NF}')
        ok $s2p && check_instance 2 "support plan, package install" $s2p "$pkg_art" yes \
               || result 2 "support plan, package install" FAIL "instance not provisioned or not up (inst-$s2p-*)"
    fi
    if want 3; then
        ok $s3 && check_instance 3 "free plan, -pro image" $s3 "$DLV_PRO_IMAGE" no \
              || result 3 "free plan" FAIL "instance not provisioned or not up (inst-$s3-*)"
    fi
    if want 4 && [ -n "$DLV_PREV_PRO_IMAGE" ]; then
        ok $s4 && check_instance 4 "previous release $DLV_PREV_VERSION after $DLV_VERSION is published" $s4 "$DLV_PREV_PRO_IMAGE" yes \
              || result 4 "previous release keeps its own set" FAIL "instance not provisioned or not up (inst-$s4-*)"
    fi
    if want 7; then
        # a second run with nothing changed: no commit in any -pull repository
        local before after churn=()
        for sub in "${up[@]}"; do pull_head "$sub" > "$W/inst/$sub/head-before-second"; done
        bo_harvest; bo_deliver second
        for sub in "${up[@]}"; do
            before=$(cat "$W/inst/$sub/head-before-second"); after=$(pull_head "$sub")
            [ "$before" != "$after" ] && churn+=("$sub: $(git -C "$BO_REPOS/$DLV_GITLAB_GROUP/$sub-$DLV_ZONE-pull" log --format=%s "$before..$after" 2>/dev/null | head -2 | tr '\n' ' ')")
        done
        if [ ${#churn[@]} -gt 0 ]; then result 7 "no churn (plugins)" FAIL "$(printf '%s; ' "${churn[@]}" | cut -c1-500)"
        else result 7 "no churn (plugins)" PASS "second delivery run: no commit in ${#up[@]} -pull repositories"; fi
        result 7 "no churn (licence)" SKIP "licence delivery needs the CRM test identity (pending decision)"
    fi
}

cleanup() {
    log "removing the test apps and projects"
    local sub
    for sub in s2img s2pkg s3free s4prev; do
        dev POST "/api/clusters/$DLV_CLUSTER/apps/$sub/actions/unprovision" >/dev/null 2>&1
        dev DELETE "/api/clusters/$DLV_CLUSTER/apps/$sub" >/dev/null 2>&1
    done
}

# ------------------------------------------------------------------------- main
[ "${1:-}" = cleanup ] && { cleanup; exit 0; }
log "delivery end-to-end test of $DLV_VERSION (previous: ${DLV_PREV_VERSION:-none}), run $DLV_RUN_ID, scenarios $DLV_SCENARIOS"
want 1 && scenario1
if want 2 || want 3 || want 4 || want 7; then scenarios_instances; fi
want 5 && result 5 "licence (registered, air-gapped, after restart)" SKIP "needs the CRM test identity: pending decision"
want 6 && result 6 "git access survives token expiry" SKIP "needs the CRM test identity: pending decision"

echo
echo "Delivery end-to-end test, $DLV_VERSION, run $DLV_RUN_ID (evidence: $EV)"
sort -s -k1,1n "$RESULTS" | awk -F'\t' '{printf "  %-4s %-60s %s\n      %s\n", $1, $2, $3, $4}'
cp "$RESULTS" "$EV/results.tsv"
grep -q $'\tFAIL\t' "$RESULTS" && exit 1
exit 0
