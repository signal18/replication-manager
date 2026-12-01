# DataGrid: the shared TanStack grid

`share/dashboard_react/src/components/DataGrid/index.jsx` is the dashboard's grid on the
TanStack model of #1843. It was built for the Inventory tab (INVENTORY_GRID.md), then
extracted so every long list uses the same one, not a copy per page (T2).

## What it gives

- Sorting on a header click (`enableSortingRemoval: false`), arrows as DataTable.
- A filter per column (a row of pill inputs under the headers, on accessor columns only) and a
  global search box (`SearchBox`), one case-insensitive "contains" match (`textFilter`). The
  global search reads the string and number columns only (TanStack's default), never a
  column whose value is a React element (an action menu).
- **Columns** menu: show or hide any column with a string header, kept per browser in
  `localStorage[storageKey]` (every read and write in try/catch; no key, no persistence).
- The filter inputs: white text, a light white placeholder and a white cursor on the header's
  blue (`--primary-color`, dark blue in both themes).
- Pagination (25 / 50 / 100 / 250, default 50), DataTable's controls (`DataTablePagination`);
  the page index is not reset by a refresh (`autoResetPageIndex: false`), only by a filter.
- The rounded card of the other lists (`AccordionComponent`, not collapsible) with the
  DataTable stylesheet inside it; light and dark follow the theme variables.
- Optional: row click (`onRowClick`, `rowTitle`), one-line rows (`singleLineRows`), grouping
  (`grouping` + `renderGroupRow(row, colSpan)` for the group's row, its actions included),
  a controlled search (`globalFilter` + `onGlobalFilterChange`, for a page whose search a
  link sets), extra toolbar nodes (`toolbar`), `initialSorting`, `initialColumnVisibility`.

## Columns

Plain TanStack column defs (`createColumnHelper`). Conventions:

- A number sorts as a number: `sortingFn: numericSort` (exported), which parses numeric
  strings too ("1.5", "12") and puts a cell without a number last.
- A row's actions (kill, explain, checksum, analyze...) are a `columnHelper.display` column
  whose `cell` renders the page's existing menu or button from `info.row.original`: no
  sorting, no filter, never in the search.
- Give an `id` to an accessor column whose header is not a plain string.

## Pages on it

| Page | Grid(s) | Row actions kept | Numeric sort |
|---|---|---|---|
| Instance > Inventory | objects | open page / cluster / tab | port, CPU, memory, disk |
| Server > Process list | processes | kill (ProcessMenu) | id, time |
| Server > Slow queries | queries | (toolbar: the page's own) | exec time, rows examined, rows sent |
| Server > Digest queries (PFS or slow log) | digests | EXPLAIN | count, times, rows, plans |
| Server > Tables (the server's list, else the cluster's dictionary from `/schema`) | tables, grouped by schema | per table: checksum, repair, analyze; per schema (group row): checksum, analyze | rows, data, index, % |
| Server > Status | Status Delta, Status InnoDB | - | value |
| Server > Variables | variables | preserve, edit, the page's own actions | - |
| Server > Metadata locks | locks | - | lock time |
| Server > Response time | buckets | - | time, count, total |
| Server > PFS instruments | instruments | - | - |

The page-level controls stay on each page (Toolbar, Include Sleep, checksum/analyze all, the
Variables column switches and diff filters, the PFS filters). The pages' own search inputs are
replaced by the grid's search box; Variables and PFS Instruments keep their search state and
pass it to the grid (`globalFilter`), so a link that opens them on a name still works.

Not on it: the Errors and Audit tabs of the server page (log viewers, `Logs` component), the
query-rules editor (Configs > Proxies), and the Dashboard tables (servers, proxies, apps) which
have their own layouts.

## Adding a page

Replace `<DataTable data columns ... />` by `<DataGrid heading='...' data columns
storageKey='server<Name>Columns' />`, drop the page's own search box and search filter, mark the
numeric columns `sortingFn: numericSort`, turn an action column into a display column.
