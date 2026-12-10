import React, { useState, Fragment, useCallback, useEffect } from 'react'
import { Table, Thead, Tbody, Tr, Th, Td, Flex, HStack, Input, Text } from '@chakra-ui/react'
import {
  useReactTable,
  flexRender,
  getCoreRowModel,
  getSortedRowModel,
  getPaginationRowModel,
  getGroupedRowModel,
  getExpandedRowModel
} from '@tanstack/react-table'
import styles from './styles.module.scss'
import {
  HiArrowNarrowDown,
  HiArrowNarrowUp,
  HiOutlineChevronDoubleLeft,
  HiOutlineChevronDoubleRight,
  HiOutlineChevronLeft,
  HiOutlineChevronRight
} from 'react-icons/hi'
import RMIconButton from '../RMIconButton'
import Dropdown from '../Dropdown'
import { getColorFromServerStatus } from '../../utility/common'

/** 
 * @param {{ data: any[], columns: any[], columnVisibility?: import ('@tanstack/react-table').ColumnVisibilityState, initialSorting?: import ('@tanstack/react-table').SortingState, initialGrouping: string[], initialExpanded: any, className?: string, fixedColumnIndex?: number, enableSorting?: boolean, lockSorting?: boolean, cellValueAlign?: 'left' | 'center' | 'right', enablePagination?: boolean, enableGrouping?: boolean, enableExpanding?: boolean }} props
 **/
export const DataTable = React.memo(function DataTable({
  data,
  columns,
  columnVisibility = { proxyId: false, groupHeader: false, expansion: false },
  initialSorting = [],
  initialGrouping = [],
  initialExpanded = {},
  className,
  fixedColumnIndex,
  enableSorting = false,
  lockSorting = false,
  cellValueAlign = 'center',
  enablePagination = false,
  enableGrouping = false,
  enableExpanding = false,
  enableExpandingNoSubRows = false,
  accordionMode = false,
  onExpandedChange: handleExpandedChange, // Function to handle expanded state changes
  // renderDetails(row.original, close): the details of a row shown under it when expanded (a click on
  // the row, again to close them; close() closes them too); a row it returns nothing for does not expand
  renderDetails,
  // rowColor(row.original): the background of a row ('red', 'orange' or ''), for a table whose rows
  // do not carry a server's state word in row.state (the servers table's rows)
  rowColor,
}) {
  const [sorting, setSorting] = useState(initialSorting)
  const [grouping, setGrouping] = useState(initialGrouping)
  const [expanded, setExpanded] = useState(initialExpanded)

  const [pagination, setPagination] = useState({ pageIndex: 0, pageSize: 20 })
  const [pageSizeOptions, setPageSizeOptions] = useState([
    { name: 'show 10', value: 10 },
    { name: 'show 20', value: 20 },
    { name: 'show 30', value: 30 }
  ])

  const table = useReactTable({
    columns,
    data,
    getCoreRowModel: getCoreRowModel(),
    enableGrouping: enableGrouping,
    enableExpanding: enableExpanding,
    getGroupedRowModel: getGroupedRowModel(),
    getExpandedRowModel: getExpandedRowModel(),
    // the rows of a polled table come back as a new array at each poll: the table must not close
    // the open details then (its default resets the expanded state on every new data)
    autoResetExpanded: false,
    getRowCanExpand: (row) => (renderDetails ? !!renderDetails(row.original) : false) || (enableExpandingNoSubRows ? true : row.subRows?.length > 0),
    onGroupingChange: setGrouping,
    onSortingChange: lockSorting ? undefined : setSorting,
    // the table's updater is applied to the PREVIOUS expanded state: called without it, a row's
    // toggle saw no row open, so a click never closed its details and opening one closed the others
    onExpandedChange: (updater) => {
      const next = (prev) => {
        const n = typeof updater === 'function' ? updater(prev) : updater
        if (!accordionMode || n === true) return n
        const keys = Object.keys(n || {})
        const added = keys.filter((k) => !(prev && prev[k]))
        // accordion: the row just opened alone, or none when the open one was closed
        return added.length > 0 ? { [added[added.length - 1]]: true } : keys.length > 0 ? { [keys[keys.length - 1]]: true } : {}
      }
      setExpanded((prev) => next(prev))
      if (handleExpandedChange) handleExpandedChange((prev) => next(prev))
    },
    enableSortingRemoval: false,
    getSortedRowModel: getSortedRowModel(),
    ...(enablePagination ? { getPaginationRowModel: getPaginationRowModel(), onPaginationChange: setPagination } : {}),
    initialState: {
      columnVisibility: columnVisibility,
      expanded: initialExpanded,
      grouping: initialGrouping,
      ...(initialSorting?.length ? { sorting: initialSorting } : {})
    },
    state: {
      sorting,
      grouping,
      expanded,
      ...(enablePagination ? { pagination } : {})
    }
  })

  return (
    <>
      <Table className={`${styles.table} ${className}`}>
        <Thead>
          {table.getHeaderGroups().map((headerGroup) => {
            return (
              <Tr key={headerGroup.id} className={styles.headerRow}>
                {headerGroup.headers.map((header, index) => {
                  const meta = header.column.columnDef.meta
                  const isColumnSortable = enableSorting && !lockSorting && header.column.getCanSort()
                  return (
                    <Th
                      colSpan={header.colSpan}
                      maxWidth={header.column.columnDef.maxWidth}
                      minWidth={header.column.columnDef.minWidth}
                      width={header.column.columnDef.width}
                      textAlign={header.column.columnDef.textAlign}
                      className={`${styles.tableHeader} ${index === fixedColumnIndex && styles.fixedColumn} ${isColumnSortable && styles.sortableColumn} ${header.column.parent && styles.groupedColumn}`}
                      key={header.id}
                      {...(enableSorting && !lockSorting ? { onClick: header.column.getToggleSortingHandler() } : {})}
                      isNumeric={meta?.isNumeric}>
                      {header.isPlaceholder ? null : flexRender(header.column.columnDef.header, header.getContext())}

                      {{
                        asc: <HiArrowNarrowUp className={styles.sortIcon} />,
                        desc: <HiArrowNarrowDown className={styles.sortIcon} />
                      }[enableSorting && header.column.getIsSorted()] ?? null}
                    </Th>
                  )
                })}
              </Tr>
            )
          })}
        </Thead>
        <Tbody>
          {table.getRowModel().rows.length === 0 ? (
            <Tr className={styles.nodataRow}>
              <Td className={styles.tableColumn} colSpan={table.getHeaderGroups()[0].headers.length}>
                No data found
              </Td>
            </Tr>
          ) : (
            table.getRowModel().rows.map((row, index) => {
              if (row.getIsGrouped()) {
                return (<GroupHeaderRow key={row.id} row={row} table={table} fixedColumnIndex={fixedColumnIndex} cellValueAlign={cellValueAlign} />)
              } else {
                const details = renderDetails && row.getIsExpanded() ? renderDetails(row.original, () => row.toggleExpanded(false)) : null
                return (
                  <Fragment key={index}>
                    <DataRow row={row} index={index} table={table} fixedColumnIndex={fixedColumnIndex} cellValueAlign={cellValueAlign} rowColorOf={rowColor} />
                    {details && (
                      <Tr>
                        <Td className={styles.tableColumn} colSpan={row.getVisibleCells().length}>
                          {details}
                        </Td>
                      </Tr>
                    )}
                  </Fragment>
                )
              }
            })
          )}
        </Tbody>
      </Table>
      {enablePagination && <DataTablePagination table={table} pageSizeOptions={pageSizeOptions} />}
    </>
  )
})

