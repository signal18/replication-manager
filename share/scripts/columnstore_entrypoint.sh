#!/bin/bash
# replication-manager ColumnStore entrypoint (#2002), one script for the two ways a MariaDB server
# gets ColumnStore:
#   - the engines bundle on the official mariadb image (the mcs db tag, ENGINES_BUNDLE.md): the
#     bundle's init container fetched mariadb-plugin-columnstore of the image's exact release, the
#     libraries and tools the image lacks, and CMAPI, into the bundle volume
#     (/usr/lib/mysql/plugin-bundle/columnstore/root, read-only here); the configurator delivers
#     this script as /docker-entrypoint-initdb.d/columnstore_entrypoint (no extension: the official
#     entrypoint never runs it as an init script) and the service runs it as the container's
#     entrypoint. It first puts the package's files where the package puts them (links into the
#     bundle, never over a file of the image), then everything below runs as in the image;
#   - our image signal18/mariadb-columnstore (docker/columnstore/Dockerfile), where the package
#     and CMAPI are installed: the same script is its entrypoint.
#
# ColumnStore needs its own processes before the server: the plugin talks to the DBRM
# (controllernode, port 8616) and the server aborts without it ("DBRM is read only").
# Outside a container systemd starts them; here CMAPI does, with its container process
# dispatcher: CMAPI owns the processes on every node (the UM and each PM, the same image
# and the same entrypoint), and a node joining the cluster restarts them all through it.
# Local storage (each node's dbroot on its own volume): no StorageManager, which is for
# S3 only.
#
# Start: the volume gets the package's files it lacks, CMAPI's configuration is set
# (container dispatcher, no CMAPI failover: OpenSVC and replication-manager place the
# nodes, API key = the cluster's root password), CMAPI starts as mysql like the
# package's units, the local CMAPI starts this node (block map load, processes in
# order, system catalog on the primary), then the official entrypoint runs the server.
#
# Stop (SIGTERM): the server first, then the node through CMAPI, whose workernode stop
# saves the block map (BRM) to the volume; without the save the next start (on the
# other node after a switch) finds no BRM and no ColumnStore table survives. If CMAPI
# does not answer, the processes are stopped in the package's order and the BRM saved
# here.
#
# From the bundle, ColumnStore that cannot start (the fetch failed, a process does not come up)
# never keeps the server down: the server starts without the engine (--columnstore=OFF) and
# replication-manager reports the engine not loaded (WARN0369). A node that cannot join its
# cluster still fails its start, as in the image.
set -euo pipefail

CS_LOG_DIR=/var/log/mariadb/columnstore
# ColumnStore's logs and CMAPI's output, in the container: each file bounded (F3/F4)
CS_LOG_MAX_MB=64
CS_PACKAGE_DIR=/usr/share/columnstore/var-lib-columnstore
CS_PACKAGE_ETC=/usr/share/columnstore/etc-columnstore
# the engines bundle's ColumnStore (prov_engines_bundle.go enginesBundleMount)
CS_BUNDLE_ROOT=/usr/lib/mysql/plugin-bundle/columnstore/root
CS_FROM_BUNDLE=""
CMAPI_DIR=/usr/share/columnstore/cmapi
CMAPI_CONF=/etc/columnstore/cmapi_server.conf
CMAPI_URL=https://127.0.0.1:8640/cmapi/0.4.0
# the cluster's root password: every server receives it, a node never takes the key of
# whoever reaches its CMAPI first
CMAPI_KEY="${CMAPI_API_KEY:-${MYSQL_ROOT_PASSWORD:-${MARIADB_ROOT_PASSWORD:-}}}"

log() { echo "$(date '+%F %T') columnstore-entrypoint: $*"; }

# wait until a port answers, bounded (host: 127.0.0.1 unless given)
wait_port() {
	local port="$1" what="$2" host="${3:-127.0.0.1}" i
	for i in $(seq 1 180); do
		if (exec 3<>"/dev/tcp/$host/$port") 2>/dev/null; then
			return 0
		fi
		sleep 1
	done
	log "$what did not open port $port on $host after 180 s"
	return 1
}

# one call to the local CMAPI; the key comes from the environment and is never printed
cmapi() {
	local method="$1" path="$2"
	curl -sk --max-time 600 -X "$method" "$CMAPI_URL/$path" \
		-H "x-api-key: $CMAPI_KEY" -H 'Content-Type: application/json' -d '{"timeout": 300}'
}

