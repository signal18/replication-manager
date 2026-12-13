#!/bin/bash
# This script is given as sample and might be overwritten on upgrade
# The real script is auto generated based on compliance json and overwrite by go embed

# %%ENV:GENLINE%%

########################
# Helper Functions    #
########################

# Function to add square brackets to IPv6 addresses if not already present
# Parameter: hostname or IP address
# Returns: original string if IPv4/hostname, or IPv6 with brackets if IPv6
add_ipv6_brackets() {
    local addr="$1"
    # Check if it contains a colon (IPv6) and doesn't already have brackets
    if [[ "$addr" == *:* ]] && [[ "$addr" != \[*\]* ]]; then
        echo "[$addr]"
    else
        echo "$addr"
    fi
}

########################
# Global Configuration #
########################

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# MySQL/MariaDB Configuration
# Note: %%ENV:...%% placeholders are replaced during script generation
readonly USER="%%ENV:SVC_CONF_ENV_MYSQL_ROOT_USER%%"
readonly PASSWORD="$MYSQL_ROOT_PASSWORD"
readonly MYSQL_PORT="%%ENV:SERVER_PORT%%"
readonly MYSQL_SERVER="%%ENV:SERVER_HOST%%"
readonly CLUSTER_NAME="%%ENV:SVC_NAMESPACE%%"
readonly DB_CONN_PARAMETERS="-u$USER -h$MYSQL_SERVER -p$PASSWORD -P$MYSQL_PORT"

# Replication Manager Configuration
readonly REPLICATION_MANAGER_ADDR="%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_ADDR%%"
readonly REPLICATION_MANAGER_URL="%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_URL%%"
readonly REPLICATION_MANAGER_HOST="$(add_ipv6_brackets "%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_URL_HOST%%")"
readonly REPLICATION_MANAGER_PORT="%%ENV:SVC_CONF_ENV_REPLICATION_MANAGER_URL_PORT%%"

# Paths
readonly MYSQL_CONF="%%ENV:SVC_CONF_ENV_MYSQL_CONFDIR%%"
readonly DATADIR="%%ENV:SVC_CONF_ENV_MYSQL_DATADIR%%"
readonly CLIENT_BASEDIR="%%ENV:SVC_CONF_ENV_CLIENT_BASEDIR%%"

# Owner for files written into the database volume. The orchestrator gives the
# datadir the database owner UID/GID (prov-db-volume-uid, 1001 for Percona Server
# images), which can differ from the image's "mysql" account; $1 is
# the legacy owner, used when the datadir is missing or owned by root.
db_owner() {
    local owner
    owner=$(stat -c '%u:%g' "$DATADIR" 2>/dev/null)
    if [[ -z "$owner" || "$owner" == 0:* ]]; then
        owner="$1"
    fi
    printf '%s' "$owner"
}

# MariaDB binaries
readonly MARIADB_CLIENT="${CLIENT_BASEDIR}/mariadb"
readonly MARIADB_CHECK="${CLIENT_BASEDIR}/mariadb-check"
readonly MARIADB_DUMP="${CLIENT_BASEDIR}/mariadb-dump"
readonly MARIADB_BACKUP="${CLIENT_BASEDIR}/mariabackup"
readonly MARIADB_UPGRADE="${CLIENT_BASEDIR}/mariadb-upgrade"

# MySQL binaries
readonly MYSQL_CLIENT="${CLIENT_BASEDIR}/mysql"
readonly MYSQL_CHECK="${CLIENT_BASEDIR}/mysqlcheck"
readonly MYSQL_DUMP="${CLIENT_BASEDIR}/mysqldump"
readonly MYSQL_UPGRADE="${CLIENT_BASEDIR}/mysql_upgrade"
# the image's own xtrabackup first; else the one on the PATH (the bundle injected by prov-db-docker-xtrabackup-img,
# which the container definition puts on the PATH)
XTRABACKUP="${CLIENT_BASEDIR}/xtrabackup"
[[ -x "$XTRABACKUP" ]] || XTRABACKUP="$(command -v xtrabackup || echo "$XTRABACKUP")"
readonly XTRABACKUP
readonly INNODBACKUPEX="${CLIENT_BASEDIR}/innobackupex"

# xtrabackup_undo_args fills the array XB_UNDO_ARGS with --innodb-undo-directory=<value>, the running server's own
# setting, for MySQL 8.0 and 8.4 (the series replication-manager's default_path.cnf has a version group for). xtrabackup
# reads the [mysqld] group of my.cnf but not the version specific [mysqld-8.0] / [mysqld-8.4] groups, and the
# default_path.cnf puts the undo tablespaces under .system/innodb/undo in [mysqld] but keeps them in the datadir for
# MySQL 8 (it does not scan hidden folders, #1857): without the server's real setting xtrabackup looks in the wrong
# place and stops with "Cannot create .../undo_001 because ./undo_001 already uses Space ID" (xb_load_tablespaces
# error 110). The value is passed AS IT IS (./ for MySQL 8 here), never turned into an absolute path, and as ONE
# argument (an array, so a space or a glob in it is not split or expanded): xtrabackup writes it into backup-my.cnf, and
# an absolute path would point a server started from that backup at the live server's undo files. The array stays empty
# for another series, or when the server cannot be asked (a warning, with no secret in it, is posted to the job log).
# NOTE: share/scripts/tests/xtrabackup_undo/*.sh extract this function with sed ('/^xtrabackup_undo_args() {/,/^}/'): keep its
# name, and its closing brace alone at the start of a line.
xtrabackup_undo_args() {
    local version undo
    XB_UNDO_ARGS=()
    if ! version=$($BINARY_CLIENT -N -B -e "SELECT @@version" 2>/dev/null); then
        send_lines_to_api "Cannot read the server version: the xtrabackup backup runs without --innodb-undo-directory." "xtrabackup" "$LVL_WARN"
        return 0
    fi
    if [[ -z "$version" ]]; then
        send_lines_to_api "The server version query returned nothing: the xtrabackup backup runs without --innodb-undo-directory." "xtrabackup" "$LVL_WARN"
        return 0
    fi
    case "$version" in
    8.0.* | 8.4.*) ;;
    *) return 0 ;;
    esac
    if ! undo=$($BINARY_CLIENT -N -B -e "SELECT @@innodb_undo_directory" 2>/dev/null); then
        send_lines_to_api "Cannot read innodb_undo_directory: the xtrabackup backup runs without --innodb-undo-directory." "xtrabackup" "$LVL_WARN"
        return 0
    fi
    if [[ -z "$undo" ]]; then
        send_lines_to_api "innodb_undo_directory is empty on this server: the xtrabackup backup runs without --innodb-undo-directory." "xtrabackup" "$LVL_WARN"
        return 0
    fi
    XB_UNDO_ARGS=("--innodb-undo-directory=$undo")
    return 0
}

# Network Configuration
readonly SST_RECEIVER_PORT="%%ENV:SVC_CONF_ENV_SST_RECEIVER_PORT%%"
# The jobs listener (what replication-manager sends to: a backup to restore, a new jobs script,
# a config), on the server's address
readonly JOBS_LISTEN="$(add_ipv6_brackets "%%ENV:SERVER_IP%%"):$SST_RECEIVER_PORT"

# Logs
readonly AUDITLOG="%%ENV:SVC_CONF_ENV_AUDIT_LOG%%"
readonly SQLERRORLOG="%%ENV:SVC_CONF_ENV_SQL_ERROR_LOG%%"
readonly ERRORLOG="%%ENV:SVC_CONF_ENV_ERROR_LOG%%"
readonly SLOWLOG="%%ENV:SVC_CONF_ENV_SLOW_LOG%%"

# Directories
readonly BACKUPDIR="${DATADIR}/.system/backup"
# A restore stages its files in $DATADIR/.system, on the datadir's disk. A
# server configured without ignore_db_dirs=.system lists that folder as the
# database #mysql50#.system, on which every --all-databases dump fails
# (#2202). So the restore that creates the folder owns it and removes it whole
# when it ends, failed or not; the cookie holds the process group of its run,
# whose processes (mbstream, mariabackup, the definitions server) may outlive a
# killed run. A .system found in place is never claimed nor removed.
readonly SYSTEM_DIR="${DATADIR}/.system"
readonly SYSTEM_DIR_COOKIE="${SYSTEM_DIR}/.mrm_created"
readonly TMP_DIR="%%ENV:SVC_CONF_ENV_JOBS_DATADIR%%"
# replication-manager-cli: the jobs' only way to replication-manager, for every call and every
# stream (job, stream --job), signed with the cluster's jobs key. Beside this script (the
# OpenSVC bootstrap and the Kubernetes init container put it there), else in the jobs directory
# (replication-manager copies it there before an on-premise run over SSH, where this script is
# piped into a shell and has no directory of its own), else on the PATH (installed by hand).
# require_repman_client takes the first that runs this script, or downloads one.
REPMAN_CLIENT="$SCRIPT_DIR/replication-manager-cli"
[[ -x "$REPMAN_CLIENT" ]] || REPMAN_CLIENT="$TMP_DIR/replication-manager-cli"
[[ -x "$REPMAN_CLIENT" ]] || REPMAN_CLIENT="$(command -v replication-manager-cli 2>/dev/null || echo "$SCRIPT_DIR/replication-manager-cli")"
# The job subcommands this script calls: a CLI without one of them is too old to run it
# (repman_client_usable). Keep it in step with job_cli's callers.
readonly JOBS_CLI_SUBCOMMANDS="needs receiver state usage log check upgrade config-refresh config-receiver config-dummy"
# The CLI download (fetch_repman_client): scheduler-jobs-cli-fetch ("false" turns it off), the
# public static route the OpenSVC bootstrap and the Kubernetes init container download it from,
# one attempt every JOBS_CLI_FETCH_RETRY seconds of JOBS_CLI_FETCH_TIMEOUT seconds at most, only
# where JOBS_CLI_FETCH_MIN_FREE_KB are free (the CLI is about 150 MB, the directory is on the
# database volume: never fill it)
readonly JOBS_CLI_FETCH="%%ENV:SVC_CONF_ENV_JOBS_CLI_FETCH%%"
# The SHA-256 of the CLI replication-manager serves, written here by replication-manager when it
# renders this script: a download is installed and run only with it. The download's TLS has no
# certificate check (a self-signed certificate, as the bootstrap), so the digest is what proves
# it is replication-manager's CLI, as much as this script itself. Empty when replication-manager
# has no CLI on its host: then nothing is downloaded.
readonly JOBS_CLI_SHA256="%%ENV:SVC_CONF_ENV_JOBS_CLI_SHA256%%"
# this script's file, empty when it is piped into a shell (on-premise over SSH: replication-manager
# copies the CLI before each run there); read here, a function sees "main" instead
readonly JOBS_SCRIPT_FILE="${BASH_SOURCE[0]:-}"
readonly JOBS_CLI_PATH="/static/configurator/bin/replication-manager-cli"
readonly JOBS_CLI_FETCH_RETRY=600
readonly JOBS_CLI_FETCH_TIMEOUT=300
readonly JOBS_CLI_FETCH_MIN_FREE_KB=1048576
readonly LOG_DIR="${TMP_DIR}"
readonly CHECKPOINT_DIR="${TMP_DIR}/checkpoints"
readonly LOCK_DIR="${TMP_DIR}/locks"

# Constants
readonly BATCH_SIZE=5
readonly MAX_RETRIES=3
readonly JOB_STATE_MAX_RETRIES=5
readonly API_LOG_FILE="${LOG_DIR}/api_calls.log"
readonly LOG_MAX_SIZE=1048576  # 1MB

# Job dispatch mode: "sql" (poll jobs table) or "api" (check cookies via API)
# Container mode: %%ENV:SVC_CONF_ENV_JOBS_MODE%% is substituted at tarball build
# SSH mode: REPLICATION_MANAGER_JOBS_MODE is exported by GetSshEnv()
# Resolve jobs mode: env var (SSH mode) → template placeholder (container mode) → default "sql"
_JOBS_MODE="${REPLICATION_MANAGER_JOBS_MODE:-%%ENV:SVC_CONF_ENV_JOBS_MODE%%}"
# If template was not substituted, fall back to sql
if [[ "$_JOBS_MODE" == *"%%ENV:"* ]]; then
    _JOBS_MODE="sql"
fi
readonly JOBS_MODE="$_JOBS_MODE"

# Job types
readonly -a JOBS=(
    "xtrabackup" "mariabackup" "errorlog" "slowquery"
    "auditlog" "sqlerrorlog" "zfssnapback" "optimize" "mariadbupgrade" "ariapack"
    "reseedxtrabackup" "reseedmariabackup"
    "flashbackxtrabackup" "flashbackmariabackup"
    "stop" "restart" "start" "mysqldump" "cpimport"
)

# Logging levels
readonly LVL_ERROR="ERROR"
readonly LVL_WARN="WARN"
readonly LVL_INFO="INFO"
readonly LVL_DEBUG="DEBUG"

# Binary selection (determined later)
BINARY_CLIENT=""
BINARY_CHECK=""
BINARY_DUMP=""

# Partial restore status tracking
PR_STATUS=0
PR_LOG=""
PR_SKIPPED=()
PR_RUN_ID=""
PR_DEFS=""
PR_IS_REPLICA=0
PR_EVENTS_READABLE=1
PR_FILEBASE=""
PR_NEWFILES=""

# OSX support
export PATH="$PATH:/usr/local/bin"

########################
# Binary Selection     #
########################

select_database_binaries() {
    if [[ -x "$MARIADB_CLIENT" ]]; then
        # Use command-line params to preserve existing my.cnf SSL/TLS settings
        BINARY_CLIENT="$MARIADB_CLIENT $DB_CONN_PARAMETERS"
        BINARY_CHECK="$MARIADB_CHECK"
        BINARY_DUMP="$MARIADB_DUMP"
        send_lines_to_api "Using MariaDB binaries." "main" "$LVL_DEBUG"
    elif [[ -x "$MYSQL_CLIENT" ]]; then
        # Use command-line params to preserve existing my.cnf SSL/TLS settings
        BINARY_CLIENT="$MYSQL_CLIENT $DB_CONN_PARAMETERS"
        BINARY_CHECK="$MYSQL_CHECK"
        BINARY_DUMP="$MYSQL_DUMP"
        send_lines_to_api "Using MySQL binaries." "main" "$LVL_DEBUG"
    else
        send_lines_to_api "Neither MariaDB nor MySQL binaries available. Exiting." "main" "$LVL_ERROR"
        return 1
    fi
}
########################
# Utility Functions    #
########################

# Ensure required directories exist
ensure_directories() {
    local -a dirs=("$LOG_DIR" "$CHECKPOINT_DIR" "$LOCK_DIR")
    for dir in "${dirs[@]}"; do
        mkdir -p "$dir" || {
            echo "ERROR: Failed to create directory: $dir" >&2
            return 1
        }
    done
}

