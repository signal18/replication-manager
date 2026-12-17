# Proxmox VE orchestrator

For database servers that run as virtual machines on Proxmox VE. The `proxmox`
orchestrator is the on-premise orchestrator (replication-manager reaches each
database host over SSH, exactly as with `onpremise`) plus the machine under
each server: replication-manager can shut down, start, reboot and read the
status of the VM of a database server through the Proxmox VE API, and the
rolling upgrade can reboot each VM, one server after the other, between the
stop of its database and its upgrade.

Everything the on-premise orchestrator does (provision through the SSH
scripts, start, stop, the rolling restart and upgrade, proxies, the jobs) is
unchanged on a `proxmox` cluster.

## Turning it on

The orchestrator is opt-in: it must be listed in `prov-orchestrator-enable`
and chosen per cluster in `prov-orchestrator`. Turning it off is
`prov-orchestrator = "onpremise"`: the services keep running as they are.

```toml
[DEFAULT]
prov-orchestrator-enable = "onpremise,local,proxmox"

[cluster1]
prov-orchestrator = "proxmox"
onpremise-ssh = true                       # the guest access, as on-premise
proxmox-api-url = "https://pve.example:8006"
proxmox-api-token = "repman@pve!rolling=<secret>"
prov-db-host-vmids = "db1=pve1/101,db2=pve1/102,db3=pve2/103"
prov-db-rolling-upgrade-host = true
prov-db-host-upgrade-script = "/etc/replication-manager/host-upgrade.sh"
prov-db-host-reboot-timeout = 900
```

## Settings

| Setting | Default | |
|---|---|---|
| `proxmox-api-url` | | the Proxmox VE API, `https://host:8006` (`/api2/json` is added) |
| `proxmox-api-token` | | an API token, `user@realm!tokenid=secret`. A secret: encrypted in the saved configuration and in the credential stores like the other credentials, never written to a log |
| `proxmox-api-insecure` | `false` | accept the API's certificate without verification: a lab with the self-signed certificate of a fresh install only |
| `prov-db-host-vmids` | | the VM under each database server: `host=node/vmid` pairs, comma separated. `host` is the server's host, `host:port`, or name, as in `db-servers-hosts` |
| `prov-db-rolling-upgrade-host` | `false` | the host step of the rolling upgrade (below) |
| `prov-db-host-upgrade-script` | | a local script run over SSH in the guest before its reboot (the kernel and package upgrade); empty: a reboot only |
| `prov-db-host-reboot-timeout` | `600` | seconds a host action may take; in the rolling upgrade, one bound for the reboot and the return of the VM together (running again and answering on its SSH port) |
| `prov-db-host-template` | | the Proxmox template a server without a VM is cloned from at its provisioning, `node/vmid`; empty: no VM is created (below) |
| `prov-proxy-host-template` | | the same for the proxies (it may name the same template); empty: no VM is created for a proxy, the proxies run on hosts you provide over SSH (below) |
| `prov-db-host-image-url` | a dated Debian 12 `genericcloud` amd64 qcow2 of cloud.debian.org | the cloud image a template that does not exist is built from (Proxmox VE 8.4 or later, below) |
| `prov-db-host-image-checksum` | the SHA-512 Debian publishes for that file | the image's SHA-512, verified by Proxmox at the download; required: an image whose checksum is not verified is never used |

All of them are per cluster, set in the configuration file or in the GUI
(cluster, Configs, Databases, Orchestrator VM, shown when the cluster's
orchestrator is `proxmox`) or the settings API. A value set in a file under
`/etc` cannot be changed by the API.

### The API token

Create a token for a dedicated user in the Proxmox VE GUI (Datacenter,
Permissions, API Tokens) and give it the `VM.PowerMgmt` and `VM.Audit`
privileges on the VMs of the database servers (a role with these two
privileges on `/vms/<vmid>` or a pool holding them). Without
`prov-db-host-template` nothing else is used: replication-manager does not
create, change or delete a VM.