# ColumnStore from the engines bundle: the package's files (ColumnStore, CMAPI, the tools and
# libraries the image lacks) linked where the package puts them, the directories its post-install
# makes, the library cache. Never over a file of the image (cp -n). Root only (a container run as
# another user starts the server without ColumnStore). Returns 1 when ColumnStore cannot be
# installed this way.
install_from_bundle() {
	local d
	if [ -x /usr/bin/PrimProc ]; then
		return 0 # the image ships ColumnStore
	fi
	if [ ! -x "$CS_BUNDLE_ROOT/usr/bin/PrimProc" ] || [ ! -d "$CS_BUNDLE_ROOT/usr/share/columnstore/cmapi" ]; then
		log "no ColumnStore in the engines bundle ($CS_BUNDLE_ROOT): its status file says why"
		return 1
	fi
	if [ "$(id -u)" != 0 ]; then
		log "ColumnStore from the engines bundle needs the container to start as root"
		return 1
	fi
	CS_FROM_BUNDLE=1
	for d in usr bin sbin lib lib64; do
		if [ -d "$CS_BUNDLE_ROOT/$d" ] && [ ! -L "$CS_BUNDLE_ROOT/$d" ]; then
			cp -rsn "$CS_BUNDLE_ROOT/$d/." "/$d/" || {
				log "cannot link the bundle's /$d"
				return 1
			}
		fi
	done
	ldconfig || true
	# the package's /var/lib/columnstore and /etc/columnstore (with CMAPI's configuration): what a
	# fresh volume gets (prepare_volume)
	CS_PACKAGE_DIR="$CS_BUNDLE_ROOT/var/lib/columnstore"
	CS_PACKAGE_ETC="$CS_BUNDLE_ROOT/etc/columnstore"
	# CMAPI writes its self-signed certificate next to its code: a directory of the container
	chown mysql:mysql "$CMAPI_DIR/cmapi_server"
	log "ColumnStore $(cat /usr/share/columnstore/releasenum 2>/dev/null | tr '\n' ' ')from the engines bundle"
	return 0
}

# the directories the package's post-install makes (columnstore-post-install), which an image
# install made once and a bundle start makes in each new container
postinstall_dirs() {
	local d
	for d in archive corefiles trace cpimport install data/bulk/data/import data/bulk/job data/bulk/rollback data/bulk/tmpjob; do
		mkdir -p "$CS_LOG_DIR/$d"
	done
	chmod 777 "$CS_LOG_DIR/cpimport" "$CS_LOG_DIR/install"
	chmod -R 777 "$CS_LOG_DIR/data"
	mkdir -p /var/lib/columnstore/data1/systemFiles/dbrm /var/lib/columnstore/local /var/lock/subsys
	make_temp_dir
}

# ColumnStore's temporary file directory (SystemTempFileDir), made at each start: on the
# container's /tmp by default, on the ColumnStore volume with replication-manager's disk
# aggregation and join (apply_settings, which calls it again after setting it)
make_temp_dir() {
	local tmp
	tmp="$(/usr/bin/mcsGetConfig SystemConfig SystemTempFileDir 2>/dev/null || true)"
	if [ -n "$tmp" ]; then
		mkdir -p "$tmp"
		chmod 777 "$tmp"
	fi
}

# each ColumnStore log and CMAPI's output kept under CS_LOG_MAX_MB (opened in append mode:
# truncated in place)
bound_logs() {
	find "$CS_LOG_DIR" -type f -size +"${CS_LOG_MAX_MB}"M -exec truncate -s 0 {} + 2>/dev/null || true
}

prepare_volume() {
	mkdir -p "$CS_LOG_DIR" /var/lib/columnstore /etc/columnstore
	# a fresh volume hides the package's files (workernode aborts without local/module,
	# no Columnstore.xml): copy what is missing, never over what the volume holds
	cp -a --update=none "$CS_PACKAGE_DIR/." /var/lib/columnstore/
	cp -a --update=none "$CS_PACKAGE_ETC/." /etc/columnstore/
	postinstall_dirs
	chown -R mysql:mysql "$CS_LOG_DIR" /var/lib/columnstore /etc/columnstore
}

