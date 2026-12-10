import { Box, Flex } from '@chakra-ui/react'
import React, { useState } from 'react'
import styles from './styles.module.scss'
import { useDispatch } from 'react-redux'
import TableType2 from '../../components/TableType2'
import { setSetting } from '../../redux/settingsSlice'
import TextForm from '../../components/TextForm'
import RMIconButton from '../../components/RMIconButton'
import CommonModal from '../../components/Modals/CommonModal'
import modalStyles from '../../components/Modals/styles.module.scss'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { HiQuestionMarkCircle } from 'react-icons/hi'

// The cluster's benchmark settings (sysbench-*): the defaults of a benchmark run (the dashboard's
// run form overrides the test, threads, time and tables of one run). Nothing runs from here.
function BenchmarkSettings({ selectedCluster, user }) {
  const dispatch = useDispatch()
  const [action, setAction] = useState({ title: '', body: <></> })
  const [isOpen, setIsOpen] = useState(false)
  const conf = selectedCluster?.config || {}
  const name = selectedCluster?.name
  const readOnly = user?.grants['cluster-settings'] == false
  const h = (content, title) => (
    <RMIconButton
      icon={HiQuestionMarkCircle}
      onClick={() => {
        setAction({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
        setIsOpen(true)
      }}
      iconFontsize='1rem'
      variant='ghost'
      style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }}
    />
  )
  const row = (setting, key, value, help, pattern = '^[0-9]+$') => ({
    clusterSetting: setting,
    key,
    help: h(help, key),
    value: (
      <TextForm
        value={String(value ?? '')}
        regexPattern={pattern}
        isDisabled={readOnly}
        confirmTitle={`Confirm ${setting} to `}
        onSave={(v) => dispatch(setSetting({ clusterName: name, setting, value: v }))}
      />
    )
  })
  const dataObject = [
    row('sysbench-test', 'Test', conf.sysbenchBinaryTest, '**Test**\n\nThe sysbench test of a run (oltp_read_write, tpcc ...).\n\nConfig: `sysbench-test`', '^[a-z0-9_]+$'),
    row('sysbench-threads', 'Threads', conf.sysbenchThreads, '**Threads**\n\nThe client threads of a run.\n\nConfig: `sysbench-threads`'),
    row('sysbench-time', 'Time (s)', conf.sysbenchTime, '**Time**\n\nThe seconds a run lasts. Each run reads it when it starts: a change during a run applies to the next one. Stop ends a running benchmark.\n\nConfig: `sysbench-time`'),
    row('sysbench-tables', 'Tables', conf.sysbenchTables, '**Tables**\n\nThe number of TPC-C table sets (order_line1, order_line2 ...); each set holds its own warehouses.\n\nConfig: `sysbench-tables`'),
    row('sysbench-scale', 'Scale', conf.sysbenchScale, '**Scale**\n\nThe warehouses in each set: about 300,000 order lines and 100,000 stock rows per warehouse.\n\nConfig: `sysbench-scale`')
  ]
  return (
    <Flex direction='column'>
      <TableType2 dataArray={dataObject} className={styles.tableWithHelp} helpColumn={true} />
      {isOpen && <CommonModal title={action.title} body={action.body} isOpen={isOpen} closeModal={() => setIsOpen(false)} />}
    </Flex>
  )
}

export default BenchmarkSettings