To let it create the VMs (below), the role also needs, on `/` or on the pool
and storages it uses: `VM.Allocate`, `VM.Clone`, `VM.Config.Disk`,
`VM.Config.CPU`, `VM.Config.Memory`, `VM.Config.Network`,
`VM.Config.Cloudinit`, `VM.Config.Options`, `Datastore.AllocateSpace`,
`Datastore.Audit`, `Sys.Audit`; and `SDN.Use` and `SDN.Audit` on
`/sdn/zones/<zone>` (the zone of the VNet).

To let it build a missing template from the image (below), also:
`Datastore.AllocateTemplate` on the storage the image is downloaded into
(and `Datastore.Allocate` there, to remove the image once the template is
built; without it the file stays and the next build downloads beside it),
`Sys.Modify` on `/` (or `Sys.AccessNetwork` on the node: the download probes
the node's network), and `VM.Config.HWType` (the template's serial console
and SCSI controller).

## The VM of a server

In the GUI, on a `proxmox` cluster, the menu of each database server
(Provision) has:

- **Host (VM) Status**: the node, the vmid, the state (`running`, `stopped`,
  `paused`) and the uptime of the VM, and the host action running on it;
- **Reboot Host (VM)**: a clean reboot (the guest shuts down, then starts); a
  stopped VM is started;
- **Shutdown Host (VM)**: a clean shutdown (ACPI or the guest agent). The hard
  stop of the API is never used;
- **Start Host (VM)**.

The database inside the VM goes down with it, so a shutdown or a reboot is
refused (`409`, with the reason) while the database on the VM runs, unless
the server is in maintenance, and always on the running master: stop the
database or switch over first, or use the rolling upgrade, which stops each
database itself. A start is never refused. One host action runs at a time per
server.

API (each needs the grants named, like the database start and stop):

| Method and path | Grant |
|---|---|
| `POST /api/clusters/{cluster}/servers/{server}/actions/host-stop` | `db-stop` |
| `POST /api/clusters/{cluster}/servers/{server}/actions/host-start` | `db-start` |
| `POST /api/clusters/{cluster}/servers/{server}/actions/host-reboot` | `db-start` and `db-stop` |
| `GET /api/clusters/{cluster}/servers/{server}/host-status` | `db-show-status` |

The actions answer `202` and run in the background; their result is in the
orchestrator log. Another orchestrator answers `501`. Each action is logged
with the `pvesh` command that reproduces it, for example
`pvesh create /nodes/pve1/qemu/101/status/reboot`.

## The rolling upgrade with the host step

With `prov-db-rolling-upgrade-host = true`, the rolling upgrade (GUI, API,
CLI) runs for each server, the replicas first, then the old master after a
switchover:

1. maintenance on, wait for a running binlog backup;
2. the clean stop of the database (as on-premise);
3. **the host step**: `prov-db-host-upgrade-script` in the guest over SSH,
   then the reboot of the VM through the API, then a wait for the VM to be
   `running` **on a new boot** (its uptime restarted: an old guest still up
   before the reboot begins is not taken for a rebooted one) and its SSH
   port to answer; the reboot and the wait share one
   `prov-db-host-reboot-timeout`;
4. `onpremise-ssh-upgrade-db-script` (the database packages and the upgrade
   tool, as on-premise), the wait for the database and its replication;
5. maintenance off.

A failed upgrade script, a refused reboot or a VM that is not back in time
stops the rolling upgrade at that server, as any failed step; the error names
the VM (`node/vmid`) and says it may be stopped or mid-reboot: check it in
Proxmox, then run the rolling upgrade again. A server
without a VM in `prov-db-host-vmids` is upgraded without the host step.