# CMAPI's configuration on the volume: container dispatcher, no CMAPI failover, the key
configure_cmapi() {
	if [ -z "$CMAPI_KEY" ]; then
		log "no CMAPI_API_KEY nor root password in the environment: CMAPI takes the first key it receives"
	fi
	CMAPI_KEY="$CMAPI_KEY" gosu mysql "$CMAPI_DIR/python/bin/python3" - "$CMAPI_CONF" <<'PY'
import configparser, os, sys
path = sys.argv[1]
cfg = configparser.ConfigParser()
cfg.read(path)
def put(section, key, value):
    if not cfg.has_section(section):
        cfg.add_section(section)
    cfg[section][key] = value
# cherrypy reads the values as python literals: strings quoted
put('Dispatcher', 'name', "'container'")
put('Dispatcher', 'path', "''")
put('application', 'auto_failover', 'False')
key = os.environ.get('CMAPI_KEY', '')
if key:
    put('Authentication', 'x-api-key', repr(key))
with open(path, 'w') as f:
    cfg.write(f)
PY
}

# ColumnStore sizes its memory (TotalUmMemory, the block cache NumBlocksPct) in percent of
# the host's unless SystemConfig/CGroup names a cgroup: in a container it then took a
# share of the host's 188 GB within an 8 GB limit and the OOM killer killed the server
# (#2018). "." is the container's own cgroup, its namespace's root:
# /sys/fs/cgroup/./memory.max (v2), /sys/fs/cgroup/memory/./memory.limit_in_bytes (v1).
# No limit ("max") and ColumnStore falls back to the host, as before. A CGroup already set
# is kept.
configure_memory() {
	local limit=""
	if [ -r /sys/fs/cgroup/memory.max ]; then
		limit="$(cat /sys/fs/cgroup/memory.max)"
	elif [ -r /sys/fs/cgroup/memory/memory.limit_in_bytes ]; then
		limit="$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes)"
	else
		log "no cgroup memory limit file: ColumnStore sizes its memory from the host"
		return 0
	fi
	local current
	current="$(/usr/bin/mcsGetConfig SystemConfig CGroup 2>/dev/null || true)"
	if [ -n "$current" ] && [ "$current" != "just_no_group_use_local" ]; then
		log "ColumnStore memory from cgroup $current (set already)"
		return 0
	fi
	if gosu mysql /usr/bin/mcsSetConfig SystemConfig CGroup . ; then
		log "ColumnStore memory from the container's cgroup (limit $limit)"
	else
		log "could not set SystemConfig/CGroup: ColumnStore sizes its memory from the host"
	fi
}

# ColumnStore counts its cores in the cgroup SystemConfig/CGroup names (configure_memory sets
# "."): /sys/fs/cgroup/<CGroup>/cpuset.cpus on cgroup v2. A container's own cgroup leaves that
# file empty (only cpuset.cpus.effective is filled), which ColumnStore counts as ONE core:
# PrimProc then sizes its thread pool to 2 * 1 threads (log: "FairThreadPool started 2
# thread/-s") and a 16-core server scanned with 2 (a test child, 03/12: every ColumnStore query
# at about 2 cores whatever the other thread settings). PrimitiveServers/NumCores overrides the
# count (primproc.cpp): set to the container's CPU quota (cpu.max), or to the cores it may run
# on (cpuset.cpus.effective) without a quota. Only when ColumnStore would miscount, only when
# NumCores is not set already (a value set by hand is the client's, F1), logged as the command
# that reproduces it (F11).
configure_cores() {
	local cg="${CS_CGROUP_ROOT:-/sys/fs/cgroup}"
	[ -r $cg/cgroup.controllers ] || return 0 # cgroup v1: cpuset.cpus is filled
	local group cpus
	group="$(mcsGetConfig SystemConfig CGroup 2>/dev/null || true)"
	if [ -z "$group" ] || [ "$group" = "just_no_group_use_local" ]; then
		return 0 # no group: ColumnStore counts the cores of /proc
	fi
	cpus="$(cat "$cg/$group/cpuset.cpus" 2>/dev/null || true)"
	[ -z "$cpus" ] || return 0 # a cpuset set: ColumnStore counts it right
	if [ -n "$(mcsGetConfig PrimitiveServers NumCores 2>/dev/null || true)" ]; then
		log "Columnstore.xml PrimitiveServers/NumCores kept (set already)"
		return 0
	fi
	local n="" quota period
	read -r quota period _ <"$cg/cpu.max" 2>/dev/null || true
	if [[ "${quota:-}" =~ ^[0-9]+$ && "${period:-}" =~ ^[0-9]+$ && "$period" -gt 0 ]]; then
		n=$(((quota + period - 1) / period))
	else
		n="$(nproc 2>/dev/null || true)"
	fi
	[[ "$n" =~ ^[0-9]+$ && "$n" -gt 0 ]] || { log "PrimitiveServers/NumCores not set: no CPU quota nor core count"; return 0; }
	if gosu mysql /usr/bin/mcsSetConfig PrimitiveServers NumCores "$n"; then
		log "Columnstore.xml PrimitiveServers/NumCores = $n (cgroup v2 cpuset.cpus empty: ColumnStore would count 1 core): mcsSetConfig PrimitiveServers NumCores $n"
	else
		log "could not set PrimitiveServers/NumCores"
	fi
}