# Validate required environment variables
validate_environment() {
    local -a required_vars=(
        "MYSQL_ROOT_PASSWORD"
        "MYSQL_SERVER"
        "MYSQL_PORT"
        "CLUSTER_NAME"
    )

    local missing=()
    for var in "${required_vars[@]}"; do
        if [[ -z "${!var:-}" ]]; then
            missing+=("$var")
        fi
    done

    if [[ ${#missing[@]} -gt 0 ]]; then
        echo "ERROR: Missing required environment variables: ${missing[*]}" >&2
        return 1
    fi
}

########################
# replication-manager  #
########################

# The API address: TLS on the API ports (443, 10005), as replication-manager serves them.
if [[ "$REPLICATION_MANAGER_PORT" == "443" || "$REPLICATION_MANAGER_PORT" == "10005" ]]; then
    readonly JOBS_API_URL="https://$REPLICATION_MANAGER_HOST:$REPLICATION_MANAGER_PORT"
else
    readonly JOBS_API_URL="http://$REPLICATION_MANAGER_HOST:$REPLICATION_MANAGER_PORT"
fi
# The identity of every call and stream: this server of this cluster. The CLI signs with the
# jobs key ($JOBS_API_KEY or /credentials/JOBS_API_KEY), else the database password
# ($MYSQL_ROOT_PASSWORD, read from the environment, never passed as an argument).
readonly -a JOBS_IDENTITY=(--url "$JOBS_API_URL" --cluster "$CLUSTER_NAME" --server "$MYSQL_SERVER" --port "$MYSQL_PORT")

# job_cli SUBCOMMAND ARGS...: one call to replication-manager (replication-manager-cli job).
# Exit codes: 0 done (or yes), 1 no, 2 error, 3 a stream refused.
job_cli() {
    local sub="$1"
    shift
    "$REPMAN_CLIENT" job "$sub" "${JOBS_IDENTITY[@]}" "$@"
}

# stream_cli ARGS...: a stream to replication-manager (--to host:port, stdin, after the job
# stream header) or from it (--listen host:port, to stdout, only with replication-manager's
# header for this server). Two-way: a stream ends when replication-manager closes it.
# Exit codes: 0 done, 1 error, 3 the receiver closed the stream first, or the stream was refused.
stream_cli() {
    "$REPMAN_CLIENT" stream --job "${JOBS_IDENTITY[@]}" "$@"
}

# with_timeout SECONDS COMMAND...: COMMAND bounded by timeout (coreutils), as it is in an image
# without it.
with_timeout() {
    local t="$1"
    shift
    if command -v timeout >/dev/null 2>&1; then
        timeout "$t" "$@"
    else
        "$@"
    fi
}

# repman_client_usable CLI: CLI runs and has every job subcommand this script calls
# (JOBS_CLI_SUBCOMMANDS, in the list its job --help prints). A jobs container whose service
# started before the CLI jobs has none, or the one its init brought then (job needs, receiver,
# state, usage and config only), when replication-manager upgrades its older script live.
# NOTE: cluster/srv_job_cli_fetch_test.go extracts the functions from with_timeout to
# require_repman_client with sed ('/^name() {/,/^}/'): keep each closing brace alone at the start
# of a line.
repman_client_usable() {
    local help sub
    [[ -n "$1" && -f "$1" && -x "$1" ]] || return 1
    help=$(with_timeout 30 "$1" job --help 2>/dev/null) || return 1
    for sub in $JOBS_CLI_SUBCOMMANDS; do
        grep -Eq "^[[:space:]]+${sub}([[:space:]]|\$)" <<<"$help" || return 1
    done
}

# http_body_to FILE: reads an HTTP/1.x answer on stdin, prints its status line and copies its
# body to FILE as it is: bash reads the header lines from a pipe a byte at a time, so the binary
# body that follows stays whole for cat. Exit 0 for a 200 whose body is all there (its
# Content-Length, when given).
http_body_to() {
    local status line len=""
    IFS= read -r status || return 1
    status="${status%$'\r'}"
    printf '%s\n' "$status"
    while IFS= read -r line; do
        line="${line%$'\r'}"
        [[ -z "$line" ]] && break
        if [[ "${line,,}" == content-length:* ]]; then
            len="${line#*:}"
            len="${len//[[:space:]]/}"
        fi
    done
    [[ "$status" =~ ^HTTP/1\.[01]\ 200 ]] || return 1
    cat >"$1" || return 1
    [[ -z "$len" || "$(wc -c <"$1" | tr -d '[:space:]')" == "$len" ]]
}

# download_repman_client FILE: the CLI replication-manager serves ($JOBS_API_URL$JOBS_CLI_PATH,
# public, no login) into FILE, with curl, else wget, else socat (an older script talked only
# through socat: a container that ran one has it), an HTTP/1.0 GET whose header lines are read off
# the stream (http_body_to). TLS without a certificate check, as the bootstrap: replication-manager
# serves a self-signed certificate without monitoring-ssl-cert. JOBS_CLI_FETCH_TIMEOUT seconds at
# most. Exit 0 when FILE holds the whole CLI, else the reason in CLI_FETCH_ERROR.
download_repman_client() {
    local file="$1" t="$JOBS_CLI_FETCH_TIMEOUT" url="$JOBS_API_URL$JOBS_CLI_PATH" out rc target status err
    if command -v curl >/dev/null 2>&1; then
        out=$(curl -fsSk --max-time "$t" -o "$file" "$url" 2>&1)
        rc=$?
        [[ $rc -eq 0 ]] && return 0
        CLI_FETCH_ERROR="curl $url exit $rc${out:+: $out}"
        return 1
    fi
    if command -v wget >/dev/null 2>&1; then
        out=$(with_timeout "$t" wget -q --no-check-certificate -T 60 -O "$file" "$url" 2>&1)
        rc=$?
        [[ $rc -eq 0 ]] && return 0
        CLI_FETCH_ERROR="wget $url exit $rc${out:+: $out}"
        return 1
    fi
    if command -v socat >/dev/null 2>&1; then
        # shut-none: the request's end does not close the TLS session (or the socket's write half)
        # under the answer; -t lets the answer come for the whole timeout once the request is sent
        if [[ "$JOBS_API_URL" == https://* ]]; then
            target="OPENSSL:$REPLICATION_MANAGER_HOST:$REPLICATION_MANAGER_PORT,verify=0,shut-none"
        else
            target="TCP:$REPLICATION_MANAGER_HOST:$REPLICATION_MANAGER_PORT,shut-none"
        fi
        status=$(printf 'GET %s HTTP/1.0\r\nHost: %s:%s\r\nAccept: application/octet-stream\r\nConnection: close\r\n\r\n' "$JOBS_CLI_PATH" "$REPLICATION_MANAGER_HOST" "$REPLICATION_MANAGER_PORT" \
            | with_timeout "$t" socat -T 60 -t "$t" - "$target" 2>"$file.err" | http_body_to "$file")
        rc=$?
        err=$(grep -v "refusing to set empty SNI host name" "$file.err" 2>/dev/null | tail -n 1)
        rm -f "$file.err"
        [[ $rc -eq 0 ]] && return 0
        case "$status" in
        "") CLI_FETCH_ERROR="socat $url: no answer${err:+ ($err)}" ;;
        *" 200"*) CLI_FETCH_ERROR="socat $url: the download was cut short" ;;
        *) CLI_FETCH_ERROR="socat $url: $status" ;;
        esac
        return 1
    fi
    CLI_FETCH_ERROR="no curl, wget or socat in the jobs container to download it with"
    return 1
}

# repman_client_sha256 FILE: its SHA-256 in hexadecimal, with sha256sum, else openssl, else
# shasum. Exit 1 when the jobs container has none of them.
repman_client_sha256() {
    local sum
    if command -v sha256sum >/dev/null 2>&1; then
        sum=$(sha256sum "$1" 2>/dev/null) || return 1
    elif command -v openssl >/dev/null 2>&1; then
        sum=$(openssl dgst -sha256 -r "$1" 2>/dev/null) || return 1
    elif command -v shasum >/dev/null 2>&1; then
        sum=$(shasum -a 256 "$1" 2>/dev/null) || return 1
    else
        return 1
    fi
    printf '%s\n' "${sum%% *}"
}

# fetch_repman_client: downloads the CLI, as the OpenSVC bootstrap and the Kubernetes init
# container do at each start, when no candidate runs this script (require_repman_client): a jobs
# container keeps the CLI of its last start, so an older script replication-manager upgraded live
# finds none, or one too old. Into this script's directory (where the init puts it), else the jobs
# directory, where JOBS_CLI_FETCH_MIN_FREE_KB are free: a temporary file there, checked against
# the SHA-256 replication-manager wrote in this script (JOBS_CLI_SHA256), made executable, run
# (version) and checked (repman_client_usable), then renamed over replication-manager-cli, so a
# run never takes a half-written CLI, nor one that is not replication-manager's. One attempt every
# JOBS_CLI_FETCH_RETRY seconds (the last failed one and why in $TMP_DIR/.cli_fetch_failed); none
# over SSH, none with scheduler-jobs-cli-fetch off, none without the digest. Sets REPMAN_CLIENT,
# else returns 1 with the reason in CLI_FETCH_ERROR.
fetch_repman_client() {
    local mark="$TMP_DIR/.cli_fetch_failed" now last why dir tmp free sum reasons=""
    CLI_FETCH_ERROR=""
    if [[ "$JOBS_CLI_FETCH" == "false" ]]; then
        CLI_FETCH_ERROR="its download is off (scheduler-jobs-cli-fetch)"
        return 1
    fi
    if [[ ! "$JOBS_CLI_SHA256" =~ ^[0-9a-f]{64}$ ]]; then
        CLI_FETCH_ERROR="replication-manager wrote no digest of its CLI in this script to check a download against (no CLI on its host)"
        return 1
    fi
    if [[ -z "$JOBS_SCRIPT_FILE" ]]; then
        CLI_FETCH_ERROR="over SSH replication-manager copies it before each run"
        return 1
    fi
    now=$(date +%s)
    if read -r last why <"$mark" 2>/dev/null && [[ "$last" =~ ^[0-9]+$ ]] && ((now - last < JOBS_CLI_FETCH_RETRY)); then
        CLI_FETCH_ERROR="its last download failed $((now - last)) s ago ($why), the next one in $((JOBS_CLI_FETCH_RETRY - now + last)) s"
        return 1
    fi
    for dir in "$SCRIPT_DIR" "$TMP_DIR"; do
        if [[ ! -d "$dir" || ! -w "$dir" ]]; then
            reasons+="$dir is not writable; "
            continue
        fi
        free=$(df -Pk "$dir" 2>/dev/null | awk 'NR==2 {print $4}')
        if [[ ! "$free" =~ ^[0-9]+$ ]] || ((free < JOBS_CLI_FETCH_MIN_FREE_KB)); then
            reasons+="$dir has ${free:-an unknown number of} KB free, $JOBS_CLI_FETCH_MIN_FREE_KB needed; "
            continue
        fi
        tmp="$dir/replication-manager-cli.download"
        rm -f "$tmp"
        if ! download_repman_client "$tmp"; then
            rm -f "$tmp"
            reasons+="$CLI_FETCH_ERROR; "
            break # the same source, from the other directory, fails the same way
        fi
        if ! sum=$(repman_client_sha256 "$tmp"); then
            rm -f "$tmp"
            reasons+="no sha256sum, openssl or shasum in the jobs container to check the download with; "
            break
        fi
        if [[ "$sum" != "$JOBS_CLI_SHA256" ]]; then
            rm -f "$tmp"
            reasons+="the download is not the CLI replication-manager serves (SHA-256 $sum, $JOBS_CLI_SHA256 expected), never run; "
            break
        fi
        chmod 755 "$tmp"
        if ! with_timeout 30 "$tmp" version >/dev/null 2>&1; then
            rm -f "$tmp"
            reasons+="the download does not run in $dir (a noexec mount, another architecture); "
            continue
        fi
        if ! repman_client_usable "$tmp"; then
            rm -f "$tmp"
            reasons+="the CLI replication-manager serves lacks job subcommands of this script; "
            break
        fi
        if mv -f "$tmp" "$dir/replication-manager-cli"; then
            REPMAN_CLIENT="$dir/replication-manager-cli"
            rm -f "$mark"
            return 0
        fi
        rm -f "$tmp"
        reasons+="the download could not be renamed in $dir; "
    done
    CLI_FETCH_ERROR="${reasons%; }"
    echo "$now $CLI_FETCH_ERROR" >"$mark" 2>/dev/null
    return 1
}

# require_repman_client: the jobs run only with the CLI. It takes the first candidate (beside this
# script, in the jobs directory, on the PATH) that runs this script (repman_client_usable), else
# downloads one (fetch_repman_client) and says so in the job log. When none can be had, a CLI too
# old is kept, as before (the run goes on, its newer calls fail), and without any CLI the run
# stops: nothing reaches replication-manager. Both say why in one line on stderr and in
# $TMP_DIR/jobs-status ("<unix time> failed <why>", the bootstrap's format). There is no fallback
# to another implementation.
require_repman_client() {
    local c old="" why msg
    for c in "$SCRIPT_DIR/replication-manager-cli" "$TMP_DIR/replication-manager-cli" "$(command -v replication-manager-cli 2>/dev/null)"; do
        [[ -n "$c" && -f "$c" && -x "$c" ]] || continue
        if repman_client_usable "$c"; then
            REPMAN_CLIENT="$c"
            rm -f "$TMP_DIR/jobs-status"
            return 0
        fi
        [[ -n "$old" ]] || old="$c"
    done
    why="no replication-manager-cli in $SCRIPT_DIR, in $TMP_DIR nor on the PATH"
    [[ -n "$old" ]] && why="replication-manager-cli $old is too old for this script (job subcommands missing)"
    if fetch_repman_client; then
        rm -f "$TMP_DIR/jobs-status"
        send_lines_to_api "replication-manager-cli downloaded from $JOBS_API_URL$JOBS_CLI_PATH into $REPMAN_CLIENT: $why" "main" "$LVL_INFO"
        return 0
    fi
    msg="$why, and none could be downloaded: $CLI_FETCH_ERROR"
    if [[ -n "$old" ]]; then
        REPMAN_CLIENT="$old"
        echo "WARN: $msg" >&2
        [[ -d "$TMP_DIR" ]] && echo "$(date +%s) failed $msg" >"$TMP_DIR/jobs-status"
        return 0
    fi
    msg="$msg: the jobs reach replication-manager only through it"
    echo "ERROR: $msg" >&2
    [[ -d "$TMP_DIR" ]] && echo "$(date +%s) failed $msg" >"$TMP_DIR/jobs-status"
    return 1
}

# Rotate log file if it exceeds size limit
rotate_log_file() {
    local log_file="$1"
    local max_size="${2:-1048576}"  # Default 1MB

    if [[ ! -f "$log_file" ]]; then
        return 0
    fi

    local filesize=$(stat -c%s "$log_file" 2>/dev/null || echo 0)
    if ((filesize > max_size)); then
        cp -f "$log_file" "${log_file}.bak"
        : > "$log_file"
    fi
}

# Send log lines to the job log, when replication-manager prints that level. The text goes
# as it is (the CLI encodes it); a literal \n is a line break.
# Usage: send_lines_to_api "log_lines" "job_name" "log_level"
send_lines_to_api() {
    local lines="$1"
    local job="${2:-main}"
    local level="${3:-$LVL_DEBUG}"

    rotate_log_file "$API_LOG_FILE"
    printf '%s' "$lines" | job_cli log "$job" "$level" --retries "$MAX_RETRIES" 2>>"$API_LOG_FILE"
}

# Check if a specific task is needed
# Usage: check_task_needs "taskname"
# Returns: 0=needed, 1=not needed, 2=error
check_task_needs() {
    job_cli needs "$1" 2>>"$API_LOG_FILE"
}

# Get the receiver address of a task that streams data. Sets RECEIVER_ADDRESS (empty when the
# task streams nothing), and for mysqldump RECEIVER_DUMP_ARGS and RECEIVER_LOCK_DDL. Returns 0
# on success.
# Usage: get_task_receiver "taskname"
get_task_receiver() {
    local answer
    RECEIVER_ADDRESS="" RECEIVER_DUMP_ARGS="" RECEIVER_LOCK_DDL="" RECEIVER_CPIMPORT_ARGS=""
    answer=$(job_cli receiver "$1" 2>>"$API_LOG_FILE") || return 1
    # host:port, for mysqldump followed by DUMP_ARGS=<base64> and LOCK_DDL=<0|1>, for cpimport by
    # CPIMPORT_ARGS=<base64>
    RECEIVER_ADDRESS="${answer%% *}"
    RECEIVER_DUMP_ARGS=$(echo "$answer" | sed -n 's/.* DUMP_ARGS=\([A-Za-z0-9+\/=]*\).*/\1/p')
    RECEIVER_LOCK_DDL=$(echo "$answer" | sed -n 's/.* LOCK_DDL=\([01]\).*/\1/p')
    RECEIVER_CPIMPORT_ARGS=$(echo "$answer" | sed -n 's/.* CPIMPORT_ARGS=\([A-Za-z0-9+\/=]*\).*/\1/p')
    return 0
}

# Report job state to repman API (api mode only).
# Usage: report_job_state "taskname" "state" ["restore_json"] ["result_json"]
# States: processing, done, error, waiting
report_job_state() {
    local taskname="$1"
    local jobstate="$2"
    # Optional: the task's result as a JSON object (the cpimport load's rows, refused rows, exit
    # code, message, preflight), the job-state body's "result"
    local result_json="${4:-}"
    # Optional: a JSON object (e.g. PARTIAL_RESTORE_JSON) sent as the job-state
    # body's "restore", read by handlerMuxServerJobState
    # (server/api_database.go) for a physical reseed/flashback task's "done"
    # report -- API mode's only transport for this metadata, since there is
    # no jobs-table payload column to write it to in this mode.
    local restore_json="$3"

    # An empty state means the caller has a bug (e.g. an unset result
    # variable) — the route requires a non-empty {jobstate} path segment, so
    # sending this would just 404 against a URL like .../job-state/task/.
    # Fail fast locally instead of spending retries on a request that can
    # never succeed.
    if [[ -z "$jobstate" ]]; then
        send_lines_to_api "report_job_state called with empty state for $taskname" "$taskname" "$LVL_ERROR"
        return 1
    fi

    # done/error are terminal — a dropped report there is what leaves a job
    # stuck with no resolution (the #1690 symptom) — so they get a larger
    # budget to ride out restart/startup timing. processing/waiting use the
    # same budget as log lines; losing one of those doesn't strand the job,
    # since the terminal report (or startup reconciliation) still resolves
    # it later.
    local retries="$MAX_RETRIES"
    case "$jobstate" in
        done|error) retries="$JOB_STATE_MAX_RETRIES" ;;
    esac

    local -a restore=()
    [[ -n "$restore_json" ]] && restore=(--restore "$restore_json")
    [[ -n "$result_json" ]] && restore+=(--result "$result_json")
    if job_cli state "$taskname" "$jobstate" --retries "$retries" "${restore[@]}" 2>>"$API_LOG_FILE"; then
        return 0
    fi
    if [[ -n "$result_json" ]] && job_cli state "$taskname" "$jobstate" --retries "$retries" 2>>"$API_LOG_FILE"; then
        # a replication-manager-cli without --result: the state alone (replication-manager then
        # takes the load as failed, nothing silently counted)
        return 0
    fi

    send_lines_to_api "Failed to report job state $jobstate for $taskname after $retries attempts" "$taskname" "$LVL_ERROR"
    return 1
}

# resolve_dbu_cgroup: locate the cgroup v2 directory whose memory.current /
# cpu.stat / io.stat describe this database's resource use. Two sources,
# orchestrator-agnostic:
#   1. /svc-cgroup -- an explicit read-only bind the orchestrator provides
#      (OpenSVC binds the service pg slice there). Preferred when present.
#   2. Auto-discovery via the database process's own cgroup: find mariadbd/mysqld
#      and read /proc/<pid>/cgroup (a single "0::<path>" line in cgroup v2), then
#      /sys/fs/cgroup<path>. Works on-premise (the job runs on the host, so it
#      sees the DB process and the host cgroupfs) and under Kubernetes when the
#      pod shares its PID namespace and mounts the host cgroupfs.
# Echoes the directory, or nothing when neither source is usable (caller skips).
resolve_dbu_cgroup() {
    if [[ -r /svc-cgroup/memory.current ]]; then
        echo /svc-cgroup
        return 0
    fi
    # the OpenSVC cgroup tree bound at /svc-cgroup-root (a namespace or service name systemd
    # escapes, a dash is \x2d, cannot be bound as the exact slice): the slice by decoded name
    # the namespace and service: the jobs environment's when it has them (an engine app),
    # else the script's own rendered cluster and server (a database service's jobs container
    # gets no REPLICATION_MANAGER_* environment: without this fallback its sensor never found
    # its slice and never pushed a reading)
    local cg_ns="${REPLICATION_MANAGER_CLUSTER_NAME:-$CLUSTER_NAME}" cg_host="${REPLICATION_MANAGER_HOST_NAME:-$MYSQL_SERVER}"
    [[ "$cg_ns" == *%%* ]] && cg_ns=""
    [[ "$cg_host" == *%%* ]] && cg_host=""
    if [[ -d /svc-cgroup-root && -n "$cg_ns" && -n "$cg_host" ]]; then
        local ns="$cg_ns" svc="${cg_host%%.*}" d s
        # The REAL slice is the systemd-escaped spelling (a dash is \x2d, kept literally in
        # the directory name). Next to it the tree may hold EMPTY look-alikes -- the plain
        # dashed name and the backslash-less one (om3 drops the backslash of a bind it
        # cannot spell, and a bind creates the cgroup it names): no processes, no memory
        # controller, cpu.stat at zero. Matched by decoded name the phantom came first and
        # the PostgreSQL sensors reported nothing (preprod 2026-10-07). The escaped path is
        # tried first; a decoded match must carry a readable memory.current.
        s="/svc-cgroup-root/opensvc-ns.${ns//-/\\x2d}.slice/opensvc-ns.${ns//-/\\x2d}-svc.${svc//-/\\x2d}.slice"
        [[ -r "$s/memory.current" ]] && { printf '%s\n' "$s"; return 0; }
        for d in /svc-cgroup-root/opensvc-ns.*.slice; do
            [[ "${d##*/}" == "opensvc-ns.${ns//-/\\x2d}.slice" ]] || continue
            for s in "$d"/opensvc-ns.*-svc.*.slice; do
                [[ "${s##*/}" == "opensvc-ns.${ns//-/\\x2d}-svc.${svc//-/\\x2d}.slice" && -r "$s/memory.current" ]] && { printf '%s\n' "$s"; return 0; }
            done
        done
    fi
    local pid sub base
    pid=$(pgrep -x mariadbd 2>/dev/null | head -1)
    [[ -z "$pid" ]] && pid=$(pgrep -x mysqld 2>/dev/null | head -1)
    [[ -n "$pid" ]] || return 0
    sub=$(awk -F: '$1=="0"{print $3; exit}' "/proc/$pid/cgroup" 2>/dev/null)
    [[ -n "$sub" ]] || return 0
    # Read through the DB process's own mount view first: this reaches the
    # database container's cgroup under Kubernetes (via a shared PID namespace)
    # AND the host cgroupfs on-premise (where root is the host). Fall back to the
    # host cgroupfs path directly.
    for base in "/proc/$pid/root/sys/fs/cgroup" "/sys/fs/cgroup"; do
        [[ -r "${base}${sub}/memory.current" ]] && { echo "${base}${sub}"; return 0; }
    done
}

# read_net_counters: "<rx_octets> <tx_octets>" summed over every interface but lo, from
# the database process's own network namespace view when the process is visible
# (/proc/<pid>/net/dev), else this process's (/proc/net/dev). Both resolve to the same
# pod interface under an orchestrator and to the host NICs on premise. Echoes "0 0" when
# nothing is readable so the caller never breaks.
read_net_counters() {
    local pid f=/proc/net/dev
    pid=$(pgrep -x mariadbd 2>/dev/null | head -1)
    [[ -z "$pid" ]] && pid=$(pgrep -x mysqld 2>/dev/null | head -1)
    [[ -n "$pid" && -r "/proc/$pid/net/dev" ]] && f="/proc/$pid/net/dev"
    awk -F'[: ]+' 'NR>2 && $2!="lo" {rx+=$3; tx+=$11} END{printf "%d %d\n", rx+0, tx+0}' "$f" 2>/dev/null || echo "0 0"
}

# collect_dbu: thin DBU sensor. Reads the database cgroup (see resolve_dbu_cgroup:
# an orchestrator bind at /svc-cgroup, or the DB process's own cgroup discovered
# via /proc) plus the datadir df, and pushes the four raw per-axis maxima to
# repman, which computes the DBU (normalise/pivot/binding) so the client DB CPU
# is never spent on it. Runs once per dbjobs_new invocation (~60s launcher
# cadence). cpu/io are rates vs the previous run's cumulative counters, persisted
# in a checkpoint. Fail-soft: any missing piece just skips the push, never breaks
# the job run.
# read_cgroup_wait_counters <cgroup dir>: the cumulative wait counters of the service's
# cgroup v2 as one JSON object -- cpu.stat nr_periods/nr_throttled/throttled_usec (the
# quota refusing cycles) and the "some"/"full" totals (microseconds) of cpu.pressure,
# io.pressure, memory.pressure (PSI: time tasks were stalled). A missing file reads as 0.
read_cgroup_wait_counters() {
    local cg="$1"
    local np nt tu
    np=$(awk '/^nr_periods/{print $2}' "$cg/cpu.stat" 2>/dev/null)
    nt=$(awk '/^nr_throttled/{print $2}' "$cg/cpu.stat" 2>/dev/null)
    tu=$(awk '/^throttled_usec/{print $2}' "$cg/cpu.stat" 2>/dev/null)
    psi() { awk -v k="$2" '$1==k {for(i=2;i<=NF;i++) if($i ~ /^total=/){sub("total=","",$i); print $i}}' "$1" 2>/dev/null; }
    local cs cf is if_ ms mf
    cs=$(psi "$cg/cpu.pressure" some); cf=$(psi "$cg/cpu.pressure" full)
    is=$(psi "$cg/io.pressure" some);  if_=$(psi "$cg/io.pressure" full)
    ms=$(psi "$cg/memory.pressure" some); mf=$(psi "$cg/memory.pressure" full)
    printf '{"cpuNrPeriods":%d,"cpuNrThrottled":%d,"cpuThrottledUsec":%d,"cpuPressureSomeUsec":%d,"cpuPressureFullUsec":%d,"ioPressureSomeUsec":%d,"ioPressureFullUsec":%d,"memPressureSomeUsec":%d,"memPressureFullUsec":%d}' \
        "${np:-0}" "${nt:-0}" "${tu:-0}" "${cs:-0}" "${cf:-0}" "${is:-0}" "${if_:-0}" "${ms:-0}" "${mf:-0}"
}

collect_dbu() {
    local cg
    cg=$(resolve_dbu_cgroup)
    [[ -n "$cg" && -r "$cg/memory.current" ]] || return 0   # no readable cgroup -> skip

    local now_epoch mem cpu_usec io_ops disk
    now_epoch=$(date +%s)
    mem=$(cat "$cg/memory.current" 2>/dev/null || echo 0)
    cpu_usec=$(awk '/^usage_usec/{print $2}' "$cg/cpu.stat" 2>/dev/null || echo 0)
    # io: sum rios+wios across all block devices (operation counts -> iops)
    io_ops=$(awk '{for(i=1;i<=NF;i++){if($i ~ /^rios=/){sub("rios=","",$i);r+=$i} if($i ~ /^wios=/){sub("wios=","",$i);w+=$i}}} END{printf "%d", r+w+0}' "$cg/io.stat" 2>/dev/null || echo 0)
    # disk: sum df used over mounts UNDER the datadir only (statfs, no du); this
    # excludes host bind-mounts (e.g. zoneinfo) and the initdb volume.
    disk=$(df -B1 2>/dev/null | awk -v d="$DATADIR" 'NR>1 && $NF ~ ("^" d) {s+=$3} END{printf "%d", s+0}')
    # free space of the datadir's file system: what the binlog budget splits (#2142)
    local disk_free
    disk_free=$(df -P -B1 "$DATADIR" 2>/dev/null | awk 'NR==2{printf "%d", $4+0}')

    local ckpt="$CHECKPOINT_DIR/dbu.checkpoint"
    local prev_epoch="" prev_cpu="" prev_io=""
    [[ -s "$ckpt" ]] && read -r prev_epoch prev_cpu prev_io < "$ckpt"
    echo "$now_epoch $cpu_usec $io_ops" > "$ckpt"

    # First run (no baseline) or clock skew -> just seed the checkpoint, no push.
    [[ -z "$prev_epoch" ]] && return 0
    local dt=$((now_epoch - prev_epoch))
    ((dt <= 0)) && return 0

    local cpu_cores io_iops
    cpu_cores=$(awk -v c="$cpu_usec" -v p="$prev_cpu" -v dt="$dt" 'BEGIN{printf "%.4f", (c-p)/(dt*1000000)}')
    io_iops=$(awk -v c="$io_ops" -v p="$prev_io" -v dt="$dt" 'BEGIN{printf "%.4f", (c-p)/dt}')

    local ws we
    ws=$(date -u -d "@$prev_epoch" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)
    we=$(date -u -d "@$now_epoch" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)

    # Internal network: cumulative rx/tx octets of the database's own interfaces, read
    # through the DB process's network namespace (/proc/<pid>/net/dev): the pod eth0 under
    # an orchestrator (the jobs container shares the pod netns), the host NICs on premise.
    # Raw counters only -- repman derives the Mb/s and absorbs resets (cluster_net.go).
    local net_rx net_tx
    read -r net_rx net_tx < <(read_net_counters)
    # cgroup waits: cpu.stat quota throttling and the PSI some/full totals (cpu, io,
    # memory), raw cumulative counters -- repman rates them against its previous sample
    # (srv_cgroup_wait.go) and graphs them as dbu.<cluster>.<host>.wait_*. They say
    # whether the service WAITED, what the CPU usage alone never shows. Engine-agnostic.
    local wait_json
    wait_json=$(read_cgroup_wait_counters "$cg")
    local data="{\"windowStart\":\"$ws\",\"windowEnd\":\"$we\",\"memMaxBytes\":$mem,\"cpuMaxCores\":$cpu_cores,\"ioMaxIops\":$io_iops,\"diskMaxBytes\":$disk,\"diskFreeBytes\":${disk_free:-0},\"wait\":$wait_json,\"netRxBytes\":${net_rx:-0},\"netTxBytes\":${net_tx:-0}}"
    printf '%s' "$data" | job_cli usage >/dev/null 2>>"$API_LOG_FILE" || true
}

# Open the receivers of the configuration check, print their JSON
fetch_config_receiver() {
    local json
    if ! json=$(job_cli config-receiver 2>>"$API_LOG_FILE"); then
        send_lines_to_api "ERROR: Failed to fetch config receiver: $(tail -n 1 "$API_LOG_FILE" 2>/dev/null)" "print-defaults" "$LVL_ERROR"
        return 1
    fi
    printf '%s\n' "$json"
}

# Check if config refresh is needed
need_refresh_config() {
    job_cli config-refresh 2>>"$API_LOG_FILE"
}

# Fetch and extract configuration
# Usage: fetch_and_extract_config "extract_dir"
# replication-manager sends the generated configuration to the jobs listener (config-dummy-sender),
# signed for this server
fetch_and_extract_config() {
    local extract_dir="$1"
    local config_file="$extract_dir/config.tar.gz"
    local listener_timeout=300  # 5 minutes timeout for config delivery
    local rc

    # Remove existing directory and create new one
    rm -rf "$extract_dir"
    mkdir -p "$extract_dir"

    send_lines_to_api "Requesting the config on port $SST_RECEIVER_PORT (timeout: ${listener_timeout}s)..." "print-defaults" "$LVL_DEBUG"
    job_cli config-dummy "$config_file" --listen ":$SST_RECEIVER_PORT" --accept-timeout "$listener_timeout" 2>"$LOG_DIR/config_request.err"
    rc=$?
    if [[ $rc -eq 3 ]]; then
        send_lines_to_api "ERROR: Config stream refused: $(cat "$LOG_DIR/config_request.err" 2>/dev/null)" "print-defaults" "$LVL_ERROR"
        rm -f "$config_file"
        return 1
    elif [[ $rc -ne 0 ]]; then
        send_lines_to_api "ERROR: Config not received: $(cat "$LOG_DIR/config_request.err" 2>/dev/null)" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    # Verify config file was received
    if [[ ! -s "$config_file" ]]; then
        local filesize=$(stat -c%s "$config_file" 2>/dev/null || echo 0)
        send_lines_to_api "ERROR: Received config file is empty (size: $filesize bytes)" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    local filesize=$(stat -c%s "$config_file" 2>/dev/null || echo 0)
    send_lines_to_api "Received config file: $filesize bytes" "print-defaults" "$LVL_DEBUG"

    # Check file type before extraction
    local file_type=$(file -b "$config_file" 2>/dev/null || echo "unknown")
    send_lines_to_api "File type: $file_type" "print-defaults" "$LVL_DEBUG"

    # Check first few bytes (magic numbers)
    local first_bytes=$(head -c 20 "$config_file" | od -An -tx1 | tr -d ' \n')
    send_lines_to_api "First bytes (hex): ${first_bytes:0:40}" "print-defaults" "$LVL_DEBUG"

    # Check if it looks like an HTTP error response
    if head -c 100 "$config_file" | grep -q "^HTTP\|^<html\|^{"; then
        send_lines_to_api "ERROR: Received file appears to be an HTTP error response, not a tarball" "print-defaults" "$LVL_ERROR"
        send_lines_to_api "First 200 bytes: $(head -c 200 "$config_file")" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    # Try to extract tarball
    local tar_output
    send_lines_to_api "Attempting gzip extraction (tar xzf)..." "print-defaults" "$LVL_DEBUG"

    if tar_output=$(tar xzf "$config_file" -C "$extract_dir" 2>&1); then
        send_lines_to_api "Successfully extracted as gzip compressed tar" "print-defaults" "$LVL_DEBUG"
    else
        send_lines_to_api "Gzip extraction failed: $tar_output" "print-defaults" "$LVL_WARN"

        # Try without gzip (maybe it's already uncompressed)
        send_lines_to_api "Trying uncompressed extraction (tar xf)..." "print-defaults" "$LVL_DEBUG"

        if tar_output=$(tar xf "$config_file" -C "$extract_dir" 2>&1); then
            send_lines_to_api "Successfully extracted as uncompressed tar" "print-defaults" "$LVL_DEBUG"
        else
            send_lines_to_api "ERROR: All extraction methods failed" "print-defaults" "$LVL_ERROR"
            send_lines_to_api "Final tar error: $tar_output" "print-defaults" "$LVL_ERROR"

            # Show what we actually got
            send_lines_to_api "First 200 chars of file: $(head -c 200 "$config_file" | cat -v)" "print-defaults" "$LVL_ERROR"

            # Try to identify the file type more specifically
            if command -v file >/dev/null 2>&1; then
                local detailed_type=$(file "$config_file" 2>/dev/null)
                send_lines_to_api "Detailed file type: $detailed_type" "print-defaults" "$LVL_ERROR"
            fi

            return 1
        fi
    fi

    # Set ownership if running as root
    if [[ "$(id -u)" == "0" && -d "$extract_dir/etc/mysql" ]]; then
        chown -R "$(db_owner 999:999)" "$extract_dir/etc/mysql" 2>/dev/null || true
    fi

    return 0
}

# Create dummy config file
create_dummy_config_file() {
    local base_dir="$1"
    local dummy_config_file="$base_dir/dummy.cnf"
    # single-file mode (#1495): conf.d holds the merge without the options this check found
    # unknown; check.d holds it unfiltered, so the check finds them again whatever the mode
    local conf_dir="$base_dir/etc/mysql/conf.d"
    if [[ -d "$base_dir/etc/mysql/check.d" ]]; then
        conf_dir="$base_dir/etc/mysql/check.d"
    fi

    cat > "$dummy_config_file" <<EOF
[mysqld]
!includedir $conf_dir
!includedir $base_dir/etc/mysql/custom.d
EOF

    if [[ $? -ne 0 ]]; then
        send_lines_to_api "ERROR: Failed to create dummy.cnf" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    # Set ownership if running as root
    if [[ "$(id -u)" == "0" ]]; then
        chown "$(db_owner 999:999)" "$dummy_config_file" 2>/dev/null || true
    fi

    return 0
}

# db_server_binary prints the path of the database server binary, mariadbd before mysqld,
# from the PATH then from /usr/sbin: a non-root user's PATH on a Debian or RHEL host does
# not hold /usr/sbin, where the packages install the server. Prints nothing when none is
# found.
db_server_binary() {
    local b
    for b in mariadbd mysqld; do
        if command -v "$b" 2>/dev/null; then
            return 0
        fi
    done
    for b in /usr/sbin/mariadbd /usr/sbin/mysqld; do
        if [[ -x "$b" ]]; then
            echo "$b"
            return 0
        fi
    done
    return 1
}

# ENGINES_BUNDLE_MOUNT: where the jobs container sees the engines bundle (prov_engines_bundle.go
# enginesBundleMount), mounted read-only when the server's db tags ask for engines its image lacks.
ENGINES_BUNDLE_MOUNT="/usr/lib/mysql/plugin-bundle"

# server_plugin_dir prints the plugin directory the running server uses, for the config check: the
# --plugin-dir / --plugin_dir of its command line (its PID file, readable when the jobs share its
# process namespace), else the engines bundle's when it is mounted here, else nothing (the image's
# default directory). Without it, mariadbd --help --verbose could not load the engines of
# plugin-load-add and reported every rocksdb_*, spider_*, s3_*, duckdb_* variable unknown on a
# server where they were active.
server_plugin_dir() {
    local pid_file="$1" pid arg
    if [[ -n "$pid_file" && -r "$pid_file" ]]; then
        pid=$(tr -d '[:space:]' < "$pid_file")
        if [[ -n "$pid" && -r "/proc/$pid/cmdline" ]]; then
            while IFS= read -r arg; do
                case "$arg" in
                    --plugin-dir=*|--plugin_dir=*) echo "${arg#*=}"; return 0 ;;
                esac
            done < <(tr '\0' '\n' < "/proc/$pid/cmdline")
        fi
    fi
    if [[ -d "$ENGINES_BUNDLE_MOUNT/plugin" ]]; then
        echo "$ENGINES_BUNDLE_MOUNT/plugin"
    fi
}