Two configuration warnings tell when the host step is on but has no effect:
`WARN0350` (the cluster's orchestrator does not drive the hosts) and
`WARN0351` (servers without a VM in `prov-db-host-vmids`, named).

The VM counts as back only once Proxmox reports a new boot (its uptime
restarted). On a setup where the uptime would not restart after an API
reboot, the step fails at the timeout with "has not rebooted yet": the
database is never upgraded on a guest that did not reboot. A status refused
by Proxmox (the token, a privilege, no such VM) stops the step at once.

## Creating the VMs of the database servers

With `prov-db-host-template` set, the provisioning of a database server that
has no VM in `prov-db-host-vmids` creates it first, then installs the
database in it over SSH exactly as the on-premise orchestrator does. The
network is the Proxmox SDN, the way the OpenSVC orchestrator uses its CNI
network: Proxmox gives the VM its address and publishes its name in DNS, and
replication-manager reaches every server by name.

### What the operator prepares, once per Proxmox

1. **The template** (after the SDN network of step 3 exists). A VM made from a Debian cloud image (we use the official
   Debian 12 `genericcloud` qcow2), converted to a template, with a
   cloud-init drive. We put the cloud-init drive on SCSI (`scsi1`), which
   is what was tested with this image; the IDE drive Proxmox proposes by
   default was not.

   The on-premise provisioning configures and initialises the database the
   host already has (it does not install it), and downloads its bootstrap
   with `wget`, which the `genericcloud` image lacks. Add both to the image
   once, before the import, with the database service disabled (the
   bootstrap starts it after writing its configuration), for example with
   `virt-customize` from the `libguestfs-tools` package:

   ```sh
   virt-customize -a debian-12-genericcloud-amd64.qcow2 \
     --install wget,mariadb-server \
     --run-command 'systemctl disable mariadb; rm /etc/mysql/my.cnf'
   ```

   Remove the distribution's `/etc/mysql/my.cnf`: the bootstrap never
   replaces a `my.cnf` it did not write (it keeps it and leaves its own as
   `my.cnf.new`), and Debian's binds the database to 127.0.0.1.

   Or boot a VM from the image once, install them (and remove `my.cnf`
   likewise), then clean it before `qm template`: `cloud-init clean --logs`,
   `rm /etc/netplan/50-cloud-init.yaml` and `truncate -s 0 /etc/machine-id`.
   Without the last two the clones never get an address: the netplan file
   binds the network to the first VM's MAC address, and without
   `/etc/machine-id` (which the Debian 12 cloud-init's `clean --machine-id`
   deletes instead of emptying) systemd-networkd cannot start its DHCP client
   ("Failed to configure DHCPv4 client: No such file or directory").

   Its network card is on the VNet the VMs use (below): Proxmox checks
   `SDN.Use` on the template's bridge at each clone, so a template on `vmbr0`
   would need that privilege on the host bridge too. The template takes one
   address of the subnet (and a DNS name) for its card, though it never
   starts.

   ```sh
   qm create 9000 --name debian12-db --memory 1024 --cores 1 --cpu host \
     --net0 virtio,bridge=dbnet --scsihw virtio-scsi-single --ostype l26 \
     --serial0 socket --vga serial0 \
     --scsi0 local:0,import-from=/root/debian-12-genericcloud-amd64.qcow2 \
     --scsi1 local:cloudinit --boot order=scsi0
   qm template 9000
   ```

   The template is rarely rebuilt: cloud-init upgrades the Debian packages
   at the first boot of each VM, so a new VM is up to date even from an old
   template (rebuild it at a Debian major release). That first boot takes
   longer and needs the Debian mirrors (or the guest's proxy). The updates
   of the operating system after the creation are the provider's job, for
   example with `prov-db-host-upgrade-script` in the rolling upgrade.

2. **The DNS.** A PowerDNS authoritative server with its HTTP API (the DNS
   server of our own deployments), a zone for the VMs (`db.example.com`), and
   a resolver that answers for that zone to replication-manager and to the
   VMs. The SDN's dnsmasq can be that resolver on the VNet: a file in
   `/etc/dnsmasq.d/<zone>/` with `server=/db.example.com/<PowerDNS address>`,
   `server=<your resolver>`, `no-resolv`, `no-negcache`. Keep the zone's
   negative TTL (the SOA minimum) short, a minute: a name looked up before its
   VM exists is otherwise cached as missing for that long. A zone created
   with `pdnsutil` is served only after PowerDNS refreshes its zone cache
   (`zone-cache-refresh-interval`, 5 minutes) or restarts; one created
   through its API at once. In Proxmox: Datacenter, SDN, Options, DNS, add
   `powerdns` with its URL and API key.

3. **The SDN network.** `apt install dnsmasq` on each node, then
   `systemctl disable --now dnsmasq` (the SDN starts its own instances,
   `dnsmasq@<zone>`). With the Debian 12 dnsmasq package of 2026, those
   instances fail to start with "DBus error: ... not allowed to own the
   service uk.org.thekelleys.dnsmasq.<zone>": its DBus policy allows the
   plain name only. Add a policy that allows the prefix
   (`/etc/dbus-1/system.d/dnsmasq-sdn.conf` with
   `<allow own_prefix="uk.org.thekelleys.dnsmasq"/>` for the users `root`
   and `dnsmasq`), then `systemctl reload dbus`. The directory `/etc/dnsmasq.d/<zone>/`
   must stay readable by the `dnsmasq` user (0755, files 0644): an SDN
   apply run under a restrictive umask creates it 0700, and dnsmasq, which
   drops root after its start, then ignores every DHCP request ("cannot read
   .../ethers: Permission denied").
   A **Simple** zone with IPAM `pve`, DHCP `dnsmasq`, the DNS server above
   and its `dnszone`; a VNet in it; a subnet with its gateway, a DHCP range,
   the DHCP DNS server (the resolver above), SNAT if the VMs reach the
   internet through the node, and a `dnszoneprefix` (`svc`). Apply the SDN.
   On Proxmox VE 8 the SDN gives addresses by DHCP in Simple zones only. A
   Simple zone is a routed network local to each node: with VMs on several
   nodes, or to reach them from replication-manager's host, the routes to
   the subnet are the operator's (a route to the subnet through the node).

### The cluster's settings

```toml
[cluster1]
prov-orchestrator = "proxmox"
proxmox-api-url = "https://pve.example:8006"
proxmox-api-token = "repman@pve!orchestrator=<secret>"
prov-db-host-template = "pve1/9000"
prov-net-cni = true                        # the VM's card on the SDN VNet
prov-net-cni-cluster = "dbnet"             # the VNet
prov-orchestrator-cluster = "svc.db.example.com"   # <dnszoneprefix>.<dnszone>
db-servers-hosts = "db1,db2"               # short names
onpremise-ssh = true
onpremise-ssh-credential = "root:"         # a user, no password: the key
onpremise-ssh-private-key = "/home/repman/.ssh/id_ed25519"
prov-db-cpu-cores = "2"
prov-db-memory = "4G"
prov-db-disk-size = "40G"
prov-db-host-reboot-timeout = 1200         # the first boot with its package upgrade
```

Set them **before adding the servers**: with `prov-net-cni`,
`prov-db-host-template` and `prov-orchestrator-cluster` set, a server named
`db1` in cluster `cluster1` is `db1.cluster1.svc.db.example.com`, the name
Proxmox publishes for its VM. `prov-orchestrator-cluster` must be the
subnet's `dnszoneprefix` followed by the zone's `dnszone`; the creation
checks it. A Proxmox cluster without `prov-db-host-template` keeps its
servers' names.

### What the provisioning does

For each server without a VM (the GUI's or the API's provision of the
cluster or of the server):

1. checks the VNet (an IPAM, DHCP, a DNS and its zone, the domain), the
   template (a template, with a cloud-init drive) and that the server's name
   does not resolve yet (a host that exists is never duplicated);
2. clones the template (`full`, on its node and storage) into the next free
   id, named `db1.cluster1`, and records it in `prov-db-host-vmids` at once;
3. sets its cores, memory, network card on the VNet, `ip=dhcp`, the user
   and repman's SSH public key (the public half of the on-premise key),
   the tags `repman` and `repman-<cluster>`, starts at boot; grows its disk to
   `prov-db-disk-size`;
4. starts it; Proxmox gives the address from the IPAM and publishes the
   name; repman reads the address from the IPAM, waits for SSH, for
   cloud-init to finish (the package upgrade among it) and for the name to
   resolve to the address;
5. installs the database over SSH, as on-premise.

Steps 2 to 4 are bounded together by `prov-db-host-reboot-timeout` (600
seconds by default): raise it if the first boot with its package upgrade
takes longer. Each step is logged in the orchestrator log with the `pvesh`
command that reproduces it. A VM whose creation fails half-way stays,
recorded and tagged (the tag is its first change after the clone): the
unprovisioning removes it. A new provisioning does not finish a half-made
VM (the server has its VM in `prov-db-host-vmids`, nothing is created): after
a failed creation, unprovision the server first, then provision it again. An
entry whose VM no longer exists in Proxmox (an unprovisioning whose
configuration save did not land before replication-manager stopped) is
dropped at the next provisioning and a VM created. The VM is looked up on
the node of its entry: a recorded VM must stay on that node (a VM migrated
to another node would look gone there and get a second VM). A subnet without a free
address makes the start fail, with Proxmox's message.

The unprovisioning of the server (or the cluster) destroys its VM only if it
carries the tag `repman-<cluster>`: a clean shutdown, a power-off if the
guest does not stop within two minutes, then the deletion with its disks.
Proxmox releases its address and its DNS records with it. A provisioning asked
again right after an unprovisioning may be refused for the record's TTL
("already resolves to ..."): resolvers still hold the removed name for that
long (60 seconds with the TTL of the Proxmox DNS entry), and a name that
resolves is never given a second VM. A VM the operator
created and named in `prov-db-host-vmids` is never destroyed.

Turning it off: empty `prov-db-host-template`. The VMs already created stay,
with their entries.

### The template built from a cloud image

When `prov-db-host-template` (or `prov-proxy-host-template`) names a VM that
does not exist, the first provisioning builds it, through the Proxmox API
only (no shell on the node), on the template's node:

1. Proxmox downloads `prov-db-host-image-url` into a storage of the node with
   the content type **import** (turn it on, once, on a directory storage:
   Datacenter, Storage, `local`, Content: Import) and verifies its SHA-512
   against `prov-db-host-image-checksum` before keeping it. A file that does
   not match is removed by Proxmox and nothing is created: the provisioning
   stops with the download task's message.
2. A VM is created at the template's id, named `repman-template-<vmid>`, tagged
   `repman-template`: its disk imported from the image on a storage of disk
   images (the import storage itself if it holds images, otherwise the one
   with the most free space), a cloud-init drive, its card on the VNet, a
   serial console.
3. It is converted into a template and the downloaded image is removed.

Every later VM is cloned from it: the image is downloaded once per template.
A build interrupted before the conversion is finished by the next
provisioning. **Proxmox VE 8.4 or later** is needed (a disk image in an
import storage); an older Proxmox refuses with the reason, and the template
is made by hand as above. Raise `prov-orchestrator-script-timeout` if the
download is slow: it bounds the build and the first VM's creation together.

The default image is a dated Debian 12 `genericcloud` build and the SHA-512
Debian publishes for that file, pinned in the release; set both settings
together to use another image (a mirror of yours needs a URL Proxmox can
download without credentials).

The image has none of the packages the on-premise bootstraps need: in each
new VM, once it answers, replication-manager installs over SSH what is
missing: `wget`; `mariadb-server` for a database server (its service
disabled, the distribution's `my.cnf` removed, as in the recipe above);
`proxysql` (from ProxySQL's signed apt repository, 2.7 series) for a
ProxySQL proxy (`haproxy` is ready for the day HAProxy proxies get VMs). A template that has them gets nothing installed. The log of the
installation is `/var/log/repman-guest-packages.log` in the guest.

### VMs for the proxies

With `prov-proxy-host-template` set (it may be the database template), the
provisioning of a ProxySQL proxy creates its VM first, exactly as
for a database server (the same checks, record, tag and waits, sized by
`prov-proxy-cpu-cores`, `prov-proxy-memory` and `prov-proxy-disk-size`), then
runs the on-premise installation of the proxy over SSH; its unprovisioning
destroys the VM, only if it carries the cluster's tag. The proxies' VMs are
recorded in `prov-db-host-vmids` beside the servers'. Set it before adding
the proxies: a proxy `prx1` of `cluster1` is then
`prx1.cluster1.svc.db.example.com`, the name Proxmox publishes for its VM.

Empty (the default), a proxy keeps today's behaviour: it runs on a host you
provide, reached over SSH by the name you gave it. HAProxy proxies do not get
a VM yet (the on-premise installation has no HAProxy bootstrap script), nor do
the other proxy types.

A provisioning, on a created VM or on your host, resets ProxySQL to the
configuration replication-manager generates (its data directory is replaced,
as the on-premise bootstrap always did); the servers, users and hostgroups are
pushed again by replication-manager through the admin interface.
