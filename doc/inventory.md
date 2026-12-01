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
- **CDC links** (the change-data-capture links of a cluster's master).

Columns:
- Cluster, Kind, Name, Host, Port
- Engine (database flavor, proxy type, app type, CDC plugin) and Version
- State, in the colours of the cluster dashboard, and a MAINTENANCE pill on a server in maintenance
- CPU, Memory (GB), Disk (GB): the provisioned sizing, converted to GB whatever unit the
  setting is written in, sorted as numbers. It comes from the cluster configuration
  (`prov-db-cpu-cores`, `prov-db-memory`, `prov-db-disk-size`, the `prov-proxy-*` equivalents)
  or of the app's own configuration (`prov-app-*`); empty for a CDC link
- Orchestrator (`prov-orchestrator`) and Node (the agent the object runs on)
- Tags (`prov-db-tags`, `prov-proxy-tags`), on one line; hover to read the whole list

## How to use it
- Click a column header to sort on it, click again to reverse.
- Type in the field under a header to filter that column (the text is searched anywhere in the
  cell, case ignored); the search box above the table searches every column.
- **Columns** shows or hides columns; the choice is kept in your browser.
- Click a row to open the object: a database server or an app opens its own page; a proxy or a
  CDC link opens its cluster's dashboard.
- The table refreshes at the dashboard's refresh interval and pauses with the auto-reload.

## Who sees what
The Inventory lists the clusters of the cluster list: those where you have an account. No grant
is needed beyond that, and no credential is ever part of a row. A cluster-scoped API token sees
no row, as on the cluster list.

API: `GET /api/global/inventory` (see the Swagger page).
