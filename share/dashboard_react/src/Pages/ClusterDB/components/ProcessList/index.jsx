import React, { useEffect, useMemo, useState } from 'react'
import styles from '../../styles.module.scss'
import { Box, Checkbox, Flex, Tooltip, VStack } from '@chakra-ui/react'
import { createColumnHelper } from '@tanstack/react-table'
import { useDispatch, useSelector } from 'react-redux'
import DataGrid, { numericSort } from '../../../../components/DataGrid'
import { getReadableTime } from '../../../../utility/common'
import DropdownSysbench from '../../../../components/DropdownSysbench'
import { getDatabaseService } from '../../../../redux/clusterSlice'
import ProcessMenu from './ProcessMenu'

const columnHelper = createColumnHelper()

function ProcessList({ clusterName, dbId, user }) {
  const dispatch = useDispatch()
  const [includeSleep, setIncludeSleep] = useState(false)
  const processList = useSelector((state) => state.cluster.database.processList)

  useEffect(() => {
    dispatch(getDatabaseService({ clusterName, serviceName: 'processlist', dbId }))
  }, [])

  // the Sleep connections hidden unless asked; the grid's search and filters do the rest
  const data = useMemo(
    () => (includeSleep ? processList || [] : (processList || []).filter((x) => x.command !== 'Sleep')),
    [processList, includeSleep]
  )

  const columns = useMemo(
    () => [
      // the row's actions (kill the query or the connection)
      columnHelper.display({
        id: 'actions',
        header: '#',
        cell: (info) => user?.grants['db-kill'] && <ProcessMenu clusterName={clusterName} serverId={dbId} row={info.row.original} user={user} />
      }),
      columnHelper.accessor((row) => row.id, { id: 'id', header: 'Id', sortingFn: numericSort }),
      columnHelper.accessor((row) => row.user, { id: 'user', header: 'User' }),
      columnHelper.accessor((row) => row.host, { id: 'host', header: 'Host' }),
      columnHelper.accessor((row) => row.db?.String, { id: 'database', header: 'Database' }),
      columnHelper.accessor((row) => row.command, { id: 'command', header: 'Command' }),
      columnHelper.accessor((row) => row.time?.Float64, {
        id: 'time',
        header: 'Time',
        sortingFn: numericSort,
        cell: (info) => (
          <Tooltip label={getReadableTime(info.getValue())}>
            <span>{info.getValue()}</span>
          </Tooltip>
        )
      }),
      columnHelper.accessor((row) => row.state?.String, { id: 'state', header: 'State' }),
      columnHelper.accessor((row) => row.info?.String, { id: 'info', header: 'Info' })
    ],
    [user, clusterName, dbId]
  )

  return (
    <VStack className={styles.contentContainer}>
      <Flex className={styles.actions}>
        <Checkbox size='lg' isChecked={includeSleep} onChange={(e) => setIncludeSleep(e.target.checked)} className={styles.checkbox}>
          Include Sleep command
        </Checkbox>
        <Box className={styles.divider} />
        <DropdownSysbench clusterName={clusterName} />
      </Flex>
      <Box className={styles.tableContainer}>
        <DataGrid
          key='process'
          heading='Process list'
          data={data}
          columns={columns}
          storageKey='serverProcessListColumns'
          initialSorting={[{ id: 'time', desc: true }]}
          countLabel='processes'
        />
      </Box>
    </VStack>
  )
}

export default ProcessList