# The Columnstore.xml settings replication-manager's configurator renders (the enginemcs
# ruleset of the moduleset, file /etc/mysql/columnstore/Columnstore.settings): one
# "<Section> <Key> <Value>" per line, today the memory of the columnstore share of
# prov-db-memory-shared-pct (DBBC NumBlocksPct, HashJoin TotalUmMemory, absolute values in
# MB), so that ColumnStore, InnoDB and DuckDB share the container without an OOM.
# Columnstore.xml itself is not a rendered file: CMAPI owns it (its nodes, its dbroots,
# rewritten on every node by each node add), so the rendered values are set into it at each
# start, before the processes read it. A value 0 keeps ColumnStore's own; no file (a server
# without the mcs tag, or an older replication-manager), nothing changes.
CS_SETTINGS=/etc/mysql/columnstore/Columnstore.settings
CS_THREADS=/docker-entrypoint-initdb.d/columnstore_threads.settings
# what replication-manager set from it, on the ColumnStore volume (Columnstore.xml's lifetime)
CS_THREADS_MARK="${CS_THREADS_MARK:-/var/lib/columnstore/local/replication-manager.threads}"
apply_settings() {
	# replication-manager's own settings (prov-db-columnstore-threads: the threads for the server's
	# cores; prov-db-columnstore-disk-aggregation and -disk-join: temporary files on the volume):
	# set and recorded on the ColumnStore volume; a key no longer in the file (its switch off) is
	# removed when it still holds replication-manager's value; then the moduleset's settings,
	# which may override them
	if [ -r "$CS_THREADS_MARK" ]; then
		remove_repman_threads
	fi
	if [ -r "$CS_THREADS" ]; then
		apply_settings_file "$CS_THREADS"
		record_repman_threads
	fi
	[ -r "$CS_SETTINGS" ] && apply_settings_file "$CS_SETTINGS"
	make_temp_dir
	return 0
}

# record_repman_threads lists in $CS_THREADS_MARK the keys and values replication-manager set from
# $CS_THREADS: what it may remove later, never more.
record_repman_threads() {
	local section key value
	mkdir -p "$(dirname "$CS_THREADS_MARK")"
	while read -r section key value _; do
		case "$section" in '' | '#'*) continue ;; esac
		[[ "$section" =~ ^[A-Za-z0-9_]+$ && "$key" =~ ^[A-Za-z0-9_]+$ && "${value:-}" =~ ^[A-Za-z0-9%._/-]+$ ]] || continue
		echo "$section $key $value"
	done <"$CS_THREADS" >"$CS_THREADS_MARK.tmp" && mv "$CS_THREADS_MARK.tmp" "$CS_THREADS_MARK"
}

# remove_repman_threads removes from Columnstore.xml each key of $CS_THREADS_MARK that still holds
# replication-manager's value (a value changed since is the client's: kept, F1), each removal
# logged as the command that reproduces it (F11); the record is then deleted.
remove_repman_threads() {
	local section key value cur
	while read -r section key value _; do
		[[ "$section" =~ ^[A-Za-z0-9_]+$ && "$key" =~ ^[A-Za-z0-9_]+$ && "${value:-}" =~ ^[A-Za-z0-9%._/-]+$ ]] || continue
		# still in replication-manager's file: set again just after
		if [ -r "$CS_THREADS" ] && grep -q "^$section $key " "$CS_THREADS"; then
			continue
		fi
		cur="$(mcsGetConfig "$section" "$key" 2>/dev/null)"
		if [ "$cur" != "$value" ]; then
			log "Columnstore.xml $section/$key kept: $cur is not the value replication-manager set ($value)"
			continue
		fi
		if gosu mysql /usr/bin/mcsSetConfig -x "$section" "$key" "$value"; then
			log "Columnstore.xml $section/$key removed (replication-manager's $value, its switch off): mcsSetConfig -x $section $key $value"
		else
			log "could not remove Columnstore.xml $section/$key"
		fi
	done <"$CS_THREADS_MARK"
	rm -f "$CS_THREADS_MARK"
}

