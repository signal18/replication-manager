import React, { useEffect, useMemo, useState, useRef } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { getDatabaseService } from '../../../../redux/clusterSlice'
import { createColumnHelper } from '@tanstack/react-table'
import { Box, Flex, VStack } from '@chakra-ui/react'
import styles from '../../styles.module.scss'
import DataGrid, { numericSort } from '../../../../components/DataGrid'
import { isEqual } from 'lodash'
import Toolbar from '../Toolbar'

function MetadataLocks({ clusterName, dbId, selectedDBServer }) {
  const dispatch = useDispatch()

  const {
    cluster: {
      database: { metadataLocks }
    }
  } = useSelector((state) => state)

  const [allData, setAllData] = useState(metadataLocks || [])
  const prevMetadataLocksRef = useRef(metadataLocks)

  useEffect(() => {
    dispatch(getDatabaseService({ clusterName, serviceName: 'meta-data-locks', dbId }))
  }, [])

  useEffect(() => {
    if (metadataLocks?.length > 0) {
      if (!isEqual(metadataLocks, prevMetadataLocksRef.current)) {
        setAllData(metadataLocks)

        prevMetadataLocksRef.current = metadataLocks
      }
    }
  }, [metadataLocks])

  const columnHelper = createColumnHelper()

  const columns = useMemo(
    () => [
      columnHelper.accessor((row, rowIndex) => rowIndex + 1, {
        header: '#'
      }),
      // the server sends no time of its own for a lock (dbhelper.MetaDataLock): its holder's
      // thread here, its duration in Lock Time(ms)
      columnHelper.accessor((row) => row.threadId, {
        id: 'thread',
        header: 'Thread',
        sortingFn: numericSort
      }),
      columnHelper.accessor((row) => row.lockMode.String, {
        header: 'Lock Mode'
      }),
      columnHelper.accessor((row) => row.lockDuration.String, {
        header: 'Duration'
      }),
      columnHelper.accessor((row) => row.lockTimeMs?.Int64, {
        sortingFn: numericSort,
        header: 'Lock Time(ms)'
      }),
      columnHelper.accessor((row) => row.lockType.String, {
        header: 'Lock Type'
      }),
      columnHelper.accessor((row) => row.lockCatalog.String, {
        header: 'Catalog'
      }),
      columnHelper.accessor((row) => row.lockSchema.String, {
        header: 'Schema'
      }),
      columnHelper.accessor((row) => row.lockName.String, {
        header: 'Table'
      })
    ],
    []
  )
  return (
    <VStack className={styles.contentContainer}>
      <Flex className={styles.actions}>
        <Toolbar clusterName={clusterName} tab='metadataLocks' dbId={dbId} selectedDBServer={selectedDBServer} />
      </Flex>
      <Box className={styles.tableContainer}>
        <DataGrid key='metadata' heading='Metadata locks' data={allData} columns={columns} storageKey='serverMetadataLocksColumns' countLabel='locks' />
      </Box>
    </VStack>
  )
}

export default MetadataLocks