/**
 * The pagination controls of a TanStack table (first, previous, next, last, page, page size), shared
 * by DataTable and the pages that build their own table (the Inventory grid).
 * @param {{ table: import('@tanstack/react-table').Table<any>, pageSizeOptions: { name: string, value: number }[] }} props
 */
export function DataTablePagination({ table, pageSizeOptions }) {
  return (
    <Flex className={styles.paginationContainer}>
      <HStack>
        <RMIconButton
          tooltip='Go to the first page'
          onClick={() => table.firstPage()}
          isDisabled={!table.getCanPreviousPage()}
          icon={HiOutlineChevronDoubleLeft}
        />
        <RMIconButton
          tooltip='Go to the previous page'
          onClick={() => table.previousPage()}
          isDisabled={!table.getCanPreviousPage()}
          icon={HiOutlineChevronLeft}
        />
        <RMIconButton
          tooltip='Go to the next page'
          onClick={() => table.nextPage()}
          isDisabled={!table.getCanNextPage()}
          icon={HiOutlineChevronRight}
        />
        <RMIconButton
          tooltip='Go to the last page'
          onClick={() => table.lastPage()}
          isDisabled={!table.getCanNextPage()}
          icon={HiOutlineChevronDoubleRight}
        />
      </HStack>

      <HStack>
        <HStack gap='1'>
          <Text>Page</Text>
          <strong>
            {table.getState().pagination.pageIndex + 1} of {table.getPageCount().toLocaleString()}
          </strong>
        </HStack>
        <HStack gap='1'>
          <Text width={100}>| Go to page:</Text>
          <Input
            type='number'
            width={50}
            min='1'
            max={table.getPageCount()}
            defaultValue={table.getState().pagination.pageIndex + 1}
            onChange={(e) => {
              const page = e.target.value ? Number(e.target.value) - 1 : 0
              table.setPageIndex(page)
            }}
          />
        </HStack>
      </HStack>
      <Dropdown
        options={pageSizeOptions}
        selectedValue={table.getState().pagination.pageSize}
        onChange={(e) => {
          table.setPageSize(Number(e.value))
        }}></Dropdown>
    </Flex>
  )
}