# Send MariaDB defaults over TCP
send_mariadb_defaults() {
    local defaults_file="$1"
    local receiver_addr="$2"
    local log_file="$3"

    local command
    command=$(db_server_binary)
    if [[ -z "$command" ]]; then
        send_lines_to_api "ERROR: Neither 'mariadbd' nor 'mysqld' found in PATH or /usr/sbin" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    # Run command and capture output
    local output=$($command --defaults-file="$defaults_file" --print-defaults 2>&1)

    if [[ $? -ne 0 ]]; then
        send_lines_to_api "ERROR: Failed to execute $command: $output" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    # Process output: replace ' --' with newline
    local processed_output=$(echo "$output" | sed 's/ --/\n--/g')

    # Detect unknown variables via --help --verbose and append them
    # so repman can present them in the configurator for user action.
    # The grep+sed pattern matches MariaDB/MySQL "unknown variable 'name=value'" format.
    # If the message format changes in future versions, this silently produces no output.
    # With the server's plugin directory (server_plugin_dir), and the bundle's libraries for this
    # command only, the engines of plugin-load-add load and their variables are known.
    local plugin_dir plugin_args=() lib_path="${LD_LIBRARY_PATH:-}"
    plugin_dir=$(server_plugin_dir "${CURRENT_PID_FILE:-}")
    if [[ -n "$plugin_dir" ]]; then
        plugin_args=(--plugin-dir="$plugin_dir")
        if [[ "$plugin_dir" == "$ENGINES_BUNDLE_MOUNT"/* && -d "$ENGINES_BUNDLE_MOUNT/lib" ]]; then
            lib_path="$ENGINES_BUNDLE_MOUNT/lib${lib_path:+:$lib_path}"
        fi
        send_lines_to_api "Config check with the server's plugin directory $plugin_dir" "print-defaults" "$LVL_DEBUG"
    fi
    local unknown_vars=$(LD_LIBRARY_PATH="$lib_path" $command --defaults-file="$defaults_file" "${plugin_args[@]}" --help --verbose 2>&1 | grep "unknown variable" | sed "s/.*unknown variable '\\([^']*\\)'.*/\\1/" || true)
    if [[ -n "$unknown_vars" ]]; then
        while IFS= read -r bad_var; do
            if [[ -n "$bad_var" ]]; then
                processed_output="${processed_output}
# unknown:${bad_var}"
                send_lines_to_api "Unknown variable detected: $bad_var" "print-defaults" "$LVL_WARN"
            fi
        done <<< "$unknown_vars"
    else
        send_lines_to_api "No unknown variables detected in config" "print-defaults" "$LVL_DEBUG"
    fi

    # Send to replication-manager's receiver
    local recv_host="${receiver_addr%:*}"
    local recv_port="${receiver_addr##*:}"

    if ! echo "$processed_output" | stream_cli --to "$(add_ipv6_brackets "$recv_host"):$recv_port" 2>>"$API_LOG_FILE"; then
        send_lines_to_api "ERROR: Failed to send data to $receiver_addr" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    # Log output
    echo "$processed_output" > "$log_file"

    send_lines_to_api "Output sent to $receiver_addr and logged to $log_file" "print-defaults" "$LVL_DEBUG"
    return 0
}

# Read command line arguments from /proc
read_cmdline_args() {
    local pid="$1"
    local cmdline_path="/proc/$pid/cmdline"

    if [[ ! -f "$cmdline_path" ]]; then
        send_lines_to_api "ERROR: Cannot read cmdline for PID $pid" "print-defaults" "$LVL_ERROR"
        return 1
    fi

    tr '\0' '\n' < "$cmdline_path"
}

# Print defaults from PID file
print_defaults_from_pidfile() {
    local monitor_addr="$1"
    local current_port="$2"
    local current_pid_file="$3"
    local default_config_path="$4"
    local log_file="$5"

    # If pid_file doesn't exist, use default config
    if [[ -z "$current_pid_file" || ! -f "$current_pid_file" ]]; then
        send_lines_to_api "PID file not found, using default config path" "print-defaults" "$LVL_INFO"
        send_mariadb_defaults "$default_config_path" "$monitor_addr:$current_port" "$log_file"
        return $?
    fi

    # Read PID from file
    local pid=$(cat "$current_pid_file" | tr -d '[:space:]')

    if [[ -z "$pid" ]]; then
        send_lines_to_api "PID file is empty" "print-defaults" "$LVL_WARN"
        return 1
    fi

    # Check if process exists
    if [[ ! -d "/proc/$pid" ]]; then
        send_lines_to_api "Process with PID $pid not found" "print-defaults" "$LVL_WARN"
        return 1
    fi

    # Read command line arguments
    local defaults_file=""
    while IFS= read -r arg; do
        if [[ "$arg" == --defaults-file=* ]]; then
            defaults_file="${arg#--defaults-file=}"
            break
        fi
    done < <(read_cmdline_args "$pid")

    # Use default if not found
    if [[ -z "$defaults_file" ]]; then
        defaults_file="$default_config_path"
    fi

    # Send defaults
    send_mariadb_defaults "$defaults_file" "$monitor_addr:$current_port" "$log_file"
}

# Print defaults for fetch (dummy config)
print_defaults_for_fetch() {
    local monitor_addr="$1"
    local dummy_port="$2"
    local default_config_path="$3"
    local log_file="$4"

    # Under the jobs directory, which exists and belongs to the jobs user on every
    # orchestrator: /bootstrap is the OpenSVC container layout, absent on an on-premise host
    # and not creatable there by a non-root jobs user. Unset, the path would be /dummy.
    if [[ -z "$TMP_DIR" || ! -d "$TMP_DIR" ]]; then
        send_lines_to_api "ERROR: the jobs directory '$TMP_DIR' does not exist" "print-defaults" "$LVL_ERROR"
        return 1
    fi
    local extract_dir="$TMP_DIR/dummy" rc=1

    # Fetch and extract configuration
    if ! fetch_and_extract_config "$extract_dir"; then
        send_lines_to_api "ERROR: Failed to fetch and extract configuration" "print-defaults" "$LVL_ERROR"
    elif ! create_dummy_config_file "$extract_dir"; then
        send_lines_to_api "ERROR: Failed to create dummy.cnf file" "print-defaults" "$LVL_ERROR"
    elif send_mariadb_defaults "$extract_dir/dummy.cnf" "$monitor_addr:$dummy_port" "$log_file"; then
        send_lines_to_api "Dry run (dummy) completed successfully" "print-defaults" "$LVL_DEBUG"
        rc=0
    else
        send_lines_to_api "ERROR: Dry run (dummy) failed" "print-defaults" "$LVL_ERROR"
    fi
    # The fetched configuration is not kept between runs: it may hold credentials, and
    # nothing reads it once its defaults are sent.
    rm -rf "$extract_dir"
    return $rc
}

# Parse JSON field (simple grep-based parser for portability)
parse_json_field() {
    local json="$1"
    local field="$2"
    echo "$json" | grep -o "\"$field\":\"[^\"]*\"" | cut -d'"' -f4
}

# Main function to run config print jobs
run_config_print_jobs() {
    send_lines_to_api "Fetching config receiver information..." "print-defaults" "$LVL_DEBUG"

    # Fetch receiver info
    local receiver_json=$(fetch_config_receiver) || return 1

    # Parse JSON response
    local monitor_address=$(parse_json_field "$receiver_json" "monitor_address")
    local dummy_config_port=$(parse_json_field "$receiver_json" "dummy_config_port")
    local current_config_port=$(parse_json_field "$receiver_json" "current_config_port")
    local current_pid_file=$(parse_json_field "$receiver_json" "current_pid_file")
    local default_config_path=$(parse_json_field "$receiver_json" "default_config_dir")
    # read by send_mariadb_defaults (server_plugin_dir) in both checks
    CURRENT_PID_FILE="$current_pid_file"

    send_lines_to_api "Monitor Address: $monitor_address, Dummy Port: $dummy_config_port, Current Port: $current_config_port" "print-defaults" "$LVL_DEBUG"

    # Prepare log files
    local dummy_log="$LOG_DIR/dummy.log"
    local current_log="$LOG_DIR/current.log"

    # Run both jobs in parallel
    print_defaults_for_fetch "$monitor_address" "$dummy_config_port" "$default_config_path" "$dummy_log" &
    local pid_dummy=$!

    print_defaults_from_pidfile "$monitor_address" "$current_config_port" "$current_pid_file" "$default_config_path" "$current_log" &
    local pid_current=$!

    # Wait for both to complete
    wait $pid_dummy
    local status_dummy=$?

    wait $pid_current
    local status_current=$?

    # Log results
    send_lines_to_api "Both configuration checks completed." "print-defaults" "$LVL_INFO"
    send_lines_to_api "Dummy result: $([ $status_dummy -eq 0 ] && echo 'Success' || echo 'Failed') - Output in $dummy_log" "print-defaults" "$LVL_INFO"
    send_lines_to_api "Current result: $([ $status_current -eq 0 ] && echo 'Success' || echo 'Failed') - Output in $current_log" "print-defaults" "$LVL_INFO"

    return 0
}

################################
# Log Processing Functions     #
################################

# Function to create a manual lock file
create_log_lock_file() {
    local lock_file="$1"
    local job="$2"
    if [ -e "$lock_file" ]; then
        send_lines_to_api "Lock file $lock_file for $job exists. Exiting." "$job" "$LVL_DEBUG"
        return 1
    fi
    touch "$lock_file"
    return 0
}

# Function to remove a manual lock file
remove_log_lock_file() {
    local lock_file="$1"
    if [ -e "$lock_file" ]; then
        rm -f "$lock_file"
    fi
}

# Function to remove a run directory lock file
remove_run_lockdir() {
    local job="$1"
    local sleeptime=$2
    local run_lockdir="$LOG_DIR/$job.run"
    local lock_file="$LOCK_DIR/${job}_lockfile"

    local wait=0
    local max_wait=10  # Maximum wait time in seconds

    # Wait for the lock file before removing the run lockdir
    if [ -e "$lock_file" ]; then
        while [ -e "$lock_file" ] && [ $wait -lt $max_wait ]; do
            sleep 1
            ((wait++))
        done
    fi

    # Remove the run lockdir if it exists (with the owner PID a job's
    # lockdir holds, see recoverDeadJobs)
    if [ -d "$run_lockdir" ]; then
        rm -f "$run_lockdir/pid" "$run_lockdir/start"
        rmdir "$run_lockdir"
    fi

    # Give some time for log processing to complete
    if [ -n "$sleeptime" ]; then
        sleep "$sleeptime"
    fi
}

# Function to wait for the .run file with a timeout
wait_for_run_lockdir() {
    local run_lockdir="$1"
    local job="$2"
    local timeout=30
    local start_time=$(date +%s)

    send_lines_to_api "Waiting for $run_lockdir directory...\n" "$job" "$LVL_DEBUG"
    while [[ ! -d "$run_lockdir" ]]; do
        sleep 0.5
        local current_time=$(date +%s)
        local elapsed=$((current_time - start_time))
        if ((elapsed >= timeout)); then
            send_lines_to_api "Timeout reached while waiting for $job.run lockdir.\n" "$job" "$LVL_ERROR"
            return 1
        fi
    done
    send_lines_to_api "$run_lockdir directory found...\n" "$job" "$LVL_DEBUG"
    return 0
}

# Function to wait for the .run file with a timeout
wait_for_log_file() {
    local logfile="$1"
    local job="$2"
    local timeout=60
    local start_time=$(date +%s)

    send_lines_to_api "Waiting for $logfile file...\n" "$job" "$LVL_DEBUG"
    while [[ ! -f "$logfile" ]]; do
        sleep 0.5
        local current_time=$(date +%s)
        local elapsed=$((current_time - start_time))
        if ((elapsed >= timeout)); then
            send_lines_to_api "Timeout reached while waiting for $logfile file. Please check log manually if needed. \n" "$job" "$LVL_ERROR"
            return 1
        fi
    done
    send_lines_to_api "$logfile file found...\n" "$job" "$LVL_DEBUG"
    return 0
}

read_log_file() {
    local log_file="$1"
    local checkpoint_file="$2"
    local job="$3"
    local run_lockdir="$4"
    local batch_var="$5"

    local last_read=0
    local current_line=$((last_read + 1))
    local num_lines=$(wc -l < "$log_file")
    local batch=""

    if [[ -s "$checkpoint_file" ]]; then
        last_read=$(cat "$checkpoint_file")
        current_line=$((last_read + 1))
    fi

    if [ "$current_line" -gt "$num_lines" ]; then
        return
    fi

    if [ -f "$log_file" ]; then
        while IFS= read -r line; do
            if [[ ! -d "$run_lockdir" ]]; then
                send_lines_to_api "Run file has been deleted. Processing remaining lines.\n" "$job" "$LVL_DEBUG"
                break
            fi

            batch+="$line"$'\n'
            if ((current_line % BATCH_SIZE == 0)); then
                send_lines_to_api "$batch" "$job" "$LVL_DEBUG"
                batch=""
            fi

            echo "$current_line" >"$checkpoint_file"
            ((current_line++))

        done < <(sed -n "${current_line},\$p" "$log_file")

        # Send any remaining lines in the batch after the first loop
        if [[ -n "$batch" ]]; then
            send_lines_to_api "$batch" "$job" "$LVL_DEBUG"
        fi
    fi
}

# Function to process a log file
process_log_file() {
    local job="$1"
    local log_file
    case "$job" in
    "mariabackup"|"xtrabackup"|"mysqldump")
        log_file="$LOG_DIR/backup.out"
        ;;
    "reseedmariabackup"|"reseedxtrabackup")
        log_file="$LOG_DIR/reseed.out"
        ;;
    "flashbackmariabackup"|"flashbackxtrabackup")
        log_file="$LOG_DIR/flash.out"
        ;;
    *)
        log_file="$LOG_DIR/$job.process.out"
        ;;
    esac

    local checkpoint_file="$CHECKPOINT_DIR/$job.checkpoint"
    local run_lockdir="$LOG_DIR/$job.run"
    local lock_file="$LOCK_DIR/${job}_lockfile"

    if ! create_log_lock_file "$lock_file" "$job"; then
        return
    fi

    # Ensure lock file is removed on script exit. Using trap to handle unexpected exit. This will not interfere with other traps since it's a separate subshell.
    trap 'remove_log_lock_file "$lock_file"' EXIT

    if ! wait_for_run_lockdir "$run_lockdir" "$job"; then
        remove_log_lock_file "$lock_file"
        return
    fi

    if ! wait_for_log_file "$log_file" "$job"; then
        remove_log_lock_file "$lock_file"
        return
    fi

    local last_line=0
    if [[ -f "$checkpoint_file" ]]; then
        last_line=$(cat "$checkpoint_file")
    fi

    send_lines_to_api "Last checkpoint on "$checkpoint_file" is: $last_line.\n" "$job" "$LVL_DEBUG"

    local exec_once=1

    # processing until the end of the file and loop until run file deleted
    while [[ -d "$run_lockdir" ]] || [[ "$exec_once" -eq 1 ]]; do
        exec_once=0
        read_log_file "$log_file" "$checkpoint_file" "$job" "$run_lockdir"
    done

    # Final pass: process any remaining lines after run lockdir is deleted
    local last_read=0
    local current_line=1
    local num_lines=$(wc -l < "$log_file")
    local batch=""

    if [[ -s "$checkpoint_file" ]]; then
        last_read=$(cat "$checkpoint_file")
        current_line=$((last_read + 1))
    fi

    if [ "$current_line" -le "$num_lines" ] && [ -f "$log_file" ]; then
        while IFS= read -r line; do
            batch+="$line"$'\n'
            if ((current_line % BATCH_SIZE == 0)); then
                send_lines_to_api "$batch" "$job" "$LVL_DEBUG"
                batch=""
            fi

            echo "$current_line" >"$checkpoint_file"
            ((current_line++))
        done < <(sed -n "${current_line},\$p" "$log_file")

        if [[ -n "$batch" ]]; then
            send_lines_to_api "$batch" "$job" "$LVL_DEBUG"
        fi
    fi

    send_lines_to_api "Removing checkpoint file.\n" "$job" "$LVL_DEBUG"
    rm -f "$checkpoint_file"

    remove_log_lock_file "$lock_file"
}

#################################
# Job Related Functions     #
#################################

dblogfile() {
    local DBLOG="$1"
    local JOB="$2"
    local STATEFILE="$TMP_DIR/${JOB}.state"

    # Ensure log file exists
    [ ! -f "$DBLOG" ] && touch "$DBLOG"

    local LAST_LINE=""
    [ -f "$STATEFILE" ] && LAST_LINE=$(cat "$STATEFILE")

    local NEXT_LINE=1

    if [ -n "$LAST_LINE" ]; then
        # Find the last occurrence of LAST_LINE
        if grep -Fxn -- "$LAST_LINE" "$DBLOG" >$TMP_DIR/match_pos; then
            local LAST_MATCH_LINE
            LAST_MATCH_LINE=$(cut -d: -f1 $TMP_DIR/match_pos | tail -n 1)
            NEXT_LINE=$((LAST_MATCH_LINE + 1))
        fi
    fi

    # Extract new lines into temporary file (TMP_DIR, not the unset TMPDIR)
    local TMPLOG="$TMP_DIR/${JOB}.newlines"
    tail -n +"$NEXT_LINE" "$DBLOG" > "$TMPLOG"

    # If DB log has new content
    if [ -s "$TMPLOG" ]; then
        # Send the new lines to replication-manager's receiver
        if stream_cli --to "$ADDRESS" < "$TMPLOG" &>"$LOG_DIR/$JOB.process.out"; then
            # Persist the streaming offset: remember the last non-empty line we
            # just streamed so the next run resumes AFTER it (grep -Fxn on the
            # source) instead of re-sending the whole file from line 1. Without
            # this the state file never exists, NEXT_LINE stays 1, and every run
            # re-streams the entire log -> the collected copy inflates ~100x.
            local LAST_SENT
            LAST_SENT=$(grep -v '^$' "$TMPLOG" | tail -n 1)
            [ -n "$LAST_SENT" ] && printf '%s\n' "$LAST_SENT" > "$STATEFILE"
        fi
    else
        # Send empty payload
        stream_cli --to "$ADDRESS" </dev/null &>"$LOG_DIR/$JOB.process.out"
    fi
}