apply_settings_file() {
	local section key value
	while read -r section key value _; do
		case "$section" in
			'' | '#'*) continue ;;
		esac
		# names and values only: nothing of the file reaches a shell
		if ! [[ "$section" =~ ^[A-Za-z0-9_]+$ && "$key" =~ ^[A-Za-z0-9_]+$ && "${value:-}" =~ ^[A-Za-z0-9%._/-]+$ ]]; then
			log "Columnstore.settings: line ignored ($section $key)"
			continue
		fi
		if [[ "$value" =~ ^0+[A-Za-z%]?$ ]]; then
			continue
		fi
		if gosu mysql /usr/bin/mcsSetConfig "$section" "$key" "$value"; then
			log "Columnstore.xml $section/$key = $value (replication-manager configurator)"
		else
			log "could not set Columnstore.xml $section/$key"
		fi
	done <"$1"
}

# CMAPI reverse-resolves every node name (gethostbyaddr: the primary detection, the
# status, the node add) and OpenSVC's cluster DNS answers forward lookups only: each
# container keeps a block of /etc/hosts with its own name and every node of
# Columnstore.xml, resolved forward through the DNS, refreshed in the background (a node
# added later, an address that changed). Without it the primary did not recognise
# itself, started as a secondary (DBRM_Worker2) and never started controllernode.
HOSTS_BEGIN="# columnstore nodes (columnstore-entrypoint.sh)"
HOSTS_END="# end columnstore nodes"
sync_hosts() {
	local names name ip block="" self self_ip
	# the node itself: its own interface address, the DNS does not know a service that
	# is still starting (the node then did not recognise itself as the primary)
	self="$(hostname -f 2>/dev/null || hostname)"
	self_ip="$(ip -4 -o addr show scope global 2>/dev/null | awk '{split($4, a, "/"); print a[1]; exit}' || true)"
	names="$( { grep -oE '<(Node|ModuleHostName[0-9-]+|IPAddr)>[^<]+' /etc/columnstore/Columnstore.xml 2>/dev/null | sed 's/^<[^>]*>//'; } | sort -u || true)"
	# the block out first: its stale entries would answer before the DNS
	# (/etc/hosts is a bind mount: rewritten in place, never replaced)
	if grep -qxF "$HOSTS_BEGIN" /etc/hosts; then
		sed "/^$HOSTS_BEGIN\$/,/^$HOSTS_END\$/d" /etc/hosts >/tmp/hosts.columnstore
		cat /tmp/hosts.columnstore >/etc/hosts
	fi
	if [ -n "$self_ip" ]; then
		block="$self_ip $self"$'\n'
	fi
	for name in $names; do
		case "$name" in
			localhost | 127.* | ::1 | "$self") continue ;;
		esac
		# an IP address needs no entry
		if [[ "$name" =~ ^[0-9.]+$ ]]; then
			continue
		fi
		ip="$(getent ahostsv4 "$name" 2>/dev/null | awk 'NR==1{print $1}' || true)"
		if [ -n "$ip" ]; then
			block="$block$ip $name"$'\n'
		fi
	done
	printf '%s\n%s%s\n' "$HOSTS_BEGIN" "$block" "$HOSTS_END" >>/etc/hosts
}

sync_hosts_loop() {
	while true; do
		sleep 30
		sync_hosts || log "could not refresh the /etc/hosts block of the cluster's nodes"
		bound_logs
	done
}

# the node's name in the cluster: its hostname, the OpenSVC service name, which moves
# with it (the UM's own local PM is db1.<cluster>.svc.<clustername>, a PM app its own).
# A fresh Columnstore.xml says 127.0.0.1, which CMAPI resolves to the container's IP:
# adding the node by name then counted it twice and the transaction failed. CMAPI's own
# rename (node_manipulation._replace_localhost, what its add_node does) runs on a fresh
# config; a config already holding a name is left alone.
name_node() {
	local name i out
	name="$(hostname -f 2>/dev/null || hostname)"
	# the service name may not resolve in the first seconds of the container (OpenSVC
	# registers it while the service starts): retried, bounded
	for i in $(seq 1 30); do
		if out="$(cd "$CMAPI_DIR" && NODE_NAME="$name" gosu mysql env PYTHONPATH="$CMAPI_DIR/deps:$CMAPI_DIR" \
			"$CMAPI_DIR/python/bin/python3" - 2>&1 <<'PY'
import os
from cmapi_server.node_manipulation import _replace_localhost
from mcs_node_control.models.node_config import NodeConfig
path = '/etc/columnstore/Columnstore.xml'
nc = NodeConfig()
root = nc.get_current_config_root(path, upgrade=False)
if _replace_localhost(root, os.environ['NODE_NAME']):
    nc.write_config(root, filename=path)
    print('named ' + os.environ['NODE_NAME'])
PY
		)"; then
			[ -n "$out" ] && log "${out##*$'\n'}"
			return 0
		fi
		sleep 2
	done
	log "could not name the node $name, it stays 127.0.0.1 (a single node): ${out##*$'\n'}"
}

