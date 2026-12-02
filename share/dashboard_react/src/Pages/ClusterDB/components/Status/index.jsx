import { Flex, Text, VStack } from '@chakra-ui/react'
import React, { useEffect, useMemo } from 'react'
import styles from '../../styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import { getDatabaseService } from '../../../../redux/clusterSlice'
import { createColumnHelper } from '@tanstack/react-table'
import DataGrid, { numericSort } from '../../../../components/DataGrid'

const columnHelper = createColumnHelper()

// the global status of the server: the delta since the last read and the InnoDB status, each in
// the shared grid (search, filters, sort with numbers as numbers)
function Status({ clusterName, dbId }) {
  const dispatch = useDispatch()
  const statusDelta = useSelector((state) => state.cluster.database.status?.statusDelta)
  const statusInnoDB = useSelector((state) => state.cluster.database.status?.statusInnoDB)

  useEffect(() => {
    dispatch(getDatabaseService({ clusterName, serviceName: 'status-delta', dbId }))
    dispatch(getDatabaseService({ clusterName, serviceName: 'status-innodb', dbId }))
  }, [])

  const columns = useMemo(
    () => [
      columnHelper.accessor((row) => row.variableName, { id: 'status', header: 'Status', width: '80%' }),
      columnHelper.accessor((row) => row.value, {
        id: 'value',
        header: 'Value',
        sortingFn: numericSort,
        cell: (info) => <Text className={styles.longColumnValue}>{info.getValue()}</Text>
      })
    ],
    []
  )

  return (
    <VStack className={styles.contentContainer}>
      <Flex className={styles.statusContainer}>
        <VStack className={styles.statusInnerContainer}>
          <DataGrid key='delta' heading='Status Delta' data={statusDelta || []} columns={columns} storageKey='serverStatusColumns' />
        </VStack>
        <VStack className={styles.statusInnerContainer}>
          <DataGrid key='innodb' heading='Status InnoDB' data={statusInnoDB || []} columns={columns} storageKey='serverStatusColumns' />
        </VStack>
      </Flex>
    </VStack>
  )
}

export default Status
