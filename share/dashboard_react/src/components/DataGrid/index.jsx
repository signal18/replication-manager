import React, { useEffect, useState } from 'react'
import {
  Box,
  Button,
  Flex,
  Input,
  Menu,
  MenuButton,
  MenuItemOption,
  MenuList,
  MenuOptionGroup,
  Table,
  Tbody,
  Td,
  Text,
  Th,
  Thead,
  Tr
} from '@chakra-ui/react'
import {
  flexRender,
  getCoreRowModel,
  getExpandedRowModel,
  getFilteredRowModel,
  getGroupedRowModel,
  getPaginationRowModel,
  getSortedRowModel,
  useReactTable
} from '@tanstack/react-table'
import { HiArrowNarrowDown, HiArrowNarrowUp, HiViewBoards } from 'react-icons/hi'
import AccordionComponent from '../AccordionComponent'
import SearchBox from '../SearchBox'
import { DataTablePagination } from '../DataTable'
import tableStyles from '../DataTable/styles.module.scss'
import styles from './styles.module.scss'

// DataGrid: the dashboard's TanStack grid (#1843), first built for the Inventory tab and shared by
// every page that lists rows (the server page's tables...): sorting, a filter per column, a
// global search, columns shown or hidden (kept per browser), pagination, in the rounded card of
// the other lists. See doc/implementation/ui-components/DATA_GRID.md.

// one text match for the column filters and the global search: the cell's text contains the
// typed text, case ignored
export const textFilter = (row, columnId, filterValue) => {
  const value = row.getValue(columnId)
  if (value == null || typeof value === 'object') return false
  return String(value).toLowerCase().includes(String(filterValue).toLowerCase())
}

// a sort on the number in a cell, whether the API sends a number or a numeric string ("1.5",
// "12"); a cell without a number sorts last
const toNumber = (v) => {
  if (typeof v === 'number') return v
  if (v === null || v === undefined || v === '') return NaN
  return parseFloat(String(v).replace(/,/g, ''))
}
export const numericSort = (rowA, rowB, columnId) => {
  const a = toNumber(rowA.getValue(columnId))
  const b = toNumber(rowB.getValue(columnId))
  if (isNaN(a) && isNaN(b)) return 0
  if (isNaN(a)) return -1
  if (isNaN(b)) return 1
  return a === b ? 0 : a > b ? 1 : -1
}

export const DEFAULT_PAGE_SIZE_OPTIONS = [
  { name: 'show 25', value: 25 },
  { name: 'show 50', value: 50 },
  { name: 'show 100', value: 100 },
  { name: 'show 250', value: 250 }
]

// the per-browser column choice; storage may be absent or refuse (private window): defaults then
function readColumnVisibility(storageKey, initial) {
  if (!storageKey) return initial || {}
  try {
    const saved = JSON.parse(localStorage.getItem(storageKey) || 'null')
    return saved && typeof saved === 'object' ? { ...(initial || {}), ...saved } : initial || {}
  } catch (e) {
    return initial || {}
  }
}

function writeColumnVisibility(storageKey, visibility) {
  if (!storageKey) return
  try {
    localStorage.setItem(storageKey, JSON.stringify(visibility))
  } catch (e) {
    /* the choice lasts the session only */
  }
}

/**
 * @param {{
 *   data: any[], columns: any[], heading?: React.ReactNode, storageKey?: string,
 *   initialSorting?: import('@tanstack/react-table').SortingState,
 *   initialColumnVisibility?: Record<string, boolean>, getRowId?: (row: any, index: number) => string,
 *   onRowClick?: (row: any) => void, rowTitle?: (row: any) => string, toolbar?: React.ReactNode,
 *   globalFilter?: string, onGlobalFilterChange?: (value: string) => void,
 *   pageSizeOptions?: { name: string, value: number }[], defaultPageSize?: number,
 *   singleLineRows?: boolean, grouping?: string[], renderGroupRow?: (row: any, colSpan: number) => React.ReactNode,
 *   emptyText?: string, countLabel?: string, error?: string
 * }} props
 */
