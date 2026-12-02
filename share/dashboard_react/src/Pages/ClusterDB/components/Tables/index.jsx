import React, { useEffect, useMemo, useState, useRef } from 'react'
import styles from '../../styles.module.scss'
import { Flex, HStack, Box, VStack, Checkbox, Text, Td } from '@chakra-ui/react'
import { createColumnHelper } from '@tanstack/react-table'
import { shallowEqual, useDispatch, useSelector } from 'react-redux'
import DataGrid, { numericSort } from '../../../../components/DataGrid'
import tableStyles from '../../../../components/DataTable/styles.module.scss'
import { isEqual } from 'lodash'
import { analyzeAllTables, analyzeSchema, analyzeTable, checksumAllTables, checksumCancel, checksumRepairAllTables, checksumSchema, checksumRepairSchema, checksumTable, checksumRepairTable, getDatabaseService, monitorAllSchemas } from '../../../../redux/clusterSlice'
import { getTablePct, sizeOf } from '../../../../utility/common'
import Gauge from '../../../../components/Gauge'
import MenuOptions from '../../../../components/MenuOptions'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'
import RMIconButton from '../../../../components/RMIconButton'
import { HiBan, HiChartBar, HiRefresh, HiShieldCheck } from 'react-icons/hi'

const selectTables = (state) => ({ tables: state.cluster.database.tables, isDesktop: state.common.isDesktop })

const columnHelper = createColumnHelper()