cmapi_pid=""
start_cmapi() {
	log "starting CMAPI"
	(cd "$CMAPI_DIR" && exec gosu mysql env PYTHONPATH="$CMAPI_DIR/deps" \
		"$CMAPI_DIR/python/bin/python3" -m cmapi_server >>"$CS_LOG_DIR/cmapi_server.out" 2>&1) &
	cmapi_pid=$!
	wait_port 8640 CMAPI
}

start_node() {
	local i out
	for i in $(seq 1 30); do
		if out="$(cmapi PUT node/start)" && echo "$out" | grep -q timestamp; then
			log "node started by CMAPI"
			return 0
		fi
		log "CMAPI node/start not done yet: ${out:0:200}"
		sleep 5
	done
	log "CMAPI could not start the node"
	return 1
}

# The live processes of a ColumnStore program, by the name of its executable, never a zombie.
# CMAPI never waits for the processes it spawns: DMLProc and DDLProc fork their main process and
# the first one stays a zombie ("[DMLProc] <defunct>") that pgrep -x counts as running; a stop
# then waited 900 s on it, the container was killed before the BRM save (a test cluster, 2026-12-01).
# Not pgrep either for WriteEngineServer: a process name is 15 characters, pgrep -x never matched
# it.
proc_pids() {
	ps -eo pid=,stat=,args= 2>/dev/null | awk -v n="$1" '$2 !~ /^Z/ { k = split($3, a, "/"); if (a[k] == n) print $1 }'
}
proc_alive() {
	[ -n "$(proc_pids "$1")" ]
}

# CMAPI 23.10's container dispatcher starts PrimProc right after controllernode (no delay in its
# process table): when controllernode is slower to listen on 8616, PrimProc cannot mark the system
# ready ("SessionManager::setSystemState() failed (network)" in its log) and every ColumnStore
# query answers "The system is not yet ready to accept queries" until PrimProc restarts
# (a test cluster, 2026-12-01). Once the DBRM answers, when PrimProc's log of this start (the lines
# after $1) says so, PrimProc is restarted the way CMAPI starts it (as mysql, jemalloc
# preloaded), and DMLProc and DDLProc with it when they run (the primary): their connection to the
# PrimProc they started with is gone, the first UPDATE after it failed ("ExeMgr Error 999").
restart_primproc_if_not_ready() {
	local from="$1" jemalloc p i running=""
	if ! tail -n +"$((from + 1))" "$CS_LOG_DIR/primproc.log" 2>/dev/null | grep -q 'setSystemState() failed'; then
		return 0
	fi
	log "PrimProc started before the DBRM answered, ColumnStore not ready: PrimProc restarted"
	for p in DMLProc DDLProc; do
		if proc_alive "$p"; then
			running="$running $p"
			stop_proc "$p" 30
		fi
	done
	stop_proc PrimProc 10
	jemalloc="$(ldconfig -p 2>/dev/null | awk '/libjemalloc/ {print $NF; exit}')"
	for p in PrimProc $running; do
		gosu mysql env MALLOC_CONF= LD_PRELOAD="$jemalloc" "/usr/bin/$p" >>"$CS_LOG_DIR/$(echo "$p" | tr '[:upper:]' '[:lower:]').log" 2>&1 &
		for i in $(seq 1 30); do
			if proc_alive "$p"; then
				break
			fi
			sleep 1
		done
		if ! proc_alive "$p"; then
			log "$p did not start again"
			return 1
		fi
		# PrimProc ready before DMLProc connects (CMAPI's own delay for it)
		sleep 2
	done
	return 0
}