##################################

# listenerCleaner stops a listener left on the jobs port by an earlier run (when the image has
# lsof; a listener otherwise ends at its accept timeout).
listenerCleaner() {
    local pid=$(lsof -t -i:$SST_RECEIVER_PORT -sTCP:LISTEN 2>/dev/null)
    if [[ -n "$pid" ]]; then
        kill -9 $pid
    fi
}

# run_mariadb_upgrade upgrades the system tables of this server with the upgrade tool of
# its own release (#2022): mariadb-upgrade, mysql_upgrade before it, from the database
# image this container runs. --upgrade-system-tables: the system tables only, no check of
# every user table (hours on a large server); --force: also when the server already
# records its version as upgraded (a stale or missing upgrade marker). Nothing is written
# to the binary log (the tool's default): every server is upgraded by its own task. The
# tool's exit code decides the job's outcome (mariadb_upgrade_succeeded).
run_mariadb_upgrade() {
    local job="$1" tool="" rc
    if [[ -x "$MARIADB_UPGRADE" ]]; then
        tool="$MARIADB_UPGRADE"
    elif [[ -x "$MYSQL_UPGRADE" ]]; then
        tool="$MYSQL_UPGRADE"
    fi
    rm -f "$LOG_DIR/$job.rc"
    if [[ -z "$tool" ]]; then
        # the job log streams $job.process.out: it says why, like the job's result
        echo "No mariadb-upgrade nor mysql_upgrade in $CLIENT_BASEDIR" | tee "$LOG_DIR/$job.process.out" >"$LOG_DIR/$job.out"
        echo 127 >"$LOG_DIR/$job.rc"
        return
    fi
    $tool $DB_CONN_PARAMETERS --upgrade-system-tables --force &>"$LOG_DIR/$job.process.out"
    rc=$?
    echo "$rc" >"$LOG_DIR/$job.rc"
    {
        echo "$(basename "$tool") --upgrade-system-tables exited with $rc"
        tail -n 20 "$LOG_DIR/$job.process.out"
    } >"$LOG_DIR/$job.out"
}

# The cpimport task (replication-plugin-columnstore-cpimport, CDC_CORE.md "The cpimport loader"): a CDC
# version's ColumnStore table loaded by cpimport here, its rows read from the replication plugin's
# receiver (RECEIVER_ADDRESS) after the request's token. The arguments (RECEIVER_CPIMPORT_ARGS, base64,
# one per line): the token, the database, the table, then cpimport's options. cpimport is the
# image's own, else the engines bundle's ColumnStore. Before any row is read, the preflight checks
# what cpimport needs here: /dev/shm of 1 GB or more (the server's, where the BRM lives), the
# ColumnStore configuration, the DBRM controller (8616) and the WriteEngineServer (8630); a failed
# preflight reads nothing (the plugin loads with LOAD DATA). Sets CPIMPORT_RESULT (JSON) and
# CPIMPORT_RC.
readonly CS_BUNDLE_ROOT="/usr/lib/mysql/plugin-bundle/columnstore/root"
readonly CPIMPORT_SHM_MIN_KB=1048576

# json_text: $1 as a JSON string's content (quotes, backslashes and control characters dropped:
# cpimport colours its output with escape sequences)
json_text() {
    printf '%s' "$1" | tr '\n\r\t' '   ' | tr -d '"\\\000-\037\177' | cut -c1-900
}

cpimport_result() {
    # rows errors exit preflight(true|false) message
    CPIMPORT_RESULT=$(printf '{"rows":%d,"errors":%d,"exit":%d,"preflight":%s,"message":"%s"}' "${1:-0}" "${2:-0}" "${3:-1}" "$4" "$(json_text "$5")")
}

# cpimport_tools: CPIMPORT (the binary) and its environment (PATH, LD_LIBRARY_PATH) for this run.
# cpimport runs cpimport.bin from /usr/bin by its full path (this node is a PM): from the engines
# bundle, it is linked there (the jobs container's own filesystem, never the image's file)
cpimport_tools() {
    CPIMPORT="$(command -v cpimport 2>/dev/null)"
    if [[ -z "$CPIMPORT" && -x "$CS_BUNDLE_ROOT/usr/bin/cpimport" ]]; then
        CPIMPORT="$CS_BUNDLE_ROOT/usr/bin/cpimport"
        export PATH="$CS_BUNDLE_ROOT/usr/bin:$PATH"
        export LD_LIBRARY_PATH="$CS_BUNDLE_ROOT/usr/lib:$CS_BUNDLE_ROOT/usr/lib/x86_64-linux-gnu:$CS_BUNDLE_ROOT/usr/lib/aarch64-linux-gnu:$CS_BUNDLE_ROOT/usr/lib/mysql:/usr/lib/mysql/plugin-bundle/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
        [[ -e /usr/bin/cpimport.bin ]] || ln -s "$CS_BUNDLE_ROOT/usr/bin/cpimport.bin" /usr/bin/cpimport.bin 2>/dev/null
    fi
    [[ -n "$CPIMPORT" && -x /usr/bin/cpimport.bin ]]
}

# cpimport_port_open host port: the port answers
cpimport_port_open() {
    timeout 5 bash -c "exec 3<>/dev/tcp/$1/$2" 2>/dev/null
}

# cpimport_preflight: "" when cpimport can run here, else why
cpimport_preflight() {
    local shm host
    cpimport_tools || { echo "no cpimport (or no /usr/bin/cpimport.bin): the image ships none and the engines bundle has no ColumnStore"; return; }
    [[ -r /etc/columnstore/Columnstore.xml ]] || { echo "no /etc/columnstore/Columnstore.xml in the jobs container (the ColumnStore volumes are not mounted: restart the service from replication-manager)"; return; }
    shm=$(df -Pk /dev/shm 2>/dev/null | awk 'NR==2 {print $2}')
    if [[ -z "$shm" || "$shm" -lt $CPIMPORT_SHM_MIN_KB ]]; then
        echo "/dev/shm is ${shm:-unknown} KB, cpimport needs 1 GB or more (the ColumnStore workernode dies short of it)"
        return
    fi
    host=$(sed -n '/<DBRM_Controller>/,/<\/DBRM_Controller>/s/.*<IPAddr>\(.*\)<\/IPAddr>.*/\1/p' /etc/columnstore/Columnstore.xml | head -1)
    host="${host:-127.0.0.1}"
    cpimport_port_open "$host" 8616 || { echo "the DBRM controller $host:8616 does not answer"; return; }
    cpimport_port_open 127.0.0.1 8630 || { echo "the WriteEngineServer 127.0.0.1:8630 does not answer"; return; }
}

run_cpimport() {
    local job="$1" out="$LOG_DIR/$1.process.out" why host port token db table rows errors owner
    local -a args
    CPIMPORT_RC=1
    : >"$out"
    if [[ -z "$RECEIVER_CPIMPORT_ARGS" || -z "$RECEIVER_ADDRESS" ]]; then
        cpimport_result 0 0 -1 true "no load arguments from replication-manager"
        return
    fi
    mapfile -t args < <(echo "$RECEIVER_CPIMPORT_ARGS" | base64 -d)
    token="${args[0]}" db="${args[1]}" table="${args[2]}"
    args=("${args[@]:3}")
    why=$(cpimport_preflight)
    if [[ -n "$why" ]]; then
        echo "cpimport preflight: $why" >>"$out"
        cpimport_result 0 0 -1 true "preflight: $why"
        return
    fi
    cpimport_tools
    host="${RECEIVER_ADDRESS%:*}" port="${RECEIVER_ADDRESS##*:}"
    host="${host#[}" host="${host%]}"
    if ! exec 4<>"/dev/tcp/$host/$port"; then
        cpimport_result 0 0 -1 true "the plugin's receiver $RECEIVER_ADDRESS does not answer"
        return
    fi
    printf '%s\n' "$token" >&4
    echo "cpimport into $db.$table from $RECEIVER_ADDRESS" >>"$out"
    # as the owner of ColumnStore's storage (the server's processes run as it): the extents
    # cpimport writes must stay theirs; its logs and job files in this container
    owner=$(stat -c '%u:%g' /var/lib/columnstore 2>/dev/null)
    owner="${owner:-$(db_owner mysql:mysql)}"
    mkdir -p /var/log/mariadb/columnstore/cpimport && chown -R "$owner" /var/log/mariadb/columnstore
    (cd /tmp && setpriv --reuid "${owner%%:*}" --regid "${owner##*:}" --clear-groups "$CPIMPORT" "${args[@]}" "$db" "$table") <&4 >>"$out" 2>&1
    CPIMPORT_RC=$?
    exec 4<&- 4>&-
    # cpimport's front end may exit 0 when its loader failed ("Error in loading job data", "Return
    # status of cpimport is -1"): an error then
    if [[ "$CPIMPORT_RC" == 0 ]] && grep -qE 'Error in loading|Return status of cpimport is -|Rolling back' "$out"; then
        CPIMPORT_RC=1
    fi
    # cpimport's summary: "... N rows processed and M rows inserted." (or "Rows inserted: M"), the
    # rejected rows likewise
    rows=$(grep -oiE '[0-9]+ rows? inserted|rows? inserted[^0-9]*[0-9]+' "$out" | grep -oE '[0-9]+' | tail -1)
    errors=$(grep -oiE '[0-9]+ rows? (rejected|with errors?)|rows? (rejected|with errors?)[^0-9]*[0-9]+' "$out" | grep -oE '[0-9]+' | tail -1)
    cpimport_result "${rows:-0}" "${errors:-0}" "$CPIMPORT_RC" false "$(tail -c 900 "$out")"
}

# run_aria_pack: packed Aria (CDC_S3_STREAM.md, "Packed Aria, per partition"). Every pending
# request of replication_manager_schema.cdc_pack_requests (a table a CDC rebuild built, read by no
# one yet) is packed on its closed files: FLUSH TABLES (no lock held: a FLUSH ... WITH READ LOCK held
# during the pack leaves a stale page cache, errors 176/1034), aria_pack then aria_chk -rq on
# $DATADIR/<schema>/<table>, the files given back to the datadir's owner, FLUSH TABLES again (the
# server reads the packed files), and the request marked done or failed with the commands'
# output. The job fails when one request failed (ariapack.rc).
run_aria_pack() {
    local job="$1" pack chk owner id s t par n=0
    pack=$(command -v aria_pack || echo "$CLIENT_BASEDIR/aria_pack")
    chk=$(command -v aria_chk || echo "$CLIENT_BASEDIR/aria_chk")
    owner=$(db_owner mysql:mysql)
    # the requests packed at once (each aria_pack one core on its own table's files): one per core
    # of the jobs container, or ARIA_PACK_PARALLEL; 28 partitions one after the other took ~16 min
    # on a 16-core test host (07/12)
    par="${ARIA_PACK_PARALLEL:-$(nproc 2>/dev/null || echo 1)}"
    [[ "$par" =~ ^[0-9]+$ && "$par" -ge 1 ]] || par=1
    rm -f "$LOG_DIR/$job".req.*
    : >"$LOG_DIR/$job.process.out"
    while read -r id s t; do
        [[ -z "$id" ]] && continue
        aria_pack_one "$job" "$pack" "$chk" "$owner" "$id" "$s" "$t" &
        n=$((n + 1))
        while [[ $(jobs -rp | wc -l) -ge $par ]]; do wait -n; done
    done < <(echo "SELECT id, table_schema, table_name FROM replication_manager_schema.cdc_pack_requests WHERE state='pending' ORDER BY id" | $BINARY_CLIENT -N 2>>"$LOG_DIR/$job.process.out")
    wait
    local rc=0 f
    for f in "$LOG_DIR/$job".req.*.out; do
        [[ -e "$f" ]] || continue
        cat "$f" >>"$LOG_DIR/$job.process.out"
    done
    ls "$LOG_DIR/$job".req.*.failed >/dev/null 2>&1 && rc=1
    rm -f "$LOG_DIR/$job".req.*
    echo "$rc" >"$LOG_DIR/$job.rc"
    {
        echo "aria_pack of the $n pending CDC pack requests ($par at once) ended with $rc"
        tail -n 20 "$LOG_DIR/$job.process.out"
    } >"$LOG_DIR/$job.out"
}

# aria_pack_one: one request of run_aria_pack, on its own table's files: its output in
# $LOG_DIR/<job>.req.<id>.out, a <job>.req.<id>.failed mark when it failed.
aria_pack_one() {
    local job="$1" pack="$2" chk="$3" owner="$4" id="$5" s="$6" t="$7" f out r st=done
    if [[ ! "$s" =~ ^[A-Za-z0-9_]+$ || ! "$t" =~ ^[A-Za-z0-9_]+$ ]]; then
        out="refused: $s.$t is not a name of letters, digits and _"
        r=1
    else
        f="$DATADIR/$s/$t"
        $BINARY_CLIENT -e "set sql_log_bin=0; FLUSH TABLES \`$s\`.\`$t\`" </dev/null >/dev/null 2>&1
        out=$( { echo "$ $pack $f"; "$pack" "$f" </dev/null; r1=$?; [ $r1 -eq 0 ] && { echo "$ $chk -rq $f"; "$chk" -rq "$f" </dev/null; }; } 2>&1 )
        r=$?
        [[ $r -eq 0 ]] && grep -q "^\$ $chk" <<<"$out" || r=1
        # a table of a few rows is left as it is (aria_pack: "is too small to compress"):
        # readable, nothing to gain; the request is done, its result says so
        [[ $r -ne 0 ]] && grep -q "is too small to compress" <<<"$out" && r=0
        chown "$owner" "$f".MA? 2>/dev/null
        $BINARY_CLIENT -e "set sql_log_bin=0; FLUSH TABLES \`$s\`.\`$t\`" </dev/null >/dev/null 2>&1
    fi
    echo "$out" >"$LOG_DIR/$job.req.$id.out"
    [[ $r -ne 0 ]] && { st=failed; : >"$LOG_DIR/$job.req.$id.failed"; }
    out=$(tail -c 4000 <<<"$out" | sed "s/'/''/g; s/\\\\/\\\\\\\\/g")
    $BINARY_CLIENT -e "set sql_log_bin=0; UPDATE replication_manager_schema.cdc_pack_requests SET state='$st', result='$out', ended_at=NOW() WHERE id=$id AND state='pending'" </dev/null
}

# aria_pack_succeeded: every request of the last ariapack run was packed
aria_pack_succeeded() {
    [[ "$(cat "$LOG_DIR/ariapack.rc" 2>/dev/null)" == "0" ]]
}

# mariadb_upgrade_succeeded: the upgrade tool ended with 0
mariadb_upgrade_succeeded() {
    [[ "$(cat "$LOG_DIR/mariadbupgrade.rc" 2>/dev/null)" == "0" ]]
}

doneJob() {
    jobstate=3
    done=1
    case "$job" in
    mariabackup | xtrabackup )
        # mariabackup: "YYYY-MM-DD HH:MM:SS completed OK!"
        # xtrabackup 8.x: "<iso timestamp> 0 [Note] [MY-011825] [Xtrabackup] completed OK!"
        matches=$(grep -E '([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}|\[Xtrabackup\]) completed OK!' $LOG_DIR/backup.out)
        if [ ! -n "$matches" ]; then
            jobstate=5
            done=0
            echo "No successful record (complete OK!) found in $LOG_DIR/backup.out." >>$LOG_DIR/$job.out
        fi
        ;;
    mysqldump)
        # the dump client and the stream to the receiver must both succeed
        if [[ "${DUMP_RC[0]}" != "0" || "${DUMP_RC[1]:-1}" != "0" ]]; then
            jobstate=5
            done=0
            echo "Dump failed (dump client exit ${DUMP_RC[0]}, stream exit ${DUMP_RC[1]:-none}): $(tail -n 5 $LOG_DIR/backup.out 2>/dev/null)" >>$LOG_DIR/$job.out
        fi
        ;;
    esac

    if [[ "$job" == reseed* || "$job" == flashback* ]]; then
        if [ "$PR_STATUS" -ne 0 ]; then
            jobstate=5
            done=0
        fi
    fi

    if [[ "$job" == "mariadbupgrade" ]] && ! mariadb_upgrade_succeeded; then
        jobstate=5
        done=0
    fi

    if [[ "$job" == "ariapack" ]] && ! aria_pack_succeeded; then
        jobstate=5
        done=0
    fi

    if [ $jobstate -eq 3 ]; then
        send_lines_to_api "Job $job ended with state: Finished" "$job" "$LVL_INFO"
    else
        send_lines_to_api "Job $job ended with state: Error" "$job" "$LVL_ERROR"
    fi
    # Not backgrounded (no trailing &): this is the final completion write
    # for the job row. Backgrounding it let the script move on to the next
    # loop iteration (or exit) before the write landed — if the process
    # group got reaped at that point (cron/systemd/container exit), the row
    # was left at state=1/done=0 forever, indistinguishable from a job still
    # actually running. Nothing after this call does other useful work
    # concurrently, so there's no benefit to backgrounding it.
    $BINARY_CLIENT -e "set sql_log_bin=0;UPDATE replication_manager_schema.jobs set end=NOW(), state=$jobstate, result=LOAD_FILE('$LOG_DIR/$job.out'), done=$done  WHERE id='$ID';"
}

# stream_dump runs the dump client into the stream to replication-manager and sets
# DUMP_RC=(<client exit> <stream exit>). The stream is two-way: the CLI also reads the
# connection, so it ends (exit 3) when replication-manager closes it (backup cancelled or failed)
# even while the client sends nothing (blocked on a lock). The client closes its output
# only when it exits, after its last statements (START SLAVE of --dump-slave): one still
# running once the stream ended was cut off, and is stopped after a grace period, which
# ends its session and the DDL lock of lock_ddl_start with it.
stream_dump() {
    local fifo="$TMP_DIR/mysqldump.stream"
    rm -f "$fifo"
    if ! mkfifo "$fifo"; then
        DUMP_RC=(1 1)
        return
    fi
    stream_cli --to "$ADDRESS" <"$fifo" &>"$LOG_DIR/$job.out" &
    local stream_pid=$!
    $BINARY_DUMP "${DUMP_ARGS[@]}" --protocol=TCP --user="$USER" --host="$MYSQL_SERVER" --password="$PASSWORD" --port="$MYSQL_PORT" 2>"$LOG_DIR/backup.out" >"$fifo" &
    local dump_pid=$!
    wait "$stream_pid"
    local stream_rc=$?
    local i
    for i in $(seq 1 20); do
        dump_client_running "$dump_pid" || break
        sleep 0.5
    done
    if dump_client_running "$dump_pid"; then
        send_lines_to_api "The stream to replication-manager ended before the dump client: stopping it" "$job" "$LVL_WARN"
        kill "$dump_pid" 2>/dev/null
    fi
    wait "$dump_pid"
    local dump_rc=$?
    rm -f "$fifo"
    DUMP_RC=("$dump_rc" "$stream_rc")
}

# dump_client_running tells whether process $1 still runs (an exited one not yet waited
# for is a zombie, which kill -0 still finds).
dump_client_running() {
    local state
    state=$(awk '{ print $3 }' "/proc/$1/stat" 2>/dev/null)
    [[ -n "$state" && "$state" != "Z" ]]
}

# lock_ddl_start blocks DDL on this server for a dump (BACKUP STAGE BLOCK_DDL, MariaDB
# 10.4 and later), as replication-manager does around its own: in a client session of its
# own, held until lock_ddl_end. The server releases it when that session ends, whatever
# ends this script. As replication-manager's own: the wait is the server's (its
# lock_wait_timeout), and a lock that fails leaves a warning and the dump goes on.
lock_ddl_start() {
    LOCK_DDL_HELD=false
    # -n (unbuffered): the confirmation must reach this script as soon as the lock is
    # held, a client writing to a pipe otherwise keeps it until it exits
    # exec: the coprocess is the client itself, so killing it ends the session
    coproc LOCK_DDL_SESSION { exec $BINARY_CLIENT -N -n 2>>"$LOG_DIR/lock_ddl.out"; }
    echo "BACKUP STAGE START; BACKUP STAGE BLOCK_DDL; SELECT 'ddl-blocked';" >&"${LOCK_DDL_SESSION[1]}"
    local reply=""
    read -r -u "${LOCK_DDL_SESSION[0]}" reply
    if [[ "$reply" == "ddl-blocked" ]]; then
        LOCK_DDL_HELD=true
        send_lines_to_api "Blocking DDL via BACKUP STAGE" "$job" "$LVL_INFO"
        return
    fi
    # no confirmation (the statements failed): the session ends
    [[ -n "${LOCK_DDL_SESSION_PID:-}" ]] && kill "$LOCK_DDL_SESSION_PID" 2>/dev/null
    send_lines_to_api "Could not block DDL via BACKUP STAGE, the dump goes on without: $(tail -n 2 "$LOG_DIR/lock_ddl.out" 2>/dev/null)" "$job" "$LVL_WARN"
}

# lock_ddl_end ends the BACKUP STAGE of lock_ddl_start and its session. SIGPIPE is ignored
# for that one write (a subshell can not write to a coprocess): a session that died
# meanwhile fails the write, not this script.
lock_ddl_end() {
    local in="${LOCK_DDL_SESSION[1]:-}" pid="${LOCK_DDL_SESSION_PID:-}"
    if [[ -n "$in" ]]; then
        if $LOCK_DDL_HELD; then
            trap '' PIPE
            echo "BACKUP STAGE END;" >&"$in" 2>/dev/null
            trap - PIPE
        fi
        eval "exec ${in}>&-"
    fi
    [[ -n "$pid" ]] && wait "$pid" 2>/dev/null
    LOCK_DDL_HELD=false
    rm -f "$LOG_DIR/lock_ddl.out"
}

# receiveBackup unpacks the backup stream repman sends into $BACKUPDIR, on the
# datadir volume, with the given unpack tool (mbstream or xbstream). The
# unpacked size is not known in advance (repman only knows the compressed
# file), and a reseed must never fill the disk the running server writes to:
# RECEIVE_MIN_FREE_PCT percent of the volume stays free. The stream is capped
# at the free space above that reserve, minus an allowance for what the job
# writes after the stream (the prepare/export files and the temporary
# definition server's redo and Aria logs), measured when it starts (head -c,
# so no transfer speed can overshoot it). The allowance is twice the redo log
# size of this server (the backup's own configuration, unknown before it
# arrives, is normally the same), at least RECEIVE_RESERVE_MIB. When that size
# cannot be read the transfer is not started. Free space is
# also checked while it arrives (other writers use the volume too) and again
# after the prepare and after the definitions were read (pr_disk_ok). The floor is therefore a
# checked bound at those points, not a reservation: a volume written by
# another process can still cross it between two checks. When a check stops
# the job, the partial backup is removed and PR_STATUS=1; returns 1. A broken
# stream is otherwise caught later by the prepare check.
readonly RECEIVE_MIN_FREE_PCT=10
readonly RECEIVE_RESERVE_MIB=512

# receiveReserveBytes prints the allowance kept free on top of the floor:
# twice the redo log size of the local server (innodb_redo_log_capacity, else
# innodb_log_file_size), at least RECEIVE_RESERVE_MIB.
# Each query has a wall-clock limit (GNU timeout, when the image has it). It
# prints nothing and returns 1 when neither value can be read.
receiveReserveBytes() {
    local min=$((RECEIVE_RESERVE_MIB * 1048576)) redo t=()
    command -v timeout >/dev/null 2>&1 && t=(timeout 15)
    redo=$("${t[@]}" $BINARY_CLIENT --connect-timeout=10 -N -e "SELECT @@innodb_redo_log_capacity" 2>/dev/null) ||
        redo=$("${t[@]}" $BINARY_CLIENT --connect-timeout=10 -N -e "SELECT @@innodb_log_file_size" 2>/dev/null)
    [[ "$redo" =~ ^[0-9]+$ ]] || return 1
    echo $((redo * 2 > min ? redo * 2 : min))
}

