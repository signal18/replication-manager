import React, { useEffect, useMemo, useState, useRef } from 'react'
import styles from '../../styles.module.scss'
import { Flex, VStack, Box } from '@chakra-ui/react'
import { createColumnHelper } from '@tanstack/react-table'
import { useDispatch, useSelector } from 'react-redux'
import DataGrid, { numericSort } from '../../../../components/DataGrid'
import { isEqual } from 'lodash'
import { getDatabaseService } from '../../../../redux/clusterSlice'
import Toolbar from '../Toolbar'
import ShowMoreText from '../../../../components/ShowMoreText'

function SlowQueries({ clusterName, dbId, selectedDBServer }) {
  const dispatch = useDispatch()
  const {
    cluster: {
      database: { slowQueries }
    }
  } = useSelector((state) => state)
  const [allData, setAllData] = useState(slowQueries || [])
  const prevSlowQueries = useRef(slowQueries)

  useEffect(() => {
    dispatch(getDatabaseService({ clusterName, serviceName: 'slow-queries', dbId }))
  }, [])

  useEffect(() => {
    if (slowQueries?.length > 0) {
      if (!isEqual(slowQueries, prevSlowQueries.current)) {
        setAllData(slowQueries)
        // Update the previous slowQueries value
        prevSlowQueries.current = slowQueries
      }
    }
  }, [slowQueries])

  const columnHelper = createColumnHelper()

  const columns = useMemo(
    () => [
      columnHelper.accessor((row, rowIndex) => rowIndex + 1, {
        header: '#',
        enableSorting: false
      }),
      columnHelper.accessor((row) => row.lastSeen, {
        header: 'Time',
        enableSorting: true
      }),
      columnHelper.accessor((row) => row.shemaName || '-', {
        header: 'Schema'
      }),
      columnHelper.accessor((row) => row.query, {
        header: 'Query',
        cell: (info) => <ShowMoreText text={info.getValue()} maxLength={80} />,
        textAlign: 'start',
        enableSorting: false
      }),
      columnHelper.accessor((row) => row.execTimeTotal, {
        header: 'Exec Total time',
        sortingFn: numericSort
      }),
      columnHelper.accessor((row) => row.rowsScanned, {
        header: 'Rows examined',
        sortingFn: numericSort
      }),
      columnHelper.accessor((row) => row.rowsSent, {
        header: 'Rows sent',
        sortingFn: numericSort
      })
    ],
    []
  )

  return (
    <VStack className={styles.contentContainer}>
      <Flex className={styles.actions}>
        <Toolbar clusterName={clusterName} tab='slowQueries' dbId={dbId} selectedDBServer={selectedDBServer} />
      </Flex>
      <Box className={styles.tableContainer}>
        <DataGrid key='slowQueries' heading='Slow queries' data={allData} columns={columns} storageKey='serverSlowQueriesColumns' countLabel='queries' />
      </Box>
    </VStack>
  )
}

export default SlowQueries