# CMAPI's dispatcher builds the system catalog (dbbuilder 7) at the first start of a node right
# after it spawns controllernode: when controllernode is slower to listen on 8616, the build fails
# ("BRM Allocate extent error. [BRM error status: network error]", "Build system catalog was not
# successful") and is never tried again; every ColumnStore DDL then answers "CAL0009: Error while
# calling getSysCatDBRoot" (a test cluster, 2026-12-02). Once the DBRM answers, a build whose last
# result in dbbuilder.log is that failure runs again; a catalog that exists is left intact by
# dbbuilder itself.
syscat_last_result() {
	grep -E 'Build system catalog was not successful|System Catalog created|[Ss]ystem catalog appears to exist|catalog was successful' "$CS_LOG_DIR/dbbuilder.log" 2>/dev/null | tail -1
}
build_syscat_if_failed() {
	case "$(syscat_last_result)" in
	*"not successful"*) ;;
	*) return 0 ;;
	esac
	log "the system catalog build failed (the DBRM did not answer yet): dbbuilder 7 run again"
	gosu mysql /usr/bin/dbbuilder 7 >>"$CS_LOG_DIR/dbbuilder.log" 2>&1 || true
	case "$(syscat_last_result)" in
	*"not successful"*)
		log "the system catalog build failed again: see $CS_LOG_DIR/dbbuilder.log"
		return 1
		;;
	esac
	log "system catalog built"
	return 0
}

# fallback when CMAPI does not answer: stop one process with SIGTERM, bounded, then SIGKILL
stop_proc() {
	local name="$1" wait="$2" i
	proc_alive "$name" || return 0
	log "stopping $name"
	# shellcheck disable=SC2046
	kill -TERM $(proc_pids "$name") 2>/dev/null || true
	for i in $(seq 1 "$wait"); do
		proc_alive "$name" || return 0
		sleep 1
	done
	log "$name still running after $wait s, killed"
	# shellcheck disable=SC2046
	kill -KILL $(proc_pids "$name") 2>/dev/null || true
}

# the package's stop order (mariadb-columnstore-stop.sh) and timeouts (its units), then
# the BRM save and the shared memory cleanup of mcs-workernode's ExecStopPost
stop_columnstore_by_hand() {
	local dbrm_timeout worker=""
	dbrm_timeout="$(/usr/bin/mcsGetConfig SystemConfig DBRMTimeout 2>/dev/null || true)"
	# the BRM is saved from a running workernode only: never a save of nothing over the last one
	proc_alive workernode && worker=1
	stop_proc DMLProc 900
	stop_proc DDLProc 2
	stop_proc WriteEngineServer 20
	stop_proc PrimProc 2
	stop_proc controllernode "${dbrm_timeout:-20}"
	stop_proc workernode 750
	if [ -z "$worker" ]; then
		log "no workernode was running: no BRM to save"
	elif gosu mysql /usr/bin/mcs-savebrm.py; then
		log "BRM saved"
	else
		log "mcs-savebrm.py failed: the BRM of this run is not saved"
	fi
	gosu mysql clearShm >/dev/null 2>&1 || true
}

stop_columnstore() {
	local out=""
	if out="$(cmapi PUT node/shutdown)" && echo "$out" | grep -q timestamp && ! proc_alive workernode; then
		log "node stopped by CMAPI (BRM saved)"
	else
		log "CMAPI node/shutdown did not stop the node (${out:0:200}): stopping by hand"
		stop_columnstore_by_hand
	fi
	if [ -n "$cmapi_pid" ]; then
		pkill -TERM -f "python3 -m cmapi_server" 2>/dev/null || true
	fi
}

# A new server joins the cluster of COLUMNSTORE_PRIMARY, which replication-manager sets on
# every server but the primary (#2021): the primary's CMAPI adds it (a dbroot, the
# configuration, the processes restarted on every node). Only a fresh node joins: its
# configuration a cluster of its own, one node and one dbroot; a node already in a
# cluster (the CMAPI primary itself after a switchover of the replication included)
# starts as it is. The primary resolves the joiner's address back to its name (CMAPI's
# get_dbroots): the DNS needs the reverse records. Before the server starts, bounded:
# a node that cannot join fails its start rather than serve a cluster of its own.
fresh_node() {
	local nodes dbroots
	nodes="$(grep -oE '<Node>[^<]+' /etc/columnstore/Columnstore.xml 2>/dev/null | sort -u | wc -l)"
	dbroots="$(/usr/bin/mcsGetConfig SystemConfig DBRootCount 2>/dev/null || echo 0)"
	[ "$nodes" -le 1 ] && [ "$dbroots" = 1 ]
}

# the primary's CMAPI, from this node
cmapi_primary() {
	local method="$1" path="$2" body="$3"
	curl -sk --max-time 600 -X "$method" "https://$COLUMNSTORE_PRIMARY:8640/cmapi/0.4.0/$path" \
		-H "x-api-key: $CMAPI_KEY" -H 'Content-Type: application/json' -d "$body"
}