receiveBackup() {
    local unpack="$1" sub total avail floor reserve budget count="$LOG_DIR/$job.received" got i
    if ! pr_paths_ok; then
        receiveBackupAbort "Backup transfer not started: the data directory is not set. No database or table was changed."
        return 1
    fi
    read -r total avail < <(df -P -B1 "$DATADIR" 2>/dev/null | awk 'NR==2{print $2, $4}')
    floor=$((${total:-0} * RECEIVE_MIN_FREE_PCT / 100))
    # Without the redo log size the allowance cannot be sized: stop before a
    # backup of unknown cost is received (the restore needs this server anyway).
    if ! reserve=$(receiveReserveBytes); then
        receiveBackupAbort "Backup transfer not started: the redo log size of this server could not be read, so the free space needed after the transfer cannot be sized. No database or table was changed."
        return 1
    fi
    budget=$((${avail:-0} - floor - reserve))
    if [[ -z "$avail" || $budget -le 0 ]]; then
        receiveBackupStop "$avail" "$total"
        return 1
    fi
    rm -f "$count" "$LOG_DIR/stream.rc" "$LOG_DIR/stream.err" "$LOG_DIR/stream.pid"
    # the listener's exit code in stream.rc (3: every stream refused), its pid in stream.pid
    ({ stream_cli --listen "$JOBS_LISTEN" --accept-timeout 600 2>"$LOG_DIR/stream.err" & echo $! >"$LOG_DIR/stream.pid"; wait $!; echo $? >"$LOG_DIR/stream.rc"; } |
        head -c "$budget" | tee >(wc -c >"$count") | $unpack -x -C "$BACKUPDIR") &
    sub=$!
    # report the job waiting (replication-manager then sends) only once the listener is bound:
    # a sender dialing earlier is refused and the reseed never comes
    for i in $(seq 1 150); do
        grep -q "listening on" "$LOG_DIR/stream.err" 2>/dev/null && break
        kill -0 "$sub" 2>/dev/null || break
        sleep 0.1
    done
    if ! grep -q "listening on" "$LOG_DIR/stream.err" 2>/dev/null; then
        kill $(cat "$LOG_DIR/stream.pid" 2>/dev/null) "$sub" 2>/dev/null
        wait "$sub" 2>/dev/null
        receiveBackupAbort "Backup transfer not started: the listener on $JOBS_LISTEN did not open: $(tail -n 1 "$LOG_DIR/stream.err" 2>/dev/null). No database or table was changed."
        return 1
    fi
    pauseJob "$job"
    while kill -0 "$sub" 2>/dev/null; do
        read -r total avail < <(df -P -B1 "$DATADIR" 2>/dev/null | awk 'NR==2{print $2, $4}')
        if [[ -n "$avail" && "$avail" -lt "$floor" ]]; then
            # the listener, head, tee and the unpack tool are children of the
            # subshell (read from /proc: ps is not in every image).
            kill $(cat "$LOG_DIR/stream.pid" 2>/dev/null) $(grep -l "^PPid:[[:space:]]*$sub\$" /proc/[0-9]*/status 2>/dev/null | cut -d/ -f3) "$sub" 2>/dev/null
            wait "$sub" 2>/dev/null
            listenerCleaner
            receiveBackupStop "$avail" "$total"
            return 1
        fi
        sleep 1
    done
    wait "$sub" 2>/dev/null
    for i in $(seq 1 50); do
        [[ -s "$count" ]] && break
        sleep 0.1
    done
    got=$(cat "$count" 2>/dev/null)
    rm -f "$count"
    if [[ "$(cat "$LOG_DIR/stream.rc" 2>/dev/null)" == "3" ]]; then
        receiveBackupAbort "Backup transfer refused: $(tail -n 1 "$LOG_DIR/stream.err" 2>/dev/null). Nothing was received; no database or table was changed."
        return 1
    fi
    if [[ "$(cat "$LOG_DIR/stream.rc" 2>/dev/null)" != "0" && "${got:-0}" -eq 0 ]]; then
        # nothing came (the sender never connected within the accept timeout, or failed)
        receiveBackupAbort "Backup transfer failed: $(tail -n 1 "$LOG_DIR/stream.err" 2>/dev/null). Nothing was received; no database or table was changed."
        return 1
    fi
    if [[ "${got:-0}" -ge "$budget" ]]; then
        # The numbers of the last poll can be old: report the current ones.
        read -r total avail < <(df -P -B1 "$DATADIR" 2>/dev/null | awk 'NR==2{print $2, $4}')
        receiveBackupStop "${avail:-0}" "${total:-0}"
        return 1
    fi
    return 0
}

receiveBackupStop() {
    local avail="${1:-0}" total="${2:-0}"
    receiveBackupAbort "Backup transfer stopped: it would leave less than ${RECEIVE_MIN_FREE_PCT}% free on the datadir volume ($((avail / 1048576)) MiB free of $((total / 1048576)) MiB when stopped). The partial backup was removed; no database or table was changed. Free space, or restore on a larger volume."
}

# receiveBackupAbort removes the partial backup, reports $1 as the job's error
# and sets PR_STATUS=1.
receiveBackupAbort() {
    local msg="$1"
    pr_rm_backupdir
    echo "$msg" >>"$LOG_DIR/$job.out"
    case "$job" in
    reseed*) echo "$msg" >>"$LOG_DIR/reseed.out" ;;
    flashback*) echo "$msg" >>"$LOG_DIR/flash.out" ;;
    esac
    send_lines_to_api "$msg" "$job" "$LVL_ERROR"
    PR_STATUS=1
}

