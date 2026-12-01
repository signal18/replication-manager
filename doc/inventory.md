# Inventory

## What it solves
On an instance that monitors many clusters, finding one database, proxy or app means opening
the clusters one after the other. The **Inventory** tab lists every monitored object of every
cluster you can see in one table, to sort, filter and search.

## Where to find it
Open the web dashboard on the instance view (the cluster list) and choose the **Inventory** tab,
between **Dashboard** and **Resources**.

## What you will see
One row per monitored object:
- **database** servers,
- **proxy** servers (ProxySQL, MaxScale, HAProxy, ...),
- **apps**,
- **CDC links** (the change-data-capture links of a cluster's master),
- **agents**: the orchestrator's nodes the clusters run on (the Monitoring > Nodes list), one row
  per host, its Cluster column listing the clusters it serves, with its OS and kernel (in Engine /
  OS), cores, memory, version and status; an agent reports no disk. Shown for the clusters where
  you hold `cluster-show-agents`, under the Local filter. A click on an agent opens nothing (it has
  no page of its own),
- on a Cloud18 instance, one row per cluster of the **Clusters Peer** list (kind
  `cluster (peer)`) and of the **Clusters For Sale** list (kind `cluster (for sale)`): a peer
  gives no detail of its servers, so these rows carry the cluster-level data those tabs show.

Columns:
- Cluster, Kind, Name, Host, Port
- Topology: the cluster's topology (master-slave, multi-master, galera, ...)
- Engine (database flavor, proxy type, app type, CDC plugin) and Version
- State, in the colours of the cluster dashboard, and a MAINTENANCE pill on a server in maintenance
- CPU, Memory (GB), Disk (GB): the provisioned sizing, converted to GB whatever unit the
  setting is written in, sorted as numbers. It comes from the cluster configuration
  (`prov-db-cpu-cores`, `prov-db-memory`, `prov-db-disk-size`, the `prov-proxy-*` equivalents)
  or of the app's own configuration (`prov-app-*`); empty for a CDC link
- Orchestrator (`prov-orchestrator`) and Node (the agent the object runs on)
- Partner and Zone: for a peer or for-sale cluster, as the For Sale tab shows them
- Tags (`prov-db-tags`, `prov-proxy-tags`), on one line; hover to read the whole list
- URI: the replication-manager instance the object belongs to (this instance for a local
  object, the peer's for a peer cluster; none for a for-sale offer, whose tab does not show the
  offering instance either)

For a peer cluster the state is its health (UP, BLOCKER, DOWN, as in the Peer tab), for a
for-sale offer whether it is provisioned; the sizing is the plan's (`prov-db-*`).

## How to use it
- Click a column header to sort on it, click again to reverse.
- Type in the field under a header to filter that column (the text is searched anywhere in the
  cell, case ignored); the search box above the table searches every column.
- **Columns** shows or hides columns; the choice is kept in your browser.
- **Local / Peer / For sale** chooses where the rows come from (shown when the instance has
  those tabs). Local only by default; your choice is kept in your browser.
- Click a row to open the object: a database server or an app opens its own page; a proxy or a
  CDC link opens its cluster's dashboard; a peer or for-sale cluster opens the Clusters Peer or
  Clusters For Sale tab, where it is entered or subscribed.
- The table refreshes at the dashboard's refresh interval and pauses with the auto-reload.

## Who sees what
The local rows are the clusters of the cluster list: those where you have an account. The peer
and for-sale rows are the lists of the Clusters Peer and Clusters For Sale tabs, as you see them
there. No grant
is needed beyond that, and no credential is ever part of a row. A cluster-scoped API token sees
no row, as on the cluster list.

API: `GET /api/global/inventory` (see the Swagger page).