# Joined is this node's own configuration naming the cluster (no longer a fresh node), not
# the primary listing it: a failed add leaves the node listed there ("Config distribution
# isn't successful", CI 2026-10-14) while its configuration is still its own. A failed add
# is removed before the next try: a node half added is not added again (spike cstry).
join_cluster() {
	local self out i
	self="$(hostname -f 2>/dev/null || hostname)"
	# the primary ready: its server answers once its own ColumnStore runs
	wait_port 3306 "the primary's server" "$COLUMNSTORE_PRIMARY" || true
	for i in $(seq 1 30); do
		out="$(cmapi_primary PUT cluster/node "{\"timeout\": 300, \"node\": \"$self\"}")" || true
		if ! fresh_node; then
			log "added to the cluster of $COLUMNSTORE_PRIMARY"
			return 0
		fi
		log "joining the cluster of $COLUMNSTORE_PRIMARY not done yet: ${out:0:200}"
		cmapi_primary DELETE cluster/node "{\"timeout\": 300, \"node\": \"$self\"}" >/dev/null || true
		sleep 20
	done
	log "could not join the cluster of $COLUMNSTORE_PRIMARY"
	return 1
}

server_pid=""
on_stop() {
	log "stop requested"
	if [ -n "$server_pid" ]; then
		kill -TERM "$server_pid" 2>/dev/null || true
	fi
}

# only when the server is what runs (not for a shell, a client, --version...)
case "${1:-}" in
	mariadbd | mysqld | -*)
		if ! install_from_bundle; then
			# ColumnStore is neither in the image nor in the bundle: the server without it
			# (loose: an unknown option when the library is missing too)
			exec docker-entrypoint.sh "$@" --loose-columnstore=OFF
		fi
		prepare_volume
		configure_cmapi
		configure_memory
		configure_cores
		apply_settings
		bound_logs
		log "starting the node $(hostname -f 2>/dev/null || hostname)"
		sync_hosts || log "could not write the /etc/hosts block of the cluster's nodes"
		name_node
		sync_hosts_loop &
		cs_ok=1
		# PrimProc's log before this start (restart_primproc_if_not_ready)
		primproc_from="$(wc -l <"$CS_LOG_DIR/primproc.log" 2>/dev/null || echo 0)"
		start_cmapi || cs_ok=0
		if [ "$cs_ok" = 1 ]; then
			start_node || cs_ok=0
		fi
		self="$(hostname -f 2>/dev/null || hostname)"
		if [ "$cs_ok" = 1 ] && [ -n "${COLUMNSTORE_PRIMARY:-}" ] && [ "$COLUMNSTORE_PRIMARY" != "$self" ] && fresh_node; then
			wait_port 8640 "the primary's CMAPI" "$COLUMNSTORE_PRIMARY" || true
			join_cluster || exit 1
		fi
		# the DBRM the server needs: controllernode runs on the primary only, local on the
		# UM and remote on a PM (a PM waiting on 127.0.0.1 exited after 180 s)
		if [ "$cs_ok" = 1 ]; then
			wait_port 8616 controllernode "$(/usr/bin/mcsGetConfig DBRM_Controller IPAddr 2>/dev/null || echo 127.0.0.1)" || cs_ok=0
		fi
		if [ "$cs_ok" = 1 ]; then
			restart_primproc_if_not_ready "$primproc_from" || cs_ok=0
		fi
		# the catalog is built on the primary (a PM or UM joining reads the primary's)
		if [ "$cs_ok" = 1 ] && { [ -z "${COLUMNSTORE_PRIMARY:-}" ] || [ "$COLUMNSTORE_PRIMARY" = "$self" ]; }; then
			build_syscat_if_failed || cs_ok=0
		fi
		if [ "$cs_ok" = 0 ]; then
			# our image: no server without ColumnStore, as always
			[ -n "$CS_FROM_BUNDLE" ] || exit 1
			log "ColumnStore did not start: the server starts without it (--loose-columnstore=OFF)"
			stop_columnstore_by_hand
			pkill -TERM -f "python3 -m cmapi_server" 2>/dev/null || true
			set -- "$@" --loose-columnstore=OFF
		fi
		trap on_stop TERM INT
		docker-entrypoint.sh "$@" &
		server_pid=$!
		# wait returns early on a trapped signal: wait again until the server is gone
		rc=0
		while kill -0 "$server_pid" 2>/dev/null; do
			wait "$server_pid" && rc=0 || rc=$?
		done
		log "server stopped (exit $rc)"
		if [ "$cs_ok" = 1 ]; then
			stop_columnstore
		fi
		exit "$rc"
		;;
esac

exec docker-entrypoint.sh "$@"