/**
 * @param {{ row: import('@tanstack/react-table').Row<any>, table: import('@tanstack/react-table').Table<any>, colSpan: number }} props
 */
function GroupHeaderRow({ row, table, fixedColumnIndex = 0, cellValueAlign = 'left' }) {
  const groupHeaderCol = table.getAllColumns().find(col => col.id === 'groupHeader');
  const meta = groupHeaderCol?.columnDef?.meta
  const renderFn = meta?.renderGroupHeader;
  const renderMenuFn = meta?.renderGroupHeaderMenu;
  const colSpan = renderMenuFn ? row.getVisibleCells().length - 1 : row.getVisibleCells().length;
  const menuCellRef = renderMenuFn && meta?.groupHeaderMenuColumnRef ? table.getAllColumns().find(col => col.id === meta?.groupHeaderMenuColumnRef) : row.subRows?.[0]?.getVisibleCells?.()?.[0]?.column
  return (
    <Fragment key={row.id}>
      <Tr key={row.id} >
        {renderMenuFn && (<Td className={`${styles.tableColumn}`} maxWidth={menuCellRef?.columnDef?.maxWidth} width={menuCellRef?.columnDef?.width} minWidth={menuCellRef?.columnDef?.minWidth}>{renderMenuFn(row)}</Td>)}
        <Td className={`${styles.tableColumn}`} colSpan={colSpan} onClick={row.getToggleExpandedHandler()} style={{ cursor: 'pointer' }}>
          {renderFn
            ? renderFn(row)
            : <>{row.original.groupName}</>}
        </Td>
      </Tr>
      {row.subRows.map((subRow, index) => (<DataRow key={`${row.id}-${subRow.id}`} row={subRow} index={index} table={table} fixedColumnIndex={fixedColumnIndex} cellValueAlign={cellValueAlign} />))}
    </Fragment>
  );
}

/**
 * @param {{ row: import('@tanstack/react-table').Row<any>, index: number, fixedColumnIndex?: number, cellValueAlign?: 'left' | 'center' | 'right' }} props
 */
function DataRow({ row, index, table, fixedColumnIndex = 0, cellValueAlign = 'left', rowColorOf }) {
  const expansionColumn = table?.getAllColumns().find(col => col.id === 'expansion');
  const meta = expansionColumn?.columnDef?.meta
  const renderExpansionFn = meta?.renderExpansion;

  //this logic is for db servers
  let rowColor = rowColorOf ? rowColorOf(row.original) : row.original.state ? getColorFromServerStatus(row.original.state) : row.original.rowColor ? row.original.rowColor : ''

  //This logic is for process list
  if (row.original.command?.toLowerCase() === 'query') {
    if (row.original.time?.Float64 > 1) {
      rowColor = 'orange'
    } else if (row.original?.time.Float64 > 10) {
      rowColor = 'red'
    }
  }

  return (
    <Fragment key={row.id}>
      <Tr
        key={row.id}
        className={`${index % 2 !== 0 && styles.tableColumnEven} ${rowColor === 'red' ? styles.redBlinking : rowColor === 'orange' ? styles.orangeBlinking : ''}`}
        onClick={row.getCanExpand() ? row.getToggleExpandedHandler() : undefined}
      >
        {row.getVisibleCells().map((cell, index) => {
          const meta = cell.column.columnDef.meta
          return (
            <Td
              textAlign={cell.column.columnDef.textAlign || cellValueAlign}
              maxWidth={cell.column.columnDef.maxWidth}
              width={cell.column.columnDef.width}
              className={`${styles.tableColumn} ${index === fixedColumnIndex && styles.fixedColumn}`}
              key={cell.id}
              isNumeric={meta?.isNumeric}>
              {flexRender(cell.column.columnDef.cell, cell.getContext())}
            </Td>
          )
        })}
      </Tr>
      {renderExpansionFn && row.getIsExpanded() && (
        <Tr key={`${row.id}-expansion`} className={`${styles.expansionRow} expansionRow`}>
          <Td className={`${styles.tableExpansionColumn} expansionCell`} colSpan={row.getVisibleCells().length} >
            {renderExpansionFn(row)}
          </Td>
        </Tr>
      )}
    </Fragment>
  )
}
