# Inventory grid (TanStack Table)

The **Inventory** tab of the instance view (#1843) lists every monitored object of the clusters
the user can see. It is the first page of the dashboard built on the TanStack grid model that
#1843 moves the tables to: sorting, a filter per column, a global search, column visibility and
pagination, all from `@tanstack/react-table` v8.

## Data source

`GET /api/global/inventory` (`server/api_global_inventory.go`), one flat array of
`cluster.InventoryItem` (`cluster/cluster_inventory.go`).

Why a new endpoint: the cluster list (`/api/clusters`, `GetCompactJson`) empties `servers`,
`proxies` and `apps` and keeps only a few config keys, so building the inventory from what the
dashboard already loads would take three requests per cluster (`topology/servers`,
`topology/proxies`, `apps`) plus the full cluster for the sizing, every refresh. One read-only
endpoint returns the flat list instead.

- **Visibility**: the cluster list's. The handler walks `repman.sortedClusters()` and keeps a
  cluster when `IsValidClusterACL` passes for the request; the path is in the public read
  switch of `IsURLPassACL` (`cluster/cluster_acl.go`), like `/api/clusters`: any user of a
  cluster sees its rows, as its page already shows them. A cluster-scoped API token is skipped
  without a security event (the endpoint is polled), so it sees no row, as on the cluster list.
- **Rows**: `Cluster.GetInventory()` reads the database servers and the CDC links through the
  `Monitor` interface (`cluster/monitor.go`), the proxies through `DatabaseProxy`, the apps
  under their lock (`App.inventoryItem`). Only identity, state and sizing fields: no credential
  (the Go test checks that the proxy and app passwords never appear).
- **Sizing**: `prov-db-cpu-cores` / `prov-db-memory` / `prov-db-disk-size` for a database, the
  `prov-proxy-*` keys for a proxy, the app's own `prov-app-*`. Parsed with the configuration's unit
  parser (`config.ParseUnitMeasurementToInt`: a bare memory is MB, a bare disk GB, `4G`, `1T`
  converted) and sent as numbers, `cpuCores`, `memoryGb` and `diskGb` (GB, two decimals), so one
  unit per column and a numeric sort. 0 when unset or unreadable (shown empty). A CDC link is not
  provisioned here: 0.
- **Node**: the working agent when the object reports one, else its placement agent.

## Page

`share/dashboard_react/src/Pages/Inventory/index.jsx`, mounted by `Pages/Home` as the global
tab `Inventory` (between Dashboard and Resources).

- Fetch: its own interval on the dashboard's `refreshInterval` (10 s when unset), skipped while
  `isAutoReloadPaused()`, like the Resources tab.
- Table: `useReactTable` with `getCoreRowModel`, `getSortedRowModel`, `getFilteredRowModel`,
  `getPaginationRowModel`. One filter function (`textFilter`, case-insensitive "contains") is the
  default column filter and the global filter.
- Column visibility: persisted in `localStorage` under `inventoryColumnVisibility`, every read
  and write in try/catch (a private window keeps the defaults).
- Look: the DataTable stylesheet (`components/DataTable/styles.module.scss`), the state pill of
  the dashboard (`components/ServerStatus`), `TagPill` for the kind, Chakra theme variables,
  so light and dark follow the other pages. The pagination controls are DataTable's, exported as
  `DataTablePagination` for any page that builds its own TanStack table.
- Virtualisation: not used (no virtualiser in the dependencies); pagination at 25 to 250 rows a
  page keeps a large fleet fast.
- One line per row, as the servers table: cells do not wrap; the tags are cut with an ellipsis
  and shown whole in a tooltip (the column filter still matches the full list).
- Row click: a database opens `/clusters/{cluster}/{id}`, an app `/clusters/{cluster}/apps/{id}`;
  a proxy and a CDC link have no page of their own and open their cluster's dashboard.

## Adding a column

1. If the value is not in the row yet, add the field to `InventoryItem` and fill it in
   `GetInventory` (per kind) from a field the per-cluster API already exposes; never a secret.
   Extend `TestGlobalInventory`, then regenerate Swagger
   (`GOFLAGS="-tags=server" swag init -g server/http.go --parseDependency --parseInternal -o docs`).
2. Add a `columnHelper.accessor('<field>', { header: '<Title>' })` to the `columns` of
   `Pages/Inventory/index.jsx` (a `cell` for a pill or an icon, `sortingFn: 'alphanumeric'` for a
   number kept as a string). Filtering, global search and the Columns menu pick it up.
3. Update this page and the user note `doc/inventory.md`.