function DataGrid({
  data,
  columns,
  heading = '',
  storageKey,
  initialSorting = [],
  initialColumnVisibility,
  getRowId,
  onRowClick,
  rowTitle,
  toolbar,
  globalFilter: controlledGlobalFilter,
  onGlobalFilterChange,
  pageSizeOptions = DEFAULT_PAGE_SIZE_OPTIONS,
  defaultPageSize = 50,
  singleLineRows = false,
  grouping,
  renderGroupRow,
  emptyText = 'No data found',
  countLabel = 'rows',
  error
}) {
  const [sorting, setSorting] = useState(initialSorting)
  const [columnFilters, setColumnFilters] = useState([])
  const [ownGlobalFilter, setOwnGlobalFilter] = useState('')
  const [columnVisibility, setColumnVisibility] = useState(() => readColumnVisibility(storageKey, initialColumnVisibility))
  const [pagination, setPagination] = useState({ pageIndex: 0, pageSize: defaultPageSize })
  // a page's own search state (a link that opens it on a search) drives the global search
  const isControlled = controlledGlobalFilter !== undefined
  const globalFilter = isControlled ? controlledGlobalFilter : ownGlobalFilter
  const setGlobalFilter = (value) => {
    if (onGlobalFilterChange) onGlobalFilterChange(value || '')
    if (!isControlled) setOwnGlobalFilter(value || '')
  }

  const table = useReactTable({
    data: data || [],
    columns,
    defaultColumn: { filterFn: textFilter },
    globalFilterFn: textFilter,
    state: {
      sorting,
      columnFilters,
      globalFilter,
      columnVisibility,
      pagination,
      ...(grouping ? { grouping, expanded: true } : {})
    },
    onSortingChange: setSorting,
    onColumnFiltersChange: setColumnFilters,
    onGlobalFilterChange: setGlobalFilter,
    onColumnVisibilityChange: (updater) => {
      setColumnVisibility((prev) => {
        const next = typeof updater === 'function' ? updater(prev) : updater
        writeColumnVisibility(storageKey, next)
        return next
      })
    },
    onPaginationChange: setPagination,
    // the pages poll: a refresh must not send the user back to the first page
    autoResetPageIndex: false,
    enableSortingRemoval: false,
    ...(getRowId ? { getRowId } : {}),
    getCoreRowModel: getCoreRowModel(),
    getSortedRowModel: getSortedRowModel(),
    getFilteredRowModel: getFilteredRowModel(),
    getPaginationRowModel: getPaginationRowModel(),
    ...(grouping ? { getGroupedRowModel: getGroupedRowModel(), getExpandedRowModel: getExpandedRowModel(), paginateExpandedRows: true } : {})
  })

  // a filter or a shorter refresh can leave the page past the last one
  const pageCount = table.getPageCount()
  useEffect(() => {
    if (pagination.pageIndex > 0 && pagination.pageIndex >= pageCount) {
      table.setPageIndex(0)
    }
  }, [pageCount])

  const hideableColumns = table.getAllLeafColumns().filter((c) => c.getCanHide() && typeof c.columnDef.header === 'string' && c.columnDef.header)
  const visibleIds = hideableColumns.filter((c) => c.getIsVisible()).map((c) => c.id)
  const total = (data || []).length
  const filteredCount = table.getFilteredRowModel().rows.length
  const leafHeaders = table.getHeaderGroups().at(-1)?.headers || []
  const visibleColumnCount = table.getVisibleLeafColumns().length || 1

  return (
    <Box className={styles.grid}>
      <Flex className={styles.toolbar} gap={2} wrap='wrap' align='center'>
        <SearchBox
          className={styles.search}
          size='sm'
          value={globalFilter}
          placeholder='Search every column'
          onChange={(value) => {
            setGlobalFilter(value)
            table.setPageIndex(0)
          }}
          onSearch={() => {}}
        />
        {hideableColumns.length > 0 && (
          <Menu closeOnSelect={false}>
            <MenuButton as={Button} size='sm' borderRadius='full' leftIcon={<HiViewBoards />} variant='outline'>
              Columns
            </MenuButton>
            <MenuList maxH='60vh' overflowY='auto' zIndex={10}>
              <MenuOptionGroup
                type='checkbox'
                value={visibleIds}
                onChange={(values) => {
                  const next = { ...columnVisibility }
                  hideableColumns.forEach((c) => {
                    next[c.id] = values.includes(c.id)
                  })
                  table.setColumnVisibility(next)
                }}>
                {hideableColumns.map((c) => (
                  <MenuItemOption key={c.id} value={c.id}>
                    {c.columnDef.header}
                  </MenuItemOption>
                ))}
              </MenuOptionGroup>
            </MenuList>
          </Menu>
        )}
        {(columnFilters.length > 0 || globalFilter) && (
          <Button
            size='sm'
            borderRadius='full'
            variant='ghost'
            onClick={() => {
              setColumnFilters([])
              setGlobalFilter('')
            }}>
            Clear filters
          </Button>
        )}
        {toolbar}
        <Text fontSize='sm' className={styles.count}>
          {filteredCount === total ? `${total} ${countLabel}` : `${filteredCount} of ${total} ${countLabel}`}
        </Text>
      </Flex>
      {error && (
        <Text color='red.500' fontSize='sm' mb={2}>
          {error}
        </Text>
      )}
      {/* the rounded card of the other lists (Clusters Local): header band and bordered panel */}
      <AccordionComponent
        heading={heading}
        allowToggle={false}
        panelClassName={styles.tableWrapper}
        body={
          <Table size='sm' className={tableStyles.table}>
            <Thead>
              {table.getHeaderGroups().map((headerGroup) => (
                <Tr key={headerGroup.id} className={tableStyles.headerRow}>
                  {headerGroup.headers.map((header) => {
                    const canSort = !header.isPlaceholder && header.column.getCanSort()
                    return (
                      <Th
                        key={header.id}
                        colSpan={header.colSpan}
                        className={`${tableStyles.tableHeader} ${canSort ? tableStyles.sortableColumn : ''}`}
                        onClick={canSort ? header.column.getToggleSortingHandler() : undefined}>
                        {header.isPlaceholder ? null : flexRender(header.column.columnDef.header, header.getContext())}
                        {canSort
                          ? {
                              asc: <HiArrowNarrowUp className={tableStyles.sortIcon} />,
                              desc: <HiArrowNarrowDown className={tableStyles.sortIcon} />
                            }[header.column.getIsSorted()] ?? null
                          : null}
                      </Th>
                    )
                  })}
                </Tr>
              ))}
              <Tr className={tableStyles.headerRow}>
                {leafHeaders.map((header) => (
                  <Th key={header.id} className={`${tableStyles.tableHeader} ${styles.filterCell}`}>
                    {header.column.getCanFilter() && header.column.accessorFn ? (
                      <Input
                        size='xs'
                        borderRadius='full'
                        value={header.column.getFilterValue() ?? ''}
                        placeholder='filter'
                        aria-label={`Filter ${typeof header.column.columnDef.header === 'string' ? header.column.columnDef.header : header.column.id}`}
                        onChange={(e) => {
                          header.column.setFilterValue(e.target.value || undefined)
                          table.setPageIndex(0)
                        }}
                      />
                    ) : null}
                  </Th>
                ))}
              </Tr>
            </Thead>
            <Tbody>
              {table.getRowModel().rows.length === 0 ? (
                <Tr className={tableStyles.nodataRow}>
                  <Td className={tableStyles.tableColumn} colSpan={visibleColumnCount}>
                    {emptyText}
                  </Td>
                </Tr>
              ) : (
                table.getRowModel().rows.map((row, index) =>
                  row.getIsGrouped() ? (
                    <Tr key={row.id} className={styles.groupRow}>
                      {renderGroupRow ? (
                        renderGroupRow(row, visibleColumnCount)
                      ) : (
                        <Td className={tableStyles.tableColumn} colSpan={visibleColumnCount}>
                          <Text fontWeight='bold'>{String(row.groupingValue)}</Text>
                        </Td>
                      )}
                    </Tr>
                  ) : (
                    <Tr
                      key={row.id}
                      className={`${onRowClick ? styles.clickableRow : ''} ${index % 2 === 1 ? tableStyles.tableColumnEven : ''}`}
                      onClick={onRowClick ? () => onRowClick(row.original) : undefined}
                      title={rowTitle ? rowTitle(row.original) : undefined}>
                      {row.getVisibleCells().map((cell) => (
                        <Td
                          key={cell.id}
                          textAlign={cell.column.columnDef.textAlign}
                          className={`${tableStyles.tableColumn} ${singleLineRows ? styles.singleLine : ''}`}>
                          {cell.getIsPlaceholder() ? null : flexRender(cell.column.columnDef.cell, cell.getContext())}
                        </Td>
                      ))}
                    </Tr>
                  )
                )
              )}
            </Tbody>
          </Table>
        }
      />
      {filteredCount > pageSizeOptions[0].value && <DataTablePagination table={table} pageSizeOptions={pageSizeOptions} />}
    </Box>
  )
}

export default DataGrid