function Tables({ clusterName, dbId, selectedDBServer, usePersistent, tableSize, user }) {
  const dispatch = useDispatch()
  const { tables, isDesktop } = useSelector(selectTables, shallowEqual)
  const [persistent, setPersistent] = useState(usePersistent || false)
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(() => () => { })

  const groupColumns = ['table_schema']
  // the server's own table list (servers/{id}/tables): the last schema scan of this server
  const allData = useMemo(() => (Array.isArray(tables) ? tables : []), [tables])

  const placement = 'right-end'
  const subMenuPlacement = isDesktop ? placement : 'bottom'

  const openConfirmModal = () => {
    setIsConfirmModalOpen(true)
  }

  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmTitle('')
    setConfirmHandler(() => () => { })
  }

  useEffect(() => {
    dispatch(getDatabaseService({ clusterName, serviceName: 'tables', dbId }))
  }, [])


  const handleChecksum = (schema, table) => {
    dispatch(checksumTable({ clusterName, schema, table }))
  }

  const handleRepairChecksum = (schema, table) => {
    dispatch(checksumRepairTable({ clusterName, schema, table }))
  }

  const handleChecksumSchema = (schema) => {
    dispatch(checksumSchema({ clusterName, schema }))
  }

  const handleChecksumRepairSchema = (schema) => {
    dispatch(checksumSchema({ clusterName, schema }))
  }

  const handleChecksumAll = () => {
    dispatch(checksumAllTables({ clusterName }))
  }

  const handleChecksumCancel = () => {
    dispatch(checksumCancel({ clusterName }))
  }

  const handleChecksumRepairAll = () => {
    dispatch(checksumRepairAllTables({ clusterName }))
  }

  const handleAnalyze = (schema, table, persistent) => {
    dispatch(analyzeTable({ clusterName, schema, table, persistent }))
  }

  const handleAnalyzeSchema = (schema, persistent) => {
    dispatch(analyzeSchema({ clusterName, schema, persistent }))
  }

  const handleAnalyzeAll = (persistent) => {
    dispatch(analyzeAllTables({ clusterName, persistent }))
  }


  const columns = useMemo(
    () => [
      // the row's actions (checksum, repair, analyze the table)
      columnHelper.display({
        id: 'id',
        header: '#',
        cell: (info) => { const row = info.row.original; return <MenuOptions key={row.id} placement={placement} subMenuPlacement={subMenuPlacement}
        options={[
          {
            name: 'Checksum',
            isDisabled: !user?.grants['cluster-checksum'],
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm run checksum for ${row.table_schema}.${row.table_name}?`)
              setConfirmHandler(() => () => handleChecksum(row.table_schema, row.table_name))
            }
          },
          {
            name: 'ChecksumRepair',
            isDisabled: !user?.grants['cluster-checksum-repair'],
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm run repair for ${row.table_schema}.${row.table_name}?`)
              setConfirmHandler(() => () => handleRepairChecksum(row.table_schema, row.table_name))
            }
          },
          {
            name: 'Analyze',
            subMenu: [
              {
                name: 'Persistent',
                isDisabled: !user?.grants['cluster-analyze'],
                onClick: () => {
                  setConfirmTitle(`Confirm run analyze for ${row.table_schema}.${row.table_name}?`)
                  setConfirmHandler(() => () => handleAnalyze(row.table_schema, row.table_name, true))
                  openConfirmModal()
                }
              },
              {
                name: 'Non-Persistent',
                isDisabled: !user?.grants['cluster-analyze'],
                onClick: () => {
                  setConfirmTitle(`Confirm run analyze for ${row.table_schema}.${row.table_name}?`)
                  setConfirmHandler(() => () => handleAnalyze(row.table_schema, row.table_name, false))
                  openConfirmModal()
                }
              }
            ]
          }
        ]}
      /> }
      }),
      columnHelper.accessor((row) => row.table_schema, {
        id: 'table_schema',
        header: 'Schema',
        enableGrouping: true
      }),
      columnHelper.accessor((row) => row.table_name, {
        header: 'Name'
      }),
      columnHelper.accessor((row) => row.engine, {
        header: 'Engine'
      }),
      columnHelper.accessor((row) => row.table_rows, {
        header: 'Rows',
        sortingFn: numericSort
      }),
      // bytes from the API, shown human-readable, sorted on the bytes
      columnHelper.accessor((row) => row.data_length, {
        header: 'Data',
        sortingFn: numericSort,
        cell: (info) => sizeOf(info.getValue())
      }),
      columnHelper.accessor((row) => row.index_length, {
        header: 'Index',
        sortingFn: numericSort,
        cell: (info) => sizeOf(info.getValue())
      }),
      // Update the syncStatus column accessor to add sortingFn:
      columnHelper.accessor((row) => row.table_sync, {
        id: 'syncStatus',
        header: 'Sync',
        enableSorting: true,
        sortingFn: (rowA, rowB) => {
          const order = { PR: 0, ER: 1, '': 2, NA: 3, OK: 4 }
          const a = (rowA.original.table_sync || '').toUpperCase()
          const b = (rowB.original.table_sync || '').toUpperCase()
          const diff = (order[a] ?? 99) - (order[b] ?? 99)
          if (diff !== 0) return diff
          if (a === 'PR' && b === 'PR') {
            const countA = rowA.original.table_chunks_count   || 0
            const currA  = rowA.original.table_chunks_current || 0
            const countB = rowB.original.table_chunks_count   || 0
            const currB  = rowB.original.table_chunks_current || 0
            const pctA = countA > 0 ? currA / countA : 0
            const pctB = countB > 0 ? currB / countB : 0
            return pctB - pctA
          }
          return 0
        },
        cell: (info) => {
          const val = (info.getValue() || '').toUpperCase()
          const count   = info.row.original.table_chunks_count   || 0
          const current = info.row.original.table_chunks_current || 0
          const pct = val === 'PR' && count > 0 ? Math.round((current / count) * 100) : null
          const color = val === 'OK' ? '#27500A' : val === 'ER' ? '#A32D2D' : val === 'PR' ? '#1A55A3' : '#5F5E5A'
          const bg    = val === 'OK' ? '#EAF3DE' : val === 'ER' ? '#FCEBEB' : val === 'PR' ? '#EBF4FF' : '#F1EFE8'
          const label = val === 'OK' ? '✓ OK' : val === 'ER' ? '✕ ERROR' : val === 'PR' ? `↻ ${pct ?? 0}%` : val === 'NA' ? '⊘ N/A' : '—'
          return (
            <span style={{
              display: 'inline-flex', flexDirection: 'column', alignItems: 'center', gap: 2,
              padding: '2px 8px', borderRadius: 5, fontSize: 11, fontWeight: 600,
              background: bg, color: color, whiteSpace: 'nowrap',
              minWidth: pct !== null ? 70 : undefined,
            }}>
              {label}
              {pct !== null && (
                <span style={{ width: '100%', height: 4, borderRadius: 2, background: '#c3def9', overflow: 'hidden' }}>
                  <span style={{ display: 'block', height: '100%', width: `${pct}%`, borderRadius: 2, background: '#1A55A3', transition: 'width 0.3s ease' }} />
                </span>
              )}
            </span>
          )
        }
      }),
      columnHelper.accessor((row) => getTablePct(row.data_length, row.index_length, tableSize), {
        header: '%',
        sortingFn: numericSort,
        cell: (info) => {
          if (isNaN(info.getValue())) {
            return ''
          }
          return ( info.getValue())
        }
      })
    ],
    []
  )

  // a schema's row in the grouped grid: its actions (checksum, analyze the schema), then its name
  const renderSchemaRow = (row, colSpan) => {
    const schema = row.groupingValue
    return (
      <>
        <Td className={tableStyles.tableColumn}>
          <MenuOptions
            placement={placement}
            subMenuPlacement={subMenuPlacement}
            options={[
              {
                name: 'Checksum',
                isDisabled: !user?.grants['cluster-checksum'],
                onClick: () => {
                  openConfirmModal()
                  setConfirmTitle(`Confirm run checksum for ${schema}?`)
                  setConfirmHandler(() => () => handleChecksumSchema(schema))
                }
              },
              {
                name: 'Analyze',
                subMenu: [
                  {
                    name: 'Persistent',
                    isDisabled: !user?.grants['cluster-analyze'],
                    onClick: () => {
                      setConfirmTitle(`Confirm run analyze for ${schema}?`)
                      setConfirmHandler(() => () => handleAnalyzeSchema(schema, true))
                      openConfirmModal()
                    }
                  },
                  {
                    name: 'Non-Persistent',
                    isDisabled: !user?.grants['cluster-analyze'],
                    onClick: () => {
                      setConfirmTitle(`Confirm run analyze for ${schema}?`)
                      setConfirmHandler(() => () => handleAnalyzeSchema(schema, false))
                      openConfirmModal()
                    }
                  }
                ]
              }
            ]}
          />
        </Td>
        <Td className={tableStyles.tableColumn} colSpan={Math.max(colSpan - 1, 1)}>
          <Text fontWeight='bold'>
            {schema} ({row.subRows?.length || 0})
          </Text>
        </Td>
      </>
    )
  }

  return (
    <VStack className={styles.contentContainer}>
      <Flex className={styles.actions}>
        <HStack gap='4'>
          <HStack className={styles.search}>
            <label htmlFor='search'>Schema</label>
            <RMIconButton icon={HiRefresh} tooltip={'Rescan the schema now (the list is the last scan: at start, then on the schema scheduler cron)'} isDisabled={!user?.grants['cluster-sharding']} onClick={() => {
              setConfirmTitle(`Confirm a schema scan of the cluster now?`)
              setConfirmHandler(() => () => dispatch(monitorAllSchemas({ clusterName })))
              openConfirmModal()
            }} />
            <Box className={styles.divider} />
            <label htmlFor='search'>Checksum</label>
            <RMIconButton icon={HiShieldCheck} tooltip={"Checksum All Tables"} isDisabled={!user?.grants['cluster-checksum']} onClick={() => {
              setConfirmTitle(`Confirm run checksum for all schemas and tables?`)
              setConfirmHandler(() => () => handleChecksumAll())
              openConfirmModal()
            }} />
            <RMIconButton icon={HiBan} tooltip={"Cancel Running Checksums"} isDisabled={!user?.grants['cluster-checksum']} onClick={() => {
              setConfirmTitle(`Confirm cancel of the running checksums?`)
              setConfirmHandler(() => () => handleChecksumCancel())
              openConfirmModal()
            }} />
            <Box className={styles.divider} />
            <label htmlFor='search'>Analyze</label>
            <RMIconButton icon={HiChartBar} tooltip={"Analyze All Tables"} isDisabled={!user?.grants['cluster-analyze']} onClick={() => {
              let title = persistent ? 'with PERSISTENT FOR ALL' : ''
              setConfirmTitle(`Confirm run checksum for all schemas and tables ${title}?`)
              setConfirmHandler(() => () => handleAnalyzeAll(persistent))
              openConfirmModal()
            }} />
            <Checkbox size='lg' isChecked={persistent} onChange={(e) => { setPersistent(e.target.checked) }} className={styles.checkbox}>
              Persistent
            </Checkbox>
          </HStack>
        </HStack>
      </Flex>
      <Box className={styles.tableContainer}>
      <DataGrid
        key='tables'
        heading='Tables'
        data={allData}
        columns={columns}
        storageKey='serverTablesColumns'
        grouping={groupColumns}
        renderGroupRow={renderSchemaRow}
        initialSorting={[{ id: 'syncStatus', desc: false }]}
        initialColumnVisibility={{ table_schema: false }}
        countLabel='tables'
      />
        {isConfirmModalOpen && (
          <ConfirmModal
            isOpen={isConfirmModalOpen}
            closeModal={closeConfirmModal}
            title={confirmTitle}
            onConfirmClick={() => {
              confirmHandler()
              closeConfirmModal()
            }}
          />
        )}
      </Box>
    </VStack>
  )
}

export default Tables