# proc_start_ticks prints the start time of process $1 (field 22 of
# /proc/$1/stat, in clock ticks since boot): with the PID it identifies a
# process, since a PID can be reused. Returns 1 when the process is gone.
proc_start_ticks() {
    local s
    s=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
    s=${s##*) }
    set -- $s
    printf '%s' "${20}"
}

# recoverDeadJobs ends every job whose dbjobs run died without ending it
# (SIGKILL, OOM kill, a timeout): its .run lockdir is left behind holding the
# PID of a process that no longer runs dbjobs. repman would otherwise keep
# the job open forever and refuse every new run of it ("Concurrent reseed
# blocked"). The job is reported as failed through the usual channel, so
# repman clears its state exactly as for any job ending in error. Its log
# lock file goes too: the dead run's log follower never removed it, and it
# would stop the next run of the job from streaming its log. A reseed or
# flashback killed while reading the backup's definitions also leaves its
# temporary server running; it is stopped here. The lockdir stays until the
# report was accepted (repman or the jobs table can be down at that moment),
# so the next run retries. A lockdir without a PID (written by an older
# dbjobs) is left alone.
recoverDeadJobs() {
    local d job pid cmd msg reported started
    for d in "$LOG_DIR"/*.run; do
        [[ -d "$d" && -f "$d/pid" ]] || continue
        job=$(basename "$d" .run)
        [[ " ${JOBS[*]} " == *" $job "* ]] || continue
        pid=$(cat "$d/pid" 2>/dev/null)
        [[ "$pid" =~ ^[0-9]+$ ]] || continue
        cmd=$(tr '\0' ' ' 2>/dev/null <"/proc/$pid/cmdline")
        # Still running (a concurrent dbjobs run owns it). A reused PID that now
        # belongs to another dbjobs run is told apart by the start time the job
        # recorded next to its PID.
        if [[ "$pid" != "$$" && "$cmd" == *dbjobs* ]]; then
            started=$(cat "$d/start" 2>/dev/null)
            if [[ -z "$started" || "$started" == "$(proc_start_ticks "$pid")" ]]; then
                continue
            fi
        fi
        msg="Job $job was interrupted: its dbjobs run (pid $pid) ended without finishing it."
        # A report that fails again at every launch must not grow the log.
        grep -qxF -- "$msg" "$LOG_DIR/$job.out" 2>/dev/null || echo "$msg" >>"$LOG_DIR/$job.out"
        send_lines_to_api "$msg" "$job" "$LVL_ERROR"
        case "$job" in
        reseed* | flashback*)
            PR_LOG="$LOG_DIR/$job.out"
            pr_stop_stale_definition_server
            # Its folders hold a copy of the backup's system files and redo log:
            # taken back at once, not at the next restore.
            pr_paths_ok && rm -rf -- "$DATADIR/.system/mrm_defs_ro" "$DATADIR/.system/mrm_defs_run"
            PR_LOG=""
            ;;
        esac
        if [[ "$JOBS_MODE" == "api" ]]; then
            reported=0
            report_job_state "$job" "error" && reported=1
        else
            reported=0
            $BINARY_CLIENT -e "set sql_log_bin=0;UPDATE replication_manager_schema.jobs SET end=NOW(), state=5, done=0, result='$msg' WHERE task='$job' AND done=0 AND state IN (1,2);" && reported=1
        fi
        # The marker is the only durable record that this job still has to be
        # reported: kept while repman or the jobs table is unreachable, so
        # the next launch retries.
        [[ $reported -eq 1 ]] || continue
        rm -f "$d/pid" "$d/start"
        rmdir "$d" 2>/dev/null
        rm -f "$LOCK_DIR/${job}_lockfile"
    done
}

pauseJob() {
    if [[ "$JOBS_MODE" == "api" ]]; then
        report_job_state "$job" "waiting"
    else
        $BINARY_CLIENT -e "set sql_log_bin=0;UPDATE replication_manager_schema.jobs set state=2, result='waiting' WHERE id='$ID';" &
    fi
}

pr_log() {
    local l="$1"
    local t
    t=$(date '+%Y-%m-%d %H:%M:%S')
    [[ -z "$PR_LOG" ]] && PR_LOG="$LOG_DIR/$job.out"
    echo "[$t] $l" >>"$PR_LOG"
}

pr_cmd() {
    local d="$1"
    shift
    pr_log "CMD: $d"
    "$@" >>"$PR_LOG" 2>&1
    local r=$?
    if [[ $r -ne 0 ]]; then
        pr_log "ERROR: $d (exit $r)"
        PR_STATUS=1
    fi
}

pr_pipe() {
    local d="$1"
    local p="$2"
    pr_log "CMD: $d"
    bash -o pipefail -c "$p" >>"$PR_LOG" 2>&1
    local r=$?
    if [[ $r -ne 0 ]]; then
        pr_log "ERROR: $d (exit $r)"
        PR_STATUS=1
    fi
}

# pr_try runs a restore step whose failure the caller handles itself (a
# skip-and-report via pr_skip) instead of counting it against PR_STATUS the
# way pr_cmd does.
pr_try() {
    local d="$1"
    shift
    pr_log "CMD: $d"
    "$@" >>"$PR_LOG" 2>&1
    local r=$?
    if [[ $r -ne 0 ]]; then
        pr_log "FAILED: $d (exit $r)"
    fi
    return $r
}

# pr_skip records a table the partial restore could not bring back. Its
# backup files stay in $BACKUPDIR and nothing of it is left in $DATADIR.
pr_skip() {
    pr_log "SKIPPED $1: $2"
    PR_SKIPPED+=("$1")
    PR_STATUS=1
}

# Every restore statement runs outside the binlog and without foreign key
# checks: tables come back one by one, so a child table is created, discarded
# or imported while the parent it references may not be back yet.
readonly PR_SQL_INIT="set sql_log_bin=0;set foreign_key_checks=0;"
# replication_manager_schema is restored like any database but its jobs table:
# that table is this server's own job queue (written with sql_log_bin=0, never
# replicated) and the running restore reports into it. The other tables are
# replicated data a replica must hold: the traffic marker pseudo_gtid_hist is
# created once on the master and then only updated, so a reseed without it
# stops the replica at the next marker; sysbench and the bench write there too.
readonly PR_REPMAN_SCHEMA="replication_manager_schema"
readonly PR_REPMAN_KEEP_TABLE="jobs"

# pr_list_databases prints the databases of the prepared backup to restore,
# as listed by the backup's own server (pr_export_definitions), never from
# the backup's directory layout: MySQL 8 keeps internal folders there
# (#innodb_redo, #innodb_temp) that must never be taken for a database.
# Prints nothing until the list has been exported.
pr_list_databases() {
    [[ -f "$PR_DEFS/.databases" ]] && cat "$PR_DEFS/.databases"
}

# pr_export_definitions reads the exact definition of every table and view of
# the prepared backup from the backup itself: a temporary read-only server is
# started on it (socket only, no grants, no binlog, innodb_read_only) and each
# SHOW CREATE is saved under $PR_DEFS/<db>/, with a per-database list of
# "name<TAB>type<TAB>engine". This is the backup-time definition -- foreign
# keys, partitioning, generated columns and views included -- so it cannot
# drift from the tablespaces being imported, whatever changed on the master
# since. The server runs on its own directory (a copy of the small mysql/
# schema, links to everything else) so the prepared backup is not modified.
# pr_stop_stale_definition_server stops a temporary definition server left
# running by an earlier restore that died (killed job, timeout): nothing else
# would ever stop it. It is recognised by its --datadir, which only that
# server uses, so the live server is never touched.
pr_stop_stale_definition_server() {
    local ro="$DATADIR/.system/mrm_defs_ro" p pids=() i
    for p in /proc/[0-9]*; do
        tr '\0' '\n' <"$p/cmdline" 2>/dev/null | grep -qxF -- "--datadir=$ro" && pids+=("${p#/proc/}")
    done
    [[ ${#pids[@]} -eq 0 ]] && return 0
    pr_log "Stopping ${#pids[@]} temporary server(s) left by an earlier restore: ${pids[*]}"
    kill -TERM "${pids[@]}" 2>/dev/null
    for i in $(seq 1 60); do
        kill -0 "${pids[@]}" 2>/dev/null || return 0
        sleep 0.5
    done
    kill -9 "${pids[@]}" 2>/dev/null
    return 0
}

# pr_filter_backup_cnf prints the server configuration of a backup
# (backup-my.cnf, $1) reduced to [section] and option lines, options prefixed
# loose-. Anything else (!include, !includedir, other directives) is dropped.
pr_filter_backup_cnf() {
    sed -nE -e '/^\[[A-Za-z0-9_.-]+\][[:space:]]*$/p' \
        -e 's/^([A-Za-z_][A-Za-z0-9_-]*)/loose-\1/p' "$1"
}

# pr_cnf_value prints the last value of option $2 (dash or underscore spelling) in the option
# file $1, without surrounding blanks, quotes or a trailing slash (a lone / is kept).
pr_cnf_value() {
    local v
    v=$(sed -nE "s/^[[:space:]]*${2//_/[-_]}[[:space:]]*=[[:space:]]*(.*[^[:space:]])?[[:space:]]*\$/\1/p" "$1" | tail -n 1)
    if [[ ${#v} -ge 2 && ( "$v" == \"*\" || "$v" == "'"*"'" ) ]]; then v=${v:1:${#v}-2}; fi
    [[ "$v" != "/" ]] && v=${v%/}
    printf '%s' "$v"
}

# pr_file_problem prints why $1 is not a usable file of a backup, and returns 1; returns 0 for a
# regular, non-empty file that is not a symbolic link.
pr_file_problem() {
    if [[ -L "$1" ]]; then echo "is a symbolic link"; return 1; fi
    if [[ ! -e "$1" ]]; then echo "is missing"; return 1; fi
    if [[ ! -f "$1" ]]; then echo "is not a regular file"; return 1; fi
    if [[ ! -s "$1" ]]; then echo "is empty"; return 1; fi
    return 0
}

# pr_resolve_undo_dir prints the directory of the staged backup that holds every file named after
# its first argument (the value of innodb_undo_directory in backup-my.cnf, an untrusted hint),
# and returns 1 when none does. Candidates: the hint when it is a path already under $BACKUPDIR or
# a relative path without a ".." component (as a path under $BACKUPDIR), then $BACKUPDIR itself. A
# candidate must be a directory that is not a symbolic link and really is inside the backup, and
# its files regular, non-empty, not symbolic links. An absolute hint outside the backup, the
# setting of the server the backup came from, is never a candidate: it is the live server's
# directory, or nothing, on the restore host.
pr_resolve_undo_dir() {
    local cur="$1" cand real root f ok cands=()
    shift
    root=$(cd -P -- "$BACKUPDIR" 2>/dev/null && pwd -P) || return 1
    case "$cur" in
    "" | .) ;;
    *)
        if [[ "$cur" == "$BACKUPDIR" || "$cur" == "$BACKUPDIR"/* ]]; then
            cands+=("$cur")
        elif [[ "$cur" != /* && "/$cur/" != */../* ]]; then
            cands+=("$BACKUPDIR/$cur")
        fi
        ;;
    esac
    cands+=("$BACKUPDIR")
    for cand in "${cands[@]}"; do
        [[ -d "$cand" && ! -L "$cand" ]] || continue
        real=$(cd -P -- "$cand" 2>/dev/null && pwd -P) || continue
        [[ "$real" == "$root" || "$real" == "$root"/* ]] || continue
        ok=1
        for f in "$@"; do
            pr_file_problem "$cand/$f" >/dev/null || { ok=0; break; }
        done
        [[ $ok -eq 1 ]] && { printf '%s' "$cand"; return 0; }
    done
    return 1
}

# pr_stage_fail logs why a backup was not prepared ($1), to the log of the job and to the API.
pr_stage_fail() {
    pr_log "ERROR: $1; the backup was not prepared and nothing was changed."
    send_lines_to_api "Backup not prepared: $1." "$job" "$LVL_ERROR"
    return 1
}

# pr_stage_undo_dir points the undo tablespace directory of the backup configuration of an
# extracted mariadb-backup (backup-my.cnf in $BACKUPDIR) at the undo tablespaces the backup itself
# holds, before its "--prepare --export". backup-my.cnf records innodb_undo_directory as the SOURCE
# server had it (/var/lib/mysql/.system/innodb/undo, or a relative undosub), while mariadb-backup
# copies the undo tablespaces (undo001, ...) flat into the root of the backup (checked on MariaDB
# 10.6, 10.11, 11.4 and 11.8, which also copy ib_logfile0 and ibdata1 to the root and record neither
# innodb_log_group_home_dir nor innodb_data_home_dir: nothing else needs relocating). On the restore
# host that path is the target's own LIVE undo directory, or nothing: the prepare's bootstrap then
# fails with "Failed to open the undo tablespace undo002" (InnoDB is not registered, no .cfg is
# written) or, when the files there can be opened, "completes" after rewriting them. A relative value
# other than ./ names a directory the backup does not have. The temporary definition server
# (pr_export_definitions) reads the same file.
# Only the staged backup-my.cnf is changed, never the server's configuration nor the received
# archive, and the value found there is never used as a location: the directory set is one of the
# backup (pr_resolve_undo_dir) where the undo tablespaces the configuration expects are all found,
# as regular non-empty files. An unset value, "." or "./" already means the backup directory: the
# file is left untouched once its undo tablespaces are confirmed. A configuration with no undo
# tablespace (innodb_undo_tablespaces=0, the default of 10.6 and 10.11) needs no file. When one is
# missing, empty or a symbolic link, when backup-my.cnf is missing, or when innodb_undo_tablespaces is not a
# number from 0 to 127, nothing is prepared and the reason is logged. The job then ends with an error
# status without running the restore (the callers), whatever the log says.
# $1: the log the reason goes to. Returns 1 when the backup must not be prepared.
pr_stage_undo_dir() {
    local PR_LOG="$1" cnf="$BACKUPDIR/backup-my.cnf" cur n shown max=0 dir f i reason e tmp
    local -a req=()
    # MariaDB clamps innodb_undo_tablespaces to 127 (checked on 10.6 and 11.8).
    local -r max_undo=127
    pr_paths_ok || { pr_stage_fail "the data directory is not set"; return 1; }
    if [[ -L "$cnf" ]]; then
        pr_stage_fail "$cnf is a symbolic link"
        return 1
    fi
    # Every backup has one: without it the layout of the backup is unknown.
    [[ -f "$cnf" ]] || { pr_stage_fail "$cnf is missing"; return 1; }
    cur=$(pr_cnf_value "$cnf" innodb_undo_directory)
    if grep -qE '^[[:space:]]*innodb[-_]undo[-_]tablespaces[[:space:]]*=' "$cnf"; then
        n=$(pr_cnf_value "$cnf" innodb_undo_tablespaces)
        if [[ ! "$n" =~ ^[0-9]{1,3}$ ]] || ((10#$n > max_undo)); then
            # The value is the backup's, not trusted: it is shown without "!" (the banner pr_prepare_ok looks for) and cut.
            shown=${n//!/?}
            pr_stage_fail "innodb_undo_tablespaces='${shown:0:40}' in $cnf is not a number from 0 to $max_undo"
            return 1
        fi
        n=$((10#$n))
    else
        # Not recorded: the undo tablespaces found are the ones expected, with no gap in their numbers.
        for f in "$BACKUPDIR"/undo[0-9][0-9][0-9]; do
            [[ -e "$f" || -L "$f" ]] || continue
            i=${f##*/undo}
            ((10#$i > max)) && max=$((10#$i))
        done
        if ((max > max_undo)); then
            pr_stage_fail "an undo tablespace of the backup is numbered above $max_undo"
            return 1
        fi
        n=$max
    fi
    for ((i = 1; i <= n; i++)); do printf -v f 'undo%03d' "$i"; req+=("$f"); done
    # Same for innodb_undo_directory in what is logged (the log is also read for the banner of the prepare).
    shown=${cur//!/?}
    if ! dir=$(pr_resolve_undo_dir "$cur" "${req[@]}"); then
        reason="the backup expects ${req[*]:-no undo tablespace} for innodb_undo_directory='${shown:0:200}' (innodb_undo_tablespaces=$n) but they are not all in the backup"
        for f in "${req[@]}"; do
            if ! e=$(pr_file_problem "$BACKUPDIR/$f"); then reason="$reason ($f $e in $BACKUPDIR)"; break; fi
        done
        pr_stage_fail "$reason"
        return 1
    fi
    case "$cur" in "" | .) return 0 ;; esac
    [[ "$cur" == "$dir" ]] && return 0
    if [[ "$dir" == *$'\n'* || "$dir" == *"#"* || "$dir" == *"\\"* || "$dir" == *\"* || "$dir" == *"'"* ]]; then
        pr_stage_fail "the backup directory $dir has a character that cannot be written to an option file"
        return 1
    fi
    tmp=$(mktemp "$BACKUPDIR/.backup-my.cnf.XXXXXX") || { pr_stage_fail "cannot stage $cnf"; return 1; }
    if cp -p -- "$cnf" "$tmp" &&
        awk -v d="$dir" '
            { k = $0; sub(/[[:space:]]*=.*/, "", k); sub(/^[[:space:]]+/, "", k); gsub(/-/, "_", k) }
            k == "innodb_undo_directory" { print k "=" d; next }
            { print }' "$cnf" >"$tmp" &&
        mv -f -- "$tmp" "$cnf"; then
        pr_log "Backup configuration: innodb_undo_directory '${shown:0:200}' (the source server's setting) set to '$dir', where the backup holds its ${#req[@]} undo tablespace(s)."
        return 0
    fi
    rm -f -- "$tmp"
    pr_stage_fail "cannot rewrite $cnf"
    return 1
}

pr_export_definitions() {
    if ! pr_paths_ok; then
        pr_log "ERROR: the data directory is not set."
        return 1
    fi
    local ro="$DATADIR/.system/mrm_defs_ro" run="$DATADIR/.system/mrm_defs_run" sock="$DATADIR/.system/mrm_defs_run/mariadbd.sock" bin f n db t type engine
    bin=$(db_server_binary)
    if [[ ! -x "$bin" ]]; then
        pr_log "ERROR: no mariadbd/mysqld binary to read the backup definitions."
        return 1
    fi
    # Everything the server writes -- pid file, error log, socket, temporary
    # files, Aria log copies -- lives in its own mysql-owned directory on the
    # datadir volume ($DATADIR/.system itself is root-owned), never in the
    # container's /tmp, which is not a declared volume.
    pr_stop_stale_definition_server
    rm -rf "$ro" "$run" "$PR_DEFS"
    mkdir -p "$ro" "$run/aria" "$run/tmp" "$PR_DEFS"
    # The socket (open without grants in the fallback) is reachable only by
    # the owner of the directory.
    chmod 700 "$run"
    # MySQL 8 (xtrabackup) prepared backups carry no redo log (an empty
    # #innodb_redo/), and a --innodb-read-only server cannot create one. Its
    # small system tablespaces are then copied, and a first "priming" start
    # without the user databases creates the redo log in the temporary
    # directory; the user databases are only linked in for the read-only start.
    local prime=0
    [[ -d "$BACKUPDIR/#innodb_redo" ]] && ! compgen -G "$BACKUPDIR/#innodb_redo/*" >/dev/null && prime=1
    local userdirs=()
    for f in "$BACKUPDIR"/*; do
        n=$(basename "$f")
        case "$n" in
        mysql) cp -a "$f" "$ro/mysql" ;;
        # Copies of the backup's Aria logs, so the copied mysql/ Aria tables
        # match them: with an empty Aria log they count as moved from another
        # server and mysql.proc (read by views calling stored functions, e.g.
        # sys) fails to open.
        aria_log*) cp -a "$f" "$run/aria/$n" ;;
        backup-my.cnf | xtrabackup_* | mariadb_backup_* | binlog.* | ib_buffer_pool | ibtmp1) ;;
        "#innodb_redo" | "#innodb_temp") mkdir -p "$ro/$n" ;;
        *)
            if [[ $prime -eq 1 && -d "$f" ]]; then
                userdirs+=("$n")
            elif [[ $prime -eq 1 ]]; then
                cp -a "$f" "$ro/$n"
            else
                ln -s "$f" "$ro/$n"
            fi
            ;;
        esac
    done
    # The server is started with the backup's own accounts and the event
    # scheduler OFF (no event can run, but event definitions stay readable;
    # --skip-grant-tables disables the scheduler entirely and hides them).
    # backup-my.cnf holds the InnoDB layout of the backup (page size, log and
    # undo settings), plus keys only the backup tool knows (xtrabackup 8 writes
    # server_uuid): every option is made loose- so unknown ones are ignored.
    # Only [section] and option lines are kept: an !include/!includedir (or any
    # other directive) would make the temporary server read configuration from
    # outside the backup.
    pr_filter_backup_cnf "$BACKUPDIR/backup-my.cnf" >"$run/backup.cnf"
    local args=(--defaults-file="$run/backup.cnf" --datadir="$ro" --socket="$sock" --skip-networking
        --event-scheduler=OFF --innodb-read-only=1 --read-only=1 --skip-log-bin
        --loose-skip-slave-start --loose-skip-replica-start --loose-mysqlx=OFF
        --innodb-buffer-pool-size=64M --pid-file="$run/mariadbd.pid" --log-error="$run/mariadbd.err" --tmpdir="$run/tmp"
        --loose-skip-ssl)
    if [[ $isr -eq 1 ]]; then
        chown -R mysql:mysql "$ro" "$run"
        chown -h mysql:mysql "$ro"/*
        args+=(--user=mysql)
    fi
    args+=(--loose-aria-log-dir-path="$run/aria")
    # No TLS on the socket-only server: MariaDB >= 11.4 would otherwise
    # generate a certificate at startup that its own client verifies and can
    # refuse ("certificate is not yet valid" on a small clock step). Clients
    # that do not know the option ignore it (loose-).
    local cli=("${BINARY_CLIENT%% *}" --loose-skip-ssl) up=0 i attempt variant
    # The client of the temporary server, as an array: a password with spaces
    # or shell characters stays one argument.
    PR_RO_CMD=()
    ro_sql() { "${PR_RO_CMD[@]}" "$@"; }
    if [[ $prime -eq 1 ]]; then
        local pargs=("${args[@]}")
        pargs=("${pargs[@]/--innodb-read-only=1/--innodb-read-only=0}")
        pr_log "CMD: Priming start on the backup's system tablespaces (creates the redo log; no user database attached)"
        "$bin" "${pargs[@]}" --loose-innodb-buffer-pool-load-at-startup=OFF --loose-innodb-buffer-pool-dump-at-shutdown=OFF >>"$PR_LOG" 2>&1 &
        local ppid=$!
        for i in $(seq 1 240); do
            [[ -S "$sock" ]] && break
            kill -0 $ppid 2>/dev/null || break
            sleep 0.5
        done
        kill -TERM $ppid 2>/dev/null
        for i in $(seq 1 240); do
            kill -0 $ppid 2>/dev/null || break
            sleep 0.5
        done
        if kill -0 $ppid 2>/dev/null || ! compgen -G "$ro/#innodb_redo/*" >/dev/null; then
            pr_log "ERROR: the priming start did not create a redo log."
            kill -9 $ppid 2>/dev/null
            rm -rf "$ro" "$run"
            return 1
        fi
        for n in "${userdirs[@]}"; do
            ln -s "$BACKUPDIR/$n" "$ro/$n"
        done
        [[ $isr -eq 1 ]] && chown -h mysql:mysql "$ro"/*
    fi
    PR_EVENTS_READABLE=1
    for attempt in accounts skip-grants; do
        if [[ "$attempt" == "skip-grants" ]]; then
            # None of our credentials opens the backup's accounts (e.g. the
            # root password changed since the backup). MariaDB cannot show
            # events in this mode (MySQL 8 can: checked once it is up).
            pr_log "No login into the backup's accounts; restarting it with --skip-grant-tables (MariaDB cannot show events that way)."
            args+=(--skip-grant-tables)
            PR_EVENTS_READABLE=0
        fi
        pr_log "CMD: Start read-only server on the prepared backup to read its definitions ($attempt)"
        "$bin" "${args[@]}" >>"$PR_LOG" 2>&1 &
        up=0
        for i in $(seq 1 240); do
            [[ -S "$sock" ]] && { up=1; break; }
            sleep 0.5
        done
        [[ $up -eq 0 ]] && break
        # The socket can appear before the server accepts logins: retry
        # until a login works or every credential is actually refused.
        local out denied
        for i in $(seq 1 60); do
            denied=0
            for variant in root account; do
                if [[ "$variant" == "root" ]]; then
                    PR_RO_CMD=("${cli[@]}" -uroot -S "$sock")
                else
                    PR_RO_CMD=("${cli[@]}" -u"$USER" -p"$PASSWORD" -S "$sock")
                fi
                if out=$(ro_sql -N -e "SELECT 1" 2>&1); then
                    break 3
                fi
                [[ "$out" == *"ERROR 1045"* || "$out" == *"ERROR 1698"* ]] && denied=$((denied + 1))
            done
            [[ $denied -eq 2 ]] && break
            sleep 0.5
        done
        PR_RO_CMD=()
        [[ "$attempt" == "skip-grants" ]] && break
        kill "$(cat "$run/mariadbd.pid" 2>/dev/null)" 2>/dev/null
        for i in $(seq 1 120); do
            [[ -S "$sock" ]] || break
            sleep 0.5
        done
    done
    [[ ${#PR_RO_CMD[@]} -eq 0 ]] && up=0
    # MySQL 8 keeps events in its data dictionary (no mysql.event table) and
    # shows them in this mode. MariaDB answers information_schema.events
    # with no rows instead of an error, so an empty answer proves nothing:
    # with a mysql.event table present the events stay unreadable.
    if [[ $up -eq 1 && $PR_EVENTS_READABLE -eq 0 ]] &&
        ! ro_sql -N -e "SELECT 1 FROM mysql.event LIMIT 0" >/dev/null 2>&1 &&
        ro_sql -N -e "SELECT COUNT(*) FROM information_schema.events" >/dev/null 2>>"$PR_LOG"; then
        pr_log "Events are readable in --skip-grant-tables mode on this server (data dictionary)."
        PR_EVENTS_READABLE=1
    fi
    local rc=0
    if [[ $up -eq 0 ]]; then
        pr_log "ERROR: the read-only server on the prepared backup did not start."
        rc=1
    else
        # sys is created by the server itself and tied to its version.
        if ! ro_sql -N -B -e "SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('mysql','performance_schema','information_schema','sys') ORDER BY schema_name" >"$PR_DEFS/.databases" 2>>"$PR_LOG"; then
            pr_log "ERROR: cannot list the databases of the backup."
            rm -f "$PR_DEFS/.databases"
            rc=1
        fi
        for db in $(pr_list_databases); do
            mkdir -p "$PR_DEFS/$db"
            local keep=""
            [[ "$db" == "$PR_REPMAN_SCHEMA" ]] && keep=" AND table_name<>'$PR_REPMAN_KEEP_TABLE'"
            if ! ro_sql -N -B -e "SELECT table_name, table_type, IFNULL(engine,'') FROM information_schema.tables WHERE table_schema='$db'$keep ORDER BY table_name" >"$PR_DEFS/$db/.list" 2>>"$PR_LOG"; then
                pr_log "ERROR: cannot list the tables of $db in the backup."
                rc=1
                continue
            fi
            while IFS=$'\t' read -r t type engine; do
                [[ -z "$t" ]] && continue
                # Names are put in SQL below: refuse the unsafe ones first.
                if pr_unsafe_name "$t"; then
                    pr_log "ERROR: $db.$t has a quote, backtick or backslash in its name: it cannot be restored safely."
                    rc=1
                    continue
                fi
                if [[ "$type" == "VIEW" ]]; then
                    ro_sql -N -B -r -e "SHOW CREATE VIEW \`$db\`.\`$t\`" 2>>"$PR_LOG" |
                        sed -e '1s/^[^\t]*\t//' -e '$s/\t[^\t]*\t[^\t]*$//' >"$PR_DEFS/$db/$t.sql"
                else
                    ro_sql -N -B -r -e "SHOW CREATE TABLE \`$db\`.\`$t\`" 2>>"$PR_LOG" |
                        sed -e '1s/^[^\t]*\t//' >"$PR_DEFS/$db/$t.sql"
                fi
                if [[ ! -s "$PR_DEFS/$db/$t.sql" ]]; then
                    pr_log "ERROR: no definition for $db.$t in the backup."
                    rc=1
                fi
            done <"$PR_DEFS/$db/.list"
            # DROP DATABASE also drops the stored routines and events of db,
            # so they are exported too: "type<TAB>name" in .routines, the
            # CREATE statement in .routines.d/<type>.<name>.sql and its
            # sql_mode in .routines.d/<type>.<name>.mode.
            mkdir -p "$PR_DEFS/$db/.routines.d"
            # Triggers are exported as SQL too: MySQL 8 keeps them in its data
            # dictionary (no .TRG files); one method for both keeps it simple.
            local trg_q="SELECT 'TRIGGER', trigger_name FROM information_schema.triggers WHERE trigger_schema='$db'"
            if [[ $PR_EVENTS_READABLE -eq 1 ]]; then
                ro_sql -N -B -e "SELECT routine_type, routine_name FROM information_schema.routines WHERE routine_schema='$db' UNION ALL SELECT 'EVENT', event_name FROM information_schema.events WHERE event_schema='$db' UNION ALL $trg_q" >"$PR_DEFS/$db/.routines" 2>>"$PR_LOG" || rc=1
            else
                ro_sql -N -B -e "SELECT routine_type, routine_name FROM information_schema.routines WHERE routine_schema='$db' UNION ALL $trg_q" >"$PR_DEFS/$db/.routines" 2>>"$PR_LOG" || rc=1
                ro_sql -N -B -e "SELECT name FROM mysql.event WHERE db='$db'" >"$PR_DEFS/$db/.events_unreadable" 2>>"$PR_LOG" || rc=1
            fi
            local rtype rname out cols
            while IFS=$'\t' read -r rtype rname; do
                [[ -z "$rname" ]] && continue
                if pr_unsafe_name "$rname"; then
                    pr_log "ERROR: $rtype $db.$rname has a quote, backtick or backslash in its name: it cannot be restored safely."
                    rc=1
                    continue
                fi
                out="$PR_DEFS/$db/.routines.d/$rtype.$rname"
                # SHOW CREATE {FUNCTION|PROCEDURE|TRIGGER}: name, sql_mode, CREATE,
                # then 3 charset columns (TRIGGER: plus a creation time column).
                # SHOW CREATE EVENT: name, sql_mode, time_zone, CREATE, 3 charset columns.
                cols=2
                [[ "$rtype" == "EVENT" ]] && cols=3
                ro_sql -N -B -r -e "SHOW CREATE $rtype \`$db\`.\`$rname\`" >"$out.raw" 2>>"$PR_LOG"
                head -1 "$out.raw" | cut -f2 >"$out.mode"
                local tail_cols=3
                [[ "$rtype" == "TRIGGER" ]] && tail_cols=4
                sed -e "1s/^\([^\t]*\t\)\{$cols\}//" -e "\$s/\(\t[^\t]*\)\{$tail_cols\}\$//" "$out.raw" >"$out.sql"
                rm -f "$out.raw"
                if [[ ! -s "$out.sql" ]]; then
                    pr_log "ERROR: no definition for $rtype $db.$rname in the backup."
                    rc=1
                fi
            done <"$PR_DEFS/$db/.routines"
        done
        ro_sql -e "SHUTDOWN" >/dev/null 2>&1
    fi
    # Whatever happened above, the server is asked to stop by signal too
    # (a refused SHUTDOWN would otherwise leave it running).
    kill -TERM "$(cat "$run/mariadbd.pid" 2>/dev/null)" 2>/dev/null
    for i in $(seq 1 120); do
        [[ -f "$run/mariadbd.pid" ]] && kill -0 "$(cat "$run/mariadbd.pid" 2>/dev/null)" 2>/dev/null || break
        sleep 0.5
    done
    if [[ -f "$run/mariadbd.pid" ]] && kill -0 "$(cat "$run/mariadbd.pid" 2>/dev/null)" 2>/dev/null; then
        pr_log "ERROR: the read-only server did not stop; killing it."
        kill -9 "$(cat "$run/mariadbd.pid")" 2>/dev/null
        rc=1
    fi
    cat "$run/mariadbd.err" >>"$PR_LOG" 2>/dev/null
    rm -rf "$ro" "$run" "$sock"
    return $rc
}

pr_create_from_definition() {
    local db="$1" t="$2" file="$PR_DEFS/$1/$2.sql"
    pr_log "CMD: Create $db.$t from its backup definition"
    { printf '%sUSE `%s`;\n' "$PR_SQL_INIT" "$db"; cat "$file"; printf ';\n'; } | $BINARY_CLIENT >>"$PR_LOG" 2>&1
    local r=$?
    if [[ $r -ne 0 ]]; then
        pr_log "FAILED: Create $db.$t from its backup definition (exit $r)"
    fi
    return $r
}

# pr_master_host prints the configured master of this server, empty when
# it is not a replica. SHOW REPLICA STATUS (MariaDB >= 10.5, MySQL >= 8.0.22,
# the only form MySQL 8.4 knows) first, SHOW SLAVE STATUS for older servers;
# the column is Master_Host on MariaDB, Source_Host on MySQL.
pr_master_host() {
    local st h
    st=$($BINARY_CLIENT -e "SHOW REPLICA STATUS\G" 2>/dev/null) || st=$($BINARY_CLIENT -e "SHOW SLAVE STATUS\G" 2>>"$PR_LOG")
    h=$(echo "$st" | awk -F': ' '/^ *(Master|Source)_Host:/{print $2; exit}')
    [[ "$h" == "NULL" ]] && h=""
    echo "$h"
}

# pr_restore_routines recreates the stored functions, procedures and events
# of db from their backup definitions, each with its original sql_mode. On a
# replica an event is created DISABLE ON SLAVE, as replication itself does:
# an enabled event would run, and write, on the replica.
pr_restore_routines() {
    local db="$1" rtype rname base mode def disable variants done_ok
    if [[ -s "$PR_DEFS/$db/.events_unreadable" ]]; then
        while read -r rname; do
            [[ -n "$rname" ]] && pr_skip "EVENT $db.$rname" "event definitions cannot be read without the backup's accounts"
        done <"$PR_DEFS/$db/.events_unreadable"
    fi
    [[ -s "$PR_DEFS/$db/.routines" ]] || return 0
    while IFS=$'\t' read -r rtype rname; do
        [[ -z "$rname" ]] && continue
        base="$PR_DEFS/$db/.routines.d/$rtype.$rname"
        mode=$(cat "$base.mode" 2>/dev/null)
        def=$(cat "$base.sql")
        variants=("$def")
        if [[ "$rtype" == "EVENT" && $PR_IS_REPLICA -eq 1 ]]; then
            # The spelling depends on the server: MariaDB and MySQL 8.0 know
            # DISABLE ON SLAVE, newer MySQL DISABLE ON REPLICA. A refused
            # CREATE changes nothing, so each is simply tried in turn.
            variants=()
            for disable in "DISABLE ON SLAVE" "DISABLE ON REPLICA"; do
                variants+=("$(printf '%s' "$def" | sed -E "0,/ (ENABLE|DISABLE ON SLAVE|DISABLE ON REPLICA|DISABLE) (ON COMPLETION|COMMENT|DO)/s// $disable \\2/")")
            done
        fi
        pr_log "CMD: Create $rtype $db.$rname from its backup definition"
        done_ok=0
        for def in "${variants[@]}"; do
            if printf '%s\nDELIMITER ;;\nSET SESSION sql_mode=%s;;\nUSE `%s`;;\n%s;;\n' "$PR_SQL_INIT" "'$mode'" "$db" "$def" | $BINARY_CLIENT >>"$PR_LOG" 2>&1; then
                done_ok=1
                break
            fi
        done
        [[ $done_ok -eq 1 ]] || pr_skip "$rtype $db.$rname" "cannot recreate it from its backup definition"
    done <"$PR_DEFS/$db/.routines"
}

# pr_recreate_database drops and recreates db. An earlier failed restore can
# leave files the server does not know (orphan .ibd/.cfg, stub .frm), which
# make DROP DATABASE fail with errno 39 after it has dropped every table it
# knows. Only once the server lists no table left in db are those files
# moved to a quarantine directory and the drop retried.
pr_recreate_database() {
    local db="$1"
    if [[ "$db" == "$PR_REPMAN_SCHEMA" ]]; then
        pr_empty_repman_schema
        return
    fi
    pr_try "Drop database $db" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP DATABASE IF EXISTS \`$db\`"
    # Files the server does not know (orphans of an earlier failed restore)
    # outlive the drop: MariaDB then fails the DROP (errno 39), MySQL 8 drops
    # the schema but leaves the folder and refuses the CREATE (ERROR 3678).
    # Only once the server lists no table left in db are they moved to a
    # quarantine directory.
    # Quarantine only ever applies to a real database folder of the backup:
    # never to server-internal folders (#innodb_redo holds the live redo
    # log), hidden folders, system schemas or links.
    local may_quarantine=1
    case "$db" in
    "#"* | .* | mysql | sys | performance_schema | information_schema | replication_manager_schema) may_quarantine=0 ;;
    esac
    grep -qxF -- "$db" "$PR_DEFS/.databases" 2>/dev/null || may_quarantine=0
    [[ -L "$DATADIR/$db" ]] && may_quarantine=0
    if [[ $may_quarantine -eq 1 && -d "$DATADIR/$db" ]]; then
        local left
        left=$($BINARY_CLIENT -N -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='$db'" 2>>"$PR_LOG")
        if [[ "$left" == "0" ]]; then
            local q="$DATADIR/.system/orphan-quarantine-$PR_RUN_ID/$db"
            mkdir -p "$q"
            pr_try "Quarantine leftover files of $db into $q" bash -c "shopt -s dotglob nullglob; f=(\"$DATADIR/$db\"/*); [[ \${#f[@]} -eq 0 ]] || mv \"\${f[@]}\" \"$q\"/"
            pr_try "Drop database $db (after quarantine)" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP DATABASE IF EXISTS \`$db\`"
            rmdir "$DATADIR/$db" 2>/dev/null
        fi
    fi
    pr_cmd "Create database $db" $BINARY_CLIENT -e "${PR_SQL_INIT}CREATE DATABASE \`$db\`"
}

# pr_empty_repman_schema does for replication_manager_schema what the drop of
# a database does for the others, without dropping the schema: every table,
# view, routine and event of it goes but the jobs table (PR_REPMAN_KEEP_TABLE),
# which stays as it is on this server. The schema is created when missing.
pr_empty_repman_schema() {
    local db="$PR_REPMAN_SCHEMA" t type rtype rname
    pr_cmd "Create database $db when missing" $BINARY_CLIENT -e "${PR_SQL_INIT}CREATE DATABASE IF NOT EXISTS \`$db\`"
    while IFS=$'\t' read -r t type; do
        [[ -z "$t" || "$t" == "$PR_REPMAN_KEEP_TABLE" ]] && continue
        if [[ "$type" == "VIEW" ]]; then
            pr_try "Drop view $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP VIEW IF EXISTS \`$db\`.\`$t\`"
        else
            pr_try "Drop $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
        fi
    done < <($BINARY_CLIENT -N -B -e "SELECT table_name, table_type FROM information_schema.tables WHERE table_schema='$db'" 2>>"$PR_LOG")
    while IFS=$'\t' read -r rtype rname; do
        [[ -z "$rname" ]] && continue
        pr_try "Drop $rtype $db.$rname" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP $rtype IF EXISTS \`$db\`.\`$rname\`"
    done < <($BINARY_CLIENT -N -B -e "SELECT routine_type, routine_name FROM information_schema.routines WHERE routine_schema='$db' UNION ALL SELECT 'EVENT', event_name FROM information_schema.events WHERE event_schema='$db'" 2>>"$PR_LOG")
}

# pr_import_partitions fills the partitions of the (empty, just recreated)
# partitioned table db.t from the backup. MariaDB cannot DISCARD/IMPORT the
# tablespace of a partitioned table as a whole (ERROR 1031), so each partition
# is imported into a non-partitioned staging table of the same structure and
# swapped in with EXCHANGE PARTITION -- still a hot replace, on every version.
# Returns non-zero on the first failure; the caller drops the table.
pr_import_partitions() {
    local db="$1" t="$2" src="$BACKUPDIR/$1" dst="$DATADIR/$1"
    shift 2
    local f p stage ext moved
    for f in "$@"; do
        p="${f#*#[Pp]#}"
        stage="mrm_pivo_${RANDOM}${RANDOM}"
        moved=()
        if ! pr_try "Create staging table for $db.$t partition $p" $BINARY_CLIENT -e "${PR_SQL_INIT}CREATE TABLE \`$db\`.\`$stage\` LIKE \`$db\`.\`$t\`; ALTER TABLE \`$db\`.\`$stage\` REMOVE PARTITIONING; ALTER TABLE \`$db\`.\`$stage\` DISCARD TABLESPACE"; then
            pr_try "Drop staging table $db.$stage" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$stage\`"
            return 1
        fi
        for ext in ibd cfg exp; do
            if [[ -f "$src/$f.$ext" ]] && pr_try "Move $f.$ext for $db.$t" mv "$src/$f.$ext" "$dst/$stage.$ext"; then
                moved+=("$ext")
            fi
        done
        if pr_try "Import partition $p of $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}ALTER TABLE \`$db\`.\`$stage\` IMPORT TABLESPACE" &&
            pr_try "Exchange partition $p of $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}ALTER TABLE \`$db\`.\`$t\` EXCHANGE PARTITION \`$p\` WITH TABLE \`$db\`.\`$stage\`"; then
            pr_try "Drop staging table $db.$stage" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$stage\`"
            continue
        fi
        for ext in "${moved[@]}"; do
            mv "$dst/$stage.$ext" "$src/$f.$ext" 2>>"$PR_LOG"
        done
        pr_try "Drop staging table $db.$stage" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$stage\`"
        return 1
    done
    return 0
}

# pr_create_and_locate creates db.t from its backup definition and finds the
# file base name the server gave it: a table whose name is not plain ASCII is
# stored encoded on disk (n-dash as n@002ddash, "n space" as n@0020space), so
# the backup's files cannot be found from the table name. The files that
# appear in the database folder with the CREATE are the server's own answer.
# Sets PR_FILEBASE and PR_NEWFILES; fails, dropping the table again, unless
# exactly one base name appeared -- it never guesses which files to import.
pr_create_and_locate() {
    local db="$1" t="$2" dst="$DATADIR/$1" before after base
    before=$(ls -1A "$dst" 2>/dev/null | sort)
    pr_create_from_definition "$db" "$t" || return 1
    after=$(ls -1A "$dst" 2>/dev/null | sort)
    # Not the table's own files: MySQL 8 serialized dictionary files
    # (<table>_<id>.sdi) and InnoDB's auxiliary FULLTEXT index tablespaces
    # (FTS_<table id>_*.ibd), which the index rebuilds on its own.
    PR_NEWFILES=$(comm -13 <(printf '%s\n' "$before") <(printf '%s\n' "$after") | grep -v -e '\.sdi$' -e '^FTS_')
    base=$(printf '%s\n' "$PR_NEWFILES" | grep . | sed -E 's/\.[^.]+$//; s/#[Pp]#.*$//' | sort -u)
    if [[ $(printf '%s\n' "$base" | grep -c .) -ne 1 ]]; then
        pr_log "ERROR: cannot tell which files belong to $db.$t (created: $(printf '%s ' $PR_NEWFILES))."
        pr_try "Drop $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
        return 1
    fi
    PR_FILEBASE="$base"
    return 0
}

# pr_restore_innodb_table recreates db.t from its backup definition and
# imports its tablespace (every partition of a partitioned table). The backup
# must hold exactly the tablespaces the recreated table has -- same file base
# name, same partitions -- or nothing is imported. A table whose import is
# refused is dropped again and reported, and its files are taken back out of
# the datadir, so neither an orphan tablespace nor a half-imported table
# remains.
pr_restore_innodb_table() {
    local db="$1" t="$2" src="$BACKUPDIR/$1" dst="$DATADIR/$1"
    local f ext enc names=() moved=() created_parts backup_parts

    if ! pr_create_and_locate "$db" "$t"; then
        pr_skip "$db.$t" "cannot create the table from its backup definition"
        return
    fi
    enc="$PR_FILEBASE"
    created_parts=$(printf '%s\n' "$PR_NEWFILES" | grep -E "#[Pp]#.*\.ibd$" | sed 's/\.ibd$//' | sort)
    backup_parts=$(cd "$src" && ls -1 -- "$enc#P#"*.ibd "$enc#p#"*.ibd 2>/dev/null | sed 's/\.ibd$//' | sort)
    if [[ -n "$created_parts" || -n "$backup_parts" ]]; then
        if [[ "$created_parts" != "$backup_parts" ]]; then
            pr_try "Drop $db.$t (partitions differ from the backup)" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
            pr_skip "$db.$t" "the backup's partition tablespaces do not match its definition"
            return
        fi
        mapfile -t names <<<"$backup_parts"
        if pr_import_partitions "$db" "$t" "${names[@]}"; then
            pr_log "Restored partitioned $db.$t (${#names[@]} partitions)."
        else
            pr_try "Drop $db.$t after failed partition import" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
            pr_skip "$db.$t" "partition import failed"
        fi
        return
    fi
    if [[ ! -f "$src/$enc.ibd" ]]; then
        pr_try "Drop $db.$t (no tablespace in the backup)" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
        pr_skip "$db.$t" "no tablespace $enc.ibd in the backup"
        return
    fi
    if ! pr_try "Discard tablespace $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}ALTER TABLE \`$db\`.\`$t\` DISCARD TABLESPACE"; then
        pr_try "Drop $db.$t after failed discard" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
        pr_skip "$db.$t" "DISCARD TABLESPACE failed"
        return
    fi
    for ext in ibd cfg exp; do
        if [[ -f "$src/$enc.$ext" ]] && pr_try "Move $enc.$ext for $db.$t" mv "$src/$enc.$ext" "$dst/$enc.$ext"; then
            moved+=("$enc.$ext")
        fi
    done
    if pr_try "Import tablespace for $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}ALTER TABLE \`$db\`.\`$t\` IMPORT TABLESPACE"; then
        return
    fi
    for f in "${moved[@]}"; do
        mv "$dst/$f" "$src/$f" 2>>"$PR_LOG"
    done
    pr_try "Drop $db.$t after failed import" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
    pr_skip "$db.$t" "IMPORT TABLESPACE failed"
}

# pr_restore_file_table restores a non-InnoDB table (MyISAM, Aria, CSV, ...).
# The table is first created from its backup definition to learn the file
# name the server uses for it (names can be stored encoded). With a .frm in
# the backup (MariaDB), that probe table is dropped again and the backup's own
# files -- .frm included -- are moved in as they are: an Aria table keeps its
# identity in them, and a fresh table given another server's data files is
# reported corrupt. Without a .frm (MySQL 8), the table must live in the data
# dictionary, so the created table stays and only its data files are
# replaced. Either way CHECK TABLE must pass before it counts as restored.
pr_restore_file_table() {
    local db="$1" t="$2" engine="$3" src="$BACKUPDIR/$1" dst="$DATADIR/$1" enc f n=0
    if ! pr_create_and_locate "$db" "$t"; then
        pr_skip "$db.$t" "cannot create the table from its backup definition"
        return
    fi
    enc="$PR_FILEBASE"
    if [[ -f "$src/$enc.frm" ]]; then
        pr_try "Drop the probe table $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
        for f in "$src/$enc".*; do
            [[ -e "$f" ]] || continue
            pr_try "Move $(basename "$f") for $db.$t" mv -f "$f" "$dst/" && n=$((n + 1))
        done
        # An Aria table copied from another server still carries that
        # server's log sequence numbers and is refused as corrupt until
        # zerofilled -- MariaDB's documented step for moving Aria tables
        # between servers. The rows are not changed.
        if [[ "$engine" == "Aria" ]]; then
            local aria_chk
            aria_chk=$(command -v aria_chk || command -v mariadb-aria-chk)
            if [[ -n "$aria_chk" ]]; then
                pr_try "Zerofill Aria table $db.$t" "$aria_chk" --zerofill --silent "$dst/$enc"
                [[ $isr -eq 1 ]] && chown mysql:mysql "$dst/$enc".*
            else
                pr_log "No aria_chk binary to zerofill $db.$t."
            fi
        fi
    else
        pr_try "Close $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}FLUSH TABLE \`$db\`.\`$t\`"
        for f in "$src/$enc".*; do
            [[ -e "$f" ]] || continue
            case "$f" in *.sdi | *.par) continue ;; esac
            pr_try "Replace $(basename "$f") for $db.$t" mv -f "$f" "$dst/" && n=$((n + 1))
        done
    fi
    pr_try "Flush table $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}FLUSH TABLE \`$db\`.\`$t\`"
    local chk
    chk=$($BINARY_CLIENT -N -B -e "${PR_SQL_INIT}CHECK TABLE \`$db\`.\`$t\`" 2>>"$PR_LOG" | awk -F'\t' 'END{print $3" "$4}')
    if [[ $n -eq 0 || "$chk" != "status OK" ]]; then
        pr_log "CHECK TABLE $db.$t: ${chk:-no result}; $n file(s) from the backup."
        pr_try "Drop $db.$t" $BINARY_CLIENT -e "${PR_SQL_INIT}DROP TABLE IF EXISTS \`$db\`.\`$t\`"
        pr_skip "$db.$t" "$engine files missing from the backup or failing CHECK TABLE"
    fi
}

# pr_restore_memory_table recreates a MEMORY table. Its rows only ever live in
# RAM, so no backup holds them (a server restart empties it just the same).
# It is opened once here, inside the restore's binlog-free session: MariaDB
# logs an implicit DELETE the first time a MEMORY table is opened, which on a
# replica would otherwise land in its binlog as an errant transaction.
pr_restore_memory_table() {
    local db="$1" t="$2"
    if ! pr_create_from_definition "$db" "$t"; then
        pr_skip "$db.$t" "cannot create the table from its backup definition"
        return
    fi
    pr_try "Open MEMORY table $db.$t without binary logging" $BINARY_CLIENT -e "${PR_SQL_INIT}SELECT 1 FROM \`$db\`.\`$t\` LIMIT 0"
    pr_log "MEMORY table $db.$t recreated empty: its rows are never part of a backup."
}

# pr_verify_restore compares what now exists on the server with what the
# backup contained -- every table, sequence, view, routine, event and
# trigger of every restored database. Anything missing fails the restore, so
# repman does not put the node back into replication incomplete.
pr_verify_restore() {
    local db want have missing rc=0
    for db in $(pr_list_databases); do
        want=$(cut -f1 "$PR_DEFS/$db/.list" | sort)
        have=$($BINARY_CLIENT -N -B -e "SELECT table_name FROM information_schema.tables WHERE table_schema='$db'" 2>>"$PR_LOG" | sort)
        missing=$(comm -23 <(printf '%s\n' "$want") <(printf '%s\n' "$have") | grep .)
        if [[ -s "$PR_DEFS/$db/.routines" ]]; then
            want=$(sort "$PR_DEFS/$db/.routines")
            have=$($BINARY_CLIENT -N -B -e "SELECT routine_type, routine_name FROM information_schema.routines WHERE routine_schema='$db' UNION ALL SELECT 'EVENT', event_name FROM information_schema.events WHERE event_schema='$db' UNION ALL SELECT 'TRIGGER', trigger_name FROM information_schema.triggers WHERE trigger_schema='$db'" 2>>"$PR_LOG" | sort)
            missing+=$'\n'$(comm -23 <(printf '%s\n' "$want") <(printf '%s\n' "$have") | grep . | tr '\t' ' ')
        fi
        missing=$(printf '%s\n' "$missing" | grep .)
        if [[ -n "$missing" ]]; then
            pr_log "VERIFY FAILED for $db, missing: $(printf '%s; ' $missing)"
            rc=1
        fi
    done
    if [[ $rc -eq 0 ]]; then
        pr_log "Verified: every table, view, routine, event and trigger of the backup exists on the server."
    else
        PR_STATUS=1
    fi
    return $rc
}


# pr_prepare_ok and pr_preflight check, before anything in the datadir is
# touched, that the prepare succeeded (before a server is ever started on the
# backup) and that every table of the backup has a definition and a
# supported layout. A failure leaves the server exactly as it was.
pr_prepare_ok() {
    if ! grep -q "completed OK!" "$1" 2>/dev/null; then
        pr_log "ERROR: the backup prepare did not complete (no 'completed OK!' in $1); nothing was changed."
        return 1
    fi
}

# pr_paths_ok succeeds when the directories the restore removes and replaces
# are set and absolute: an empty DATADIR or BACKUPDIR (a missing template
# value) would turn "$DATADIR/.system/..." into a path from the root of the
# filesystem, and a relative one into a path under the current directory.
pr_paths_ok() {
    [[ "$DATADIR" == /?* && "$DATADIR" != "/" && "$BACKUPDIR" == /?* && "$BACKUPDIR" != "/" ]]
}

# pr_rm_backupdir removes the unpacked backup; with unset directories it
# removes nothing and returns 1. reset_backupdir does the same and recreates
# the folder for a new transfer. Every removal of $BACKUPDIR goes through them.
pr_rm_backupdir() {
    pr_paths_ok || return 1
    rm -rf -- "$BACKUPDIR"
}

reset_backupdir() {
    pr_rm_backupdir && system_dir_claim && mkdir -p -- "$BACKUPDIR"
}

# proc_pgid prints the process group of process $1 (field 5 of /proc/$1/stat).
proc_pgid() {
    local s
    s=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
    s=${s##*) }
    set -- $s
    printf '%s' "$3"
}

# system_dir_claim creates $SYSTEM_DIR for this run when it does not exist,
# with the cookie that makes this run its owner.
system_dir_claim() {
    pr_paths_ok || return 1
    [[ -e "$SYSTEM_DIR" ]] && return 0
    mkdir -p -- "$SYSTEM_DIR" && proc_pgid "$$" >"$SYSTEM_DIR_COOKIE"
}

# system_dir_release removes a $SYSTEM_DIR a run created: with "self", at the
# end of this run's restore; otherwise once no process of the owning run's
# process group is left (a killed run). Returns 1 while it is kept.
system_dir_release() {
    local pgid
    pr_paths_ok && [[ -f "$SYSTEM_DIR_COOKIE" ]] || return 0
    pgid=$(cat "$SYSTEM_DIR_COOKIE" 2>/dev/null)
    if [[ "$1" != "self" || "$pgid" != "$(proc_pgid "$$")" ]]; then
        [[ "$pgid" =~ ^[0-9]+$ ]] && kill -0 -- "-$pgid" 2>/dev/null && return 1
    fi
    rm -rf -- "$SYSTEM_DIR"
}

# pr_disk_ok checks, between the phases that write on the datadir volume after
# the stream was received, that RECEIVE_MIN_FREE_PCT percent of it is still
# free. When it is not, the backup is removed (it would keep the volume full)
# and PR_STATUS=1; returns 1. Called before anything in the datadir changes.
pr_disk_ok() {
    local phase="$1" total avail floor msg
    read -r total avail < <(df -P -B1 "$DATADIR" 2>/dev/null | awk 'NR==2{print $2, $4}')
    floor=$((${total:-0} * RECEIVE_MIN_FREE_PCT / 100))
    [[ -n "$avail" && "$avail" -ge "$floor" ]] && return 0
    msg="Partial restore stopped $phase: less than ${RECEIVE_MIN_FREE_PCT}% is free on the datadir volume ($((${avail:-0} / 1048576)) MiB free of $((${total:-0} / 1048576)) MiB). The backup was removed; no database was changed. Free space, or restore on a larger volume."
    pr_log "ERROR: $msg"
    pr_rm_backupdir
    PR_STATUS=1
    return 1
}

# pr_unsafe_name succeeds for an object name that cannot be put in the SQL
# the restore builds (quoted identifier, string literal) without escaping.
pr_unsafe_name() {
    [[ "$1" == *[\`\'\"\\]* ]]
}

pr_preflight() {
    local db t type engine rc=0
    if [[ ! -f "$PR_DEFS/.databases" ]]; then
        pr_log "ERROR: no database list was exported from the backup."
        return 1
    fi
    for db in $(pr_list_databases); do
        # A name the server stores encoded on disk (e.g. my-db as my@002ddb)
        # has no folder of that name: refuse rather than guess the files.
        if [[ ! -d "$BACKUPDIR/$db" || -L "$BACKUPDIR/$db" ]]; then
            pr_log "ERROR: database $db has no folder of that name in the backup."
            rc=1
            continue
        fi
        while IFS=$'\t' read -r t type engine; do
            [[ -z "$t" ]] && continue
            if pr_unsafe_name "$t"; then
                pr_log "ERROR: $db.$t has a quote, backtick or backslash in its name: it cannot be restored safely."
                rc=1
                continue
            fi
            if [[ ! -s "$PR_DEFS/$db/$t.sql" ]]; then
                pr_log "ERROR: no backup definition for $db.$t."
                rc=1
            fi
            if [[ "$engine" == "InnoDB" ]] && { compgen -G "$BACKUPDIR/$db/$t#P#*#SP#*.ibd" || compgen -G "$BACKUPDIR/$db/$t#p#*#sp#*.ibd"; } >/dev/null; then
                pr_log "ERROR: $db.$t is subpartitioned; EXCHANGE PARTITION cannot hot-replace subpartitions."
                rc=1
            fi
        done <"$PR_DEFS/$db/.list"
        # Routines, triggers and events are named in SQL later too.
        while IFS=$'\t' read -r type t; do
            if [[ -n "$t" ]] && pr_unsafe_name "$t"; then
                pr_log "ERROR: $type $db.$t has a quote, backtick or backslash in its name: it cannot be restored safely."
                rc=1
            fi
        done <"$PR_DEFS/$db/.routines" 2>/dev/null
    done
    return $rc
}

partialRestore() {
    send_lines_to_api "Starting partial restore..." "$job" "$LVL_INFO"
    # Deliberately NOT seeded from the prepare command's own exit status: that
    # was tried (folding $? from the mariabackup/xtrabackup --prepare --export
    # invocation in here) and reverted -- mariabackup/xtrabackup --prepare
    # --export can return a nonzero exit code from a harmless warning in its
    # internal --bootstrap sub-invocation while still producing a fully usable
    # export, so treating that exit code as authoritative caused false-positive
    # errors on restores that actually succeeded (confirmed: partialRestore
    # below ran to completion normally in the case that surfaced this). What
    # actually happened to the prepared files is only knowable by the restore
    # steps below actually touching them, so PR_STATUS is deliberately judged
    # solely on those (pr_cmd/pr_pipe), matching SQL mode's doneJob() check.
    PR_STATUS=0
    case "$job" in
    reseed*)
        PR_LOG="$LOG_DIR/reseed.out"
        ;;
    flashback*)
        PR_LOG="$LOG_DIR/flash.out"
        ;;
    *)
        PR_LOG="$LOG_DIR/$job.out"
        ;;
    esac

    if ! pr_paths_ok; then
        PR_STATUS=1
        echo "Partial restore not started: the data directory is not set. No database or table was changed." >>"$LOG_DIR/$job.out"
        send_lines_to_api "Partial restore not started: the data directory is not set." "$job" "$LVL_ERROR"
        return $PR_STATUS
    fi
    pr_log "Partial restore started for job $job."

    local isr=0
    [[ "$(id -u)" == "0" ]] && isr=1

    if [[ $isr -eq 1 ]]; then
        pr_cmd "Chown backup directory" chown -R "$(db_owner mysql:mysql)" "$BACKUPDIR"
    else
        pr_log "Skipping chown of backup directory; not running as root."
    fi

    PR_SKIPPED=()
    PR_RUN_ID=$(date -u +%Y%m%d%H%M%S)
    PR_DEFS="$BACKUPDIR/.mrm_defs"

    # No database or table is touched until the backup is known to be
    # prepared and every definition has been read from it. (Before that the
    # job already wrote on the datadir volume: the unpacked backup and the
    # temporary definition server's folders, removed when it stops.)
    send_lines_to_api "Reading table definitions from the backup..." "$job" "$LVL_DEBUG"
    if ! pr_prepare_ok "$PR_LOG" || ! pr_disk_ok "after the backup was prepared" || ! pr_export_definitions ||
        ! pr_disk_ok "after the definitions were read" || ! pr_preflight; then
        PR_STATUS=1
        pr_log "Partial restore aborted before any database or table change."
        echo "Partial restore aborted before any database or table change. See $PR_LOG." >>"$LOG_DIR/$job.out"
        send_lines_to_api "Partial restore aborted before any database or table change." "$job" "$LVL_ERROR"
        return $PR_STATUS
    fi

    local db t type engine views=() mh
    PR_IS_REPLICA=0
    mh=$(pr_master_host)
    [[ -n "$mh" ]] && PR_IS_REPLICA=1
    for db in $(pr_list_databases); do
        pr_log "Restoring database $db."
        send_lines_to_api "Restoring $db..." "$job" "$LVL_DEBUG"
        pr_recreate_database "$db"
        while IFS=$'\t' read -r t type engine; do
            [[ -z "$t" ]] && continue
            if [[ "$type" == "VIEW" ]]; then
                views+=("$db.$t")
            elif [[ "$engine" == "InnoDB" ]]; then
                pr_restore_innodb_table "$db" "$t"
            elif [[ "$engine" == "MEMORY" ]]; then
                pr_restore_memory_table "$db" "$t"
            else
                pr_restore_file_table "$db" "$t" "$engine"
            fi
        done <"$PR_DEFS/$db/.list"
    done
    # Routines before views: a view may call a stored function.
    for db in $(pr_list_databases); do
        pr_restore_routines "$db"
    done
    # Views last: they may select from tables of any database. A view on
    # another view can fail until that one exists, hence a few passes.
    local pass pending=("${views[@]}") retry
    for pass in 1 2 3 4 5; do
        retry=()
        for t in "${pending[@]}"; do
            db="${t%%.*}"
            if ! pr_create_from_definition "$db" "${t#*.}"; then
                retry+=("$t")
            fi
        done
        pending=("${retry[@]}")
        [[ ${#pending[@]} -eq 0 ]] && break
    done
    for t in "${pending[@]}"; do
        pr_skip "$t" "view could not be recreated"
    done
    pr_verify_restore
    if [[ ${#PR_SKIPPED[@]} -gt 0 ]]; then
        pr_log "Objects not restored (${#PR_SKIPPED[@]}): ${PR_SKIPPED[*]}"
        send_lines_to_api "Partial restore could not restore ${#PR_SKIPPED[@]} object(s): ${PR_SKIPPED[*]}" "$job" "$LVL_ERROR"
    fi
    # MyISAM tables of the mysql schema (MariaDB <= 10.3 layouts; Aria and
    # InnoDB since) are taken from the backup, except the account and grant
    # tables: the target's users and privileges are kept.
    for file in $(find $BACKUPDIR/mysql/ -name "*.MYD" | xargs -r -n 1 basename | cut -d'.' --complement -f2-); do
        case "$file" in
        user | db | host | global_priv | tables_priv | columns_priv | procs_priv | proxies_priv | roles_mapping | default_roles | role_edges | password_history) continue ;;
        esac
        pr_cmd "Move MyISAM files for mysql.$file" mv "$BACKUPDIR/mysql/$file."* "$DATADIR/mysql/"
        pr_cmd "Flush table mysql.$file" $BINARY_CLIENT -e "set sql_log_bin=0;FLUSH TABLE mysql.$file"
    done
    send_lines_to_api "Extracting GTID of the last change..." "$job" "$LVL_DEBUG"
    local g="" binfile="" binpos=""
    local f
    for f in "$BACKUPDIR/mariadb_backup_binlog_info" "$BACKUPDIR/xtrabackup_binlog_info"; do
        if [[ -f "$f" ]]; then
            binfile=$(awk '{print $1}' "$f" 2>>"$PR_LOG")
            binpos=$(awk '{print $2}' "$f" 2>>"$PR_LOG")
            g=$(awk '{print $3}' "$f" 2>>"$PR_LOG")
            [[ -n "$g" ]] && break
        fi
    done
    if [[ -z "$g" ]]; then
        for f in "$BACKUPDIR/mariadb_backup_info" "$BACKUPDIR/xtrabackup_info"; do
            if [[ -f "$f" ]]; then
                local l
                l=$(grep -m1 '^binlog_pos' "$f" 2>>"$PR_LOG")
                if [[ -n "$l" ]]; then
                    g=$(echo "$l" | awk -F, '{print $3}')
                    if [[ -n "$g" ]]; then
                        g=$(echo "$g" | sed -e 's/.*GTID of the last change[: ]*//')
                    else
                        g=$(echo "$l" | awk -F'= ' '{print $2}' | awk '{print $3}')
                    fi
                fi
                [[ -n "$g" ]] && break
            fi
        done
    fi
    if [[ -n "$g" ]]; then
        g=$(echo "$g" | tr -d '\r' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')
    fi

    if [[ -z "$g" ]]; then
        pr_log "No GTID info found in prepared backup."
    fi
    local vinfo=""
    vinfo=$($BINARY_CLIENT -N -e "SELECT VERSION();" 2>>"$PR_LOG")
    local vendor="mariadb"
    [[ "$vinfo" != *MariaDB* ]] && vendor="mysql"

    # GTID reset/apply and channel restart are NOT done here in either job
    # mode. This shell script only extracts the restore-confirmed position
    # and reports it, structured; repman is the vendor/topology-aware owner
    # that resets, applies the GTID, and restarts channels once this job
    # reports done -- via two different transports depending on job mode:
    #
    # SQL mode: this job has a jobs-table row, so the metadata goes in its
    # payload column; repman's AfterJobProcess (cluster/srv_job_backup.go),
    # driven by the SQL-mode-only terminal-job reconciliation
    # JobsCheckFinished, reads it from there.
    #
    # API mode: there is no jobs-table row (no $ID), so PARTIAL_RESTORE_JSON
    # (set here, NOT local -- it must survive after this function returns)
    # is picked up by the "done" report_job_state call below in the main
    # dispatch loop and sent in that HTTP callback's body instead; repman's
    # handlerMuxServerJobState (server/api_database.go) reads it from there
    # and calls the same RecoverPhysicalRestore repman uses for SQL mode.
    PARTIAL_RESTORE_JSON=$(printf '{"vendor":"%s","gtid":"%s","binLogFile":"%s","binLogPos":"%s"}' \
        "$vendor" "$g" "$binfile" "$binpos")
    if [[ "$JOBS_MODE" != "api" && -n "$ID" ]]; then
        pr_cmd "Report restore metadata" $BINARY_CLIENT -e "set sql_log_bin=0;UPDATE replication_manager_schema.jobs SET payload='$PARTIAL_RESTORE_JSON' WHERE id=$ID;"
    fi

    send_lines_to_api "Flushing privileges..." "$job" "$LVL_DEBUG"
    pr_cmd "Flush privileges" $BINARY_CLIENT -e "set sql_log_bin=0;flush privileges;"

    # Replication restart is intentionally NOT done here, in either job mode
    # -- repman is the sole restart authority (SQL mode: AfterJobProcess off
    # the payload column; API mode: handlerMuxServerJobState off this job's
    # "done" callback body, see PARTIAL_RESTORE_JSON above), and restarts
    # every channel by its real ConnectionName, symmetric with the
    # StopAllSlaves() call made before the restore began.
    local mh=""
    mh=$(pr_master_host)
    if [[ -n "$mh" && "$mh" != "NULL" ]]; then
        pr_log "Master_Host configured ($mh); leaving channel restart to repman."
    else
        pr_log "No Master_Host configured; leaving channel restart to repman."
    fi

    if [[ "$PR_STATUS" -eq 0 ]]; then
        # The backup is no longer needed: without this it would hold about
        # its whole size on the datadir volume until the next reseed. After a
        # failure it is kept, to investigate, unless this run created .system:
        # system_dir_release then removes it whole (#2202). Quarantined
        # leftovers of earlier failed restores are bounded to the newest three.
        pr_try "Remove the restored backup $BACKUPDIR" pr_rm_backupdir
        ls -1dt "$DATADIR"/.system/orphan-quarantine-* 2>/dev/null | tail -n +4 | while read -r f; do
            pr_try "Remove old quarantine $f" rm -rf "$f"
        done
        echo "Partial restore completed successfully. See $PR_LOG." >>"$LOG_DIR/$job.out"
        send_lines_to_api "Partial restore done." "$job" "$LVL_INFO"
    else
        echo "Partial restore completed with errors. See $PR_LOG." >>"$LOG_DIR/$job.out"
        send_lines_to_api "Partial restore completed with errors." "$job" "$LVL_ERROR"
    fi
    return $PR_STATUS
}

jobsCheck() {
    if [ -f "$LOG_DIR/jobs-check.process.out" ]; then
        rm -f "$LOG_DIR/jobs-check.process.out"
    fi

    if [ -f "$LOG_DIR/jobs-check.out" ]; then
        rm -f "$LOG_DIR/jobs-check.out"
    fi

    if [ -d "$CHECKPOINT_DIR/jobs-check.checkpoint" ]; then
        rm -f "$CHECKPOINT_DIR/jobs-check.checkpoint"
    fi

    mkdir -p "$LOG_DIR/jobs-check.run"

    # Ensure run lockdir for current job is removed on script exit. Intended to replace the previous job trap which already removed at the end of loop entry.
    trap 'remove_run_lockdir "jobs-check"' EXIT

    check_task_needs "jobs-check"
    checkresult=$?
    if [ "$checkresult" != "0" ]; then
        if [ "$checkresult" = "2" ]; then
            echo "Failed to check task needs from API." >"$LOG_DIR/jobs-check.process.out"
        else
            echo "No need to run jobs-check." >"$LOG_DIR/jobs-check.process.out"
        fi

        remove_run_lockdir "jobs-check" 1
        trap - EXIT
        return $checkresult
    fi

    listenerCleaner

    export LOG_DIR CHECKPOINT_DIR LOCK_DIR  # ensure subshells inherit them
    process_log_file "jobs-check" &

    echo "Sending this script to the jobs check receiver." >"$LOG_DIR/jobs-check.process.out"
    if job_cli check "${BASH_SOURCE[0]}" 2>>"$LOG_DIR/jobs-check.process.out"; then
        echo "Script sent successfully." >>"$LOG_DIR/jobs-check.process.out"
    else
        echo "Failed to send the script to the jobs check receiver." >>"$LOG_DIR/jobs-check.process.out"
        remove_run_lockdir "jobs-check" 1
        trap - EXIT
        return 2 # error
    fi

    remove_run_lockdir "jobs-check" 5

    trap - EXIT
    return 0
}

jobsUpgrade() {
    if [ -f "$LOG_DIR/jobs-upgrade.process.out" ]; then
        rm -f "$LOG_DIR/jobs-upgrade.process.out"
    fi

    if [ -f "$LOG_DIR/jobs-upgrade.out" ]; then
        rm -f "$LOG_DIR/jobs-upgrade.out"
    fi

    if [ -d "$CHECKPOINT_DIR/jobs-upgrade.checkpoint" ]; then
        rm -f "$CHECKPOINT_DIR/jobs-upgrade.checkpoint"
    fi

    mkdir -p "$LOG_DIR/jobs-upgrade.run"
    # Ensure run lockdir for current job is removed on script exit. Intended to replace the previous job trap which already removed at the end of loop entry.
    trap 'remove_run_lockdir "jobs-upgrade"' EXIT

    check_task_needs "jobs-upgrade"

    checkresult=$?
    if [ "$checkresult" != "0" ]; then
        if [ "$checkresult" = "2" ]; then
            echo "Failed to check task needs from API." >"$LOG_DIR/jobs-upgrade.process.out"
        else
            echo "No need to run jobs-upgrade." >"$LOG_DIR/jobs-upgrade.process.out"
        fi

        remove_run_lockdir "jobs-upgrade" 1
        trap - EXIT
        return
    fi

    listenerCleaner

    export LOG_DIR CHECKPOINT_DIR LOCK_DIR  # ensure subshells inherit them
    process_log_file "jobs-upgrade" &

    echo "Waiting new script." >"$LOG_DIR/jobs-upgrade.process.out"

    # Listen on the jobs port, ask for the current script, receive it in a temporary file
    TEMP_FILE="${BASH_SOURCE[0]}.tmp"
    job_cli upgrade "$TEMP_FILE" --listen "$JOBS_LISTEN" --accept-timeout 120 2>>"$LOG_DIR/jobs-upgrade.process.out"
    UPGRADE_RC=$?

    # Only replace if the script was received
    if [ $UPGRADE_RC -eq 0 ] && [ -s "$TEMP_FILE" ]; then
        # Check if the new script has # EOF marker
        if ! grep -q '^# EOF$' "$TEMP_FILE"; then
            send_lines_to_api "Received script is invalid (missing EOF marker)." "jobs-upgrade" "$LVL_ERROR"
            rm -f "$TEMP_FILE"
        else
            # Replace the current script
            chmod +x "$TEMP_FILE"
            cp "$TEMP_FILE" "${BASH_SOURCE[0]}"

            send_lines_to_api "Script updated. Re-executing with the new version." "jobs-upgrade" "$LVL_INFO"

            remove_run_lockdir "jobs-upgrade" 5
            trap - EXIT

            # Re-execute with the new version
            exec bash "${BASH_SOURCE[0]}" "$@"
        fi
    elif [ $UPGRADE_RC -eq 3 ]; then
        send_lines_to_api "New script refused: $(tail -n 1 "$LOG_DIR/jobs-upgrade.process.out")." "jobs-upgrade" "$LVL_ERROR"
        rm -f "$TEMP_FILE"
    else
        send_lines_to_api "Failed to receive the new script: $(tail -n 1 "$LOG_DIR/jobs-upgrade.process.out")." "jobs-upgrade" "$LVL_ERROR"
        rm -f "$TEMP_FILE"
    fi

    remove_run_lockdir "jobs-upgrade" 1
    trap - EXIT
}

#######################
# JOB START HERE
#######################

validate_environment || exit 1

ensure_directories || exit 1

require_repman_client || exit 1
readonly REPMAN_CLIENT

select_database_binaries || exit 1


# DBU sensor: push the service cgroup + datadir maxima once per run (~60s
# launcher cadence), BEFORE the job dispatch, so it still fires on a cycle where
# a backup would later block or early-exit. Thin + fail-soft (see collect_dbu).
collect_dbu || true

# Files of the jobs' former HTTP client, no longer written
rm -f "$LOG_DIR/curl_response.txt" "$LOG_DIR/request.txt" "$LOG_DIR/encrypt.txt" "$LOG_DIR/.job_token" "$LOG_DIR/.stream_nonces" "$LOG_DIR/.stream_nonces.lock" "$LOG_DIR/stream.refused"

recoverDeadJobs
# after recoverDeadJobs stopped the definitions server of a killed restore
system_dir_release

jobsCheck
checkresult=$?
if [ "$checkresult" != "2" ]; then
    # If jobsCheck did not error, proceed to jobsUpgrade
    jobsUpgrade "$@"
fi

####################
# Check if the configuration file has changed
####################
if need_refresh_config; then
    send_lines_to_api "Config refresh needed, running print jobs..." "print-defaults" "$LVL_INFO"
    run_config_print_jobs
else
    send_lines_to_api "No need to refresh configuration." "print-defaults" "$LVL_DEBUG"
fi

#####################
# OTHER JOBS
#####################

for job in "${JOBS[@]}"; do

    TASK_NEEDED=false
    ADDRESS=""
    DUMP_ARGS_B64=""
    DUMP_LOCK_DDL=""
    ID=""

    if [[ "$JOBS_MODE" == "api" ]]; then
        # API mode: check cookies via the needs API endpoint
        if check_task_needs "$job"; then
            TASK_NEEDED=true
            # For tasks that stream data, get the receiver address from the API
            case "$job" in
                mariabackup|xtrabackup|mysqldump|cpimport|reseedmariabackup|reseedxtrabackup|flashbackmariabackup|flashbackxtrabackup|errorlog|slowquery|auditlog|sqlerrorlog)
                    if get_task_receiver "$job"; then
                        ADDRESS="$RECEIVER_ADDRESS"
                        DUMP_ARGS_B64="$RECEIVER_DUMP_ARGS"
                        DUMP_LOCK_DDL="$RECEIVER_LOCK_DDL"
                    else
                        send_lines_to_api "Failed to get receiver for $job" "$job" "$LVL_ERROR"
                        TASK_NEEDED=false
                    fi
                    ;;
            esac
        fi
    elif [[ "$job" == "mysqldump" ]]; then
        # SQL mode: a remote mysqldump row carries the receiver port and, as its payload,
        # the dump arguments then whether to block DDL (<args>@<0|1>); the row of
        # replication-manager's own local run has port 0
        TASK=($(echo "SELECT concat(id,'@',server,':',port,'@',payload) FROM replication_manager_schema.jobs WHERE task='$job' and done=0 AND state=0 AND port<>0 order by id desc limit 1" | $BINARY_CLIENT -N))
        ADDRESS=($(echo $TASK | awk -F@ '{ print $2 }'))
        ID=($(echo $TASK | awk -F@ '{ print $1 }'))
        # id@server:port@<dump arguments, base64>@<lock DDL 0|1>: base64 holds no '@' and
        # replication-manager always sends arguments (--master-data at least)
        DUMP_ARGS_B64=$(echo $TASK | awk -F@ '{ print $3 }')
        DUMP_LOCK_DDL=$(echo $TASK | awk -F@ '{ print $4 }')
        if [ "$ID" != "" ]; then
            TASK_NEEDED=true
        fi
    else
        # SQL mode (default): poll the jobs table
        TASK=($(echo "SELECT concat(id,'@',server,':',port) FROM replication_manager_schema.jobs WHERE task='$job' and done=0 AND state=0 order by id desc limit 1" | $BINARY_CLIENT -N))
        ADDRESS=($(echo $TASK | awk -F@ '{ print $2 }'))
        ID=($(echo $TASK | awk -F@ '{ print $1 }'))
        if [ "$ID" != "" ]; then
            TASK_NEEDED=true
        fi
    fi

    if $TASK_NEEDED; then
        send_lines_to_api "Job $job initiated. Clearing previous logs..." "$job" "$LVL_INFO"
        case "$job" in
            mariabackup|xtrabackup|mysqldump)
                rm -f "$LOG_DIR/backup.out"
                ;;
            reseedmariabackup|reseedxtrabackup)
                rm -f "$LOG_DIR/reseed.out"
                ;;
            flashbackmariabackup|flashbackxtrabackup)
                rm -f "$LOG_DIR/flash.out"
                ;;
        esac

        rm -f "$LOG_DIR/$job.out"
        rm -f "$CHECKPOINT_DIR/$job.checkpoint"

        mkdir -p "$LOG_DIR/$job.run"
        echo "$$" >"$LOG_DIR/$job.run/pid"
        proc_start_ticks "$$" >"$LOG_DIR/$job.run/start"
        process_log_file "$job" &
        trap 'remove_run_lockdir "$job"' EXIT
        echo "Processing $job"

        # Report job as processing
        if [[ "$JOBS_MODE" == "api" ]]; then
            report_job_state "$job" "processing"
        elif [[ -n "$ID" ]]; then
            $BINARY_CLIENT -e "set sql_log_bin=0;UPDATE replication_manager_schema.jobs set done=1 WHERE done=0 AND task='$job' AND ID<>$ID;"
            $BINARY_CLIENT -e "set sql_log_bin=0;UPDATE replication_manager_schema.jobs set state=1, result='processing' WHERE task='$job' AND ID=$ID;"
        fi

        case "$job" in
        reseedxtrabackup)
            reset_backupdir
            echo "Waiting for the backup stream." >>"$LOG_DIR/reseed.out"
            listenerCleaner
            echo "Waiting backup." >"$LOG_DIR/$job.out"
            if receiveBackup xbstream; then
                $XTRABACKUP --prepare --export --target-dir=$BACKUPDIR 2>>"$LOG_DIR/reseed.out"
                partialRestore
            fi
            ;;
        reseedmariabackup)
            reset_backupdir
            echo "Waiting for the backup stream." >>"$LOG_DIR/reseed.out"
            listenerCleaner
            echo "Waiting backup." >"$LOG_DIR/$job.out"
            if receiveBackup mbstream; then
                # mbstream -p, --parallel
                # pr_stage_undo_dir: backup-my.cnf holds the source server's undo directory
                if pr_stage_undo_dir "$LOG_DIR/reseed.out"; then
                    $MARIADB_BACKUP --prepare --export --target-dir=$BACKUPDIR 2>>"$LOG_DIR/reseed.out"
                    partialRestore
                else
                    # no prepare, no restore: the job ends with an error status (PR_STATUS is what
                    # doneJob() and the API result read) and carries no restore metadata
                    PR_STATUS=1 PARTIAL_RESTORE_JSON=""
                    echo "Backup not prepared, nothing was changed. See $LOG_DIR/reseed.out." >>"$LOG_DIR/$job.out"
                fi
            fi
            ;;
        flashbackxtrabackup)
            reset_backupdir
            echo "Waiting for the backup stream." >>"$LOG_DIR/flash.out"
            listenerCleaner
            echo "Waiting backup." >"$LOG_DIR/$job.out"
            if receiveBackup xbstream; then
                $XTRABACKUP --prepare --export --target-dir=$BACKUPDIR 2>>"$LOG_DIR/flash.out"
                partialRestore
            fi
            ;;
        flashbackmariabackup)
            reset_backupdir
            echo "Waiting for the backup stream." >>"$LOG_DIR/flash.out"
            listenerCleaner
            echo "Waiting backup." >"$LOG_DIR/$job.out"
            if receiveBackup xbstream; then
                if pr_stage_undo_dir "$LOG_DIR/flash.out"; then
                    $MARIADB_BACKUP --prepare --export --target-dir=$BACKUPDIR 2>>"$LOG_DIR/flash.out"
                    partialRestore
                else
                    PR_STATUS=1 PARTIAL_RESTORE_JSON=""
                    echo "Backup not prepared, nothing was changed. See $LOG_DIR/flash.out." >>"$LOG_DIR/$job.out"
                fi
            fi
            ;;
        xtrabackup)
            # The jobs directory: /docker-entrypoint-initdb.d exists in the containers only
            cd "${TMP_DIR:?the jobs directory is not set}" || exit 1
            xtrabackup_undo_args
            $XTRABACKUP --defaults-file=$MYSQL_CONF/my.cnf --backup "${XB_UNDO_ARGS[@]}" -u$USER -H$MYSQL_SERVER -p$PASSWORD -P$MYSQL_PORT --stream=xbstream --target-dir=$LOG_DIR/ 2>"$LOG_DIR/backup.out" | stream_cli --to "$ADDRESS" &>"$LOG_DIR/$job.out"
            ;;
        mariabackup)
            # The jobs directory: /docker-entrypoint-initdb.d exists in the containers only
            cd "${TMP_DIR:?the jobs directory is not set}" || exit 1
            $MARIADB_BACKUP --defaults-file="$MYSQL_CONF/my.cnf" --backup --databases-exclude=.system --protocol=TCP --user="$USER" --host="$MYSQL_SERVER" --password="$PASSWORD" --port="$MYSQL_PORT" --stream=xbstream --target-dir="$LOG_DIR/" 2>"$LOG_DIR/backup.out" | stream_cli --to "$ADDRESS" &>"$LOG_DIR/$job.out"
            ;;
        mysqldump)
            # Logical backup on the DB node (scheduler-jobs-exec-remote): replication-manager
            # gives the dump arguments, the connection is the node's own
            DUMP_RC=(1)
            if [[ -n "$DUMP_ARGS_B64" ]]; then
                mapfile -t DUMP_ARGS < <(echo "$DUMP_ARGS_B64" | base64 -d)
                [[ "$DUMP_LOCK_DDL" == "1" ]] && lock_ddl_start
                stream_dump
                [[ "$DUMP_LOCK_DDL" == "1" ]] && lock_ddl_end
            else
                echo "No dump arguments received from replication-manager" >"$LOG_DIR/backup.out"
            fi
            ;;
        errorlog)
            dblogfile "$ERRORLOG" "$job"
            ;;
        slowquery)
            dblogfile "$SLOWLOG" "$job"
            ;;
        auditlog)
            dblogfile "$AUDITLOG" "$job"
            ;;
        sqlerrorlog)
            dblogfile "$SQLERRORLOG" "$job"
            ;;
        zfssnapback)
            LASTSNAP=$(zfs list -r -t all | grep zp%%ENV:SERVICES_SVCNAME%%_pod01 | grep daily | sort -r | head -n 1 | cut -d" " -f1)
            %%ENV:SERVICES_SVCNAME%% stop
            zfs rollback $LASTSNAP
            %%ENV:SERVICES_SVCNAME%% start
            ;;
        optimize)
            $BINARY_CHECK -o $DB_CONN_PARAMETERS --all-databases --skip-write-binlog &>"$LOG_DIR/$job.process.out"
            ;;
        mariadbupgrade)
            run_mariadb_upgrade "$job"
            ;;
        ariapack)
            run_aria_pack "$job"
            ;;
        cpimport)
            run_cpimport "$job"
            ;;
        restart)
            systemctl restart mysql
            journalctl -u mysql >"$LOG_DIR/$job.process.out"
            ;;
        stop)
            systemctl stop mysql
            journalctl -u mysql >"$LOG_DIR/$job.process.out"
            ;;
        esac

        # Report job completion
        if [[ "$JOBS_MODE" == "api" ]]; then
            # Check backup success the same way doneJob does.
            # Not `local`: this code runs in the top-level JOBS loop, not
            # inside a function — `local` here prints "local: can only be
            # used in a function" and does not assign. The script has no
            # set -e, so execution continues with api_job_result left
            # unset/stale for any job that doesn't hit the case branches
            # below (e.g. auditlog, sqlerrorlog), which then calls
            # report_job_state with an empty state and 404s on the route's
            # non-empty {jobstate} segment.
            api_job_result="done"
            case "$job" in
            mariabackup|xtrabackup)
                if ! grep -qE '([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2}|\[Xtrabackup\]) completed OK!' "$LOG_DIR/backup.out" 2>/dev/null; then
                    api_job_result="error"
                fi
                ;;
            mariadbupgrade)
                if ! mariadb_upgrade_succeeded; then
                    api_job_result="error"
                fi
                ;;
            ariapack)
                if ! aria_pack_succeeded; then
                    api_job_result="error"
                fi
                ;;
            cpimport)
                if [[ "$CPIMPORT_RC" != "0" ]]; then
                    api_job_result="error"
                fi
                ;;
            mysqldump)
                # the dump client and the stream to the receiver must both succeed
                if [[ "${DUMP_RC[0]}" != "0" || "${DUMP_RC[1]:-1}" != "0" ]]; then
                    api_job_result="error"
                fi
                ;;
            reseedmariabackup|reseedxtrabackup|flashbackmariabackup|flashbackxtrabackup)
                # Mirrors doneJob()'s SQL-mode check above: PR_STATUS is the
                # rollup partialRestore() computes from every actual restore
                # step (pr_cmd/pr_pipe), so it's the authoritative signal here.
                # Do NOT grep reseed.out/flash.out for "completed OK!" like the
                # plain mariabackup|xtrabackup case above does -- that banner
                # is emitted by --backup mode, not guaranteed by the --prepare
                # --export invocation these tasks use, so a fully successful
                # partial restore can still lack that exact line.
                if [ "$PR_STATUS" -ne 0 ]; then
                    api_job_result="error"
                fi
                ;;
            esac
            # Physical reseed/flashback: forward the restore metadata
            # partialRestore() extracted (PARTIAL_RESTORE_JSON, set inside it
            # unconditionally, not local) so repman can run the same
            # GTID-apply/channel-restart recovery this mode has no
            # jobs-table row to carry it through otherwise. See the
            # PARTIAL_RESTORE_JSON comment in partialRestore().
            case "$job" in
            reseedmariabackup|reseedxtrabackup|flashbackmariabackup|flashbackxtrabackup)
                report_job_state "$job" "$api_job_result" "$PARTIAL_RESTORE_JSON"
                ;;
            cpimport)
                report_job_state "$job" "$api_job_result" "" "$CPIMPORT_RESULT"
                ;;
            *)
                report_job_state "$job" "$api_job_result"
                ;;
            esac
            if [[ "$api_job_result" == "done" ]]; then
                send_lines_to_api "Job $job completed" "$job" "$LVL_INFO"
            else
                send_lines_to_api "Job $job ended with error" "$job" "$LVL_ERROR"
            fi
        else
            doneJob "$job"
        fi
        case "$job" in
        reseed* | flashback*) system_dir_release self ;;
        esac
        remove_run_lockdir "$job"
        trap - EXIT
    else
        # No task needed — handle special start case
        case "$job" in
        start)
            if [ "curl -so /dev/null -w '%{response_code}'   http://$REPLICATION_MANAGER_ADDR/api/clusters/$CLUSTER_NAME/servers/$MYSQL_SERVER/$MYSQL_PORT/need-start" == "200" ]; then
                curl http://$REPLICATION_MANAGER_ADDR/api/clusters/$CLUSTER_NAME/servers/$MYSQL_SERVER/$MYSQL_PORT/config | tar xzvf etc/* - -C $CONFDIR/../..
                systemctl start mysql
            fi
            ;;
        esac
    fi
done

# EOF
