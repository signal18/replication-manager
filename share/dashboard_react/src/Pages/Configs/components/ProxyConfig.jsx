import React, { useState } from 'react'
import styles from '../styles.module.scss'
import TableType2 from '../../../components/TableType2'
import ConfirmModal from '../../../components/Modals/ConfirmModal'
import Gauge from '../../../components/Gauge'
import RMSwitch from '../../../components/RMSwitch'
import { Box, Flex, Text, VStack } from '@chakra-ui/react'
import ConfigFragments from './ConfigFragments'
import { useDispatch, useSelector } from 'react-redux'
import { setSetting, switchSetting, changePlanUnits } from '../../../redux/settingsSlice'
import RMSlider from '../../../components/Sliders/RMSlider'
import { convertSize } from '../../../utility/common'

// the Proxies tab's sub-tabs (#2268): part 'resources' = System Resources (the settings), 'fragments' =
// the config fragments (ConfigFragments, the one view of every configurator type's fragments)

function ProxyConfig({ selectedCluster, user, part }) {
  const dispatch = useDispatch()
  const clusterProxies = useSelector((state) => state.cluster.clusterProxies)
  const nProx = clusterProxies?.length || 1
  const apuPerProxy = parseInt(selectedCluster?.config?.provProxyApu) || 2
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(null)
  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmTitle('')
    setConfirmHandler(null)
  }

  // {
  //   key: 'Generate All Proxy Config Files',
  //   value: (
  //     <RMIconButton icon={HiRefresh} onClick={() => {
  //       setConfirmTitle('Confirm generate Proxy Config from configurator settings to monitor datadir?');
  //       setIsConfirmModalOpen(true)
  //       setConfirmHandler(() => () => dispatch(generateAllConfig({ clusterName: selectedCluster?.name, type: 'proxy'})))
  //     }} />
  //   )
  // },

  const dataObject = [
    {
      clusterSetting: 'prov-proxy-start-fetch-config',
      key: 'Proxy Start Fetch Config',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provProxyStartFetchConfig}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-proxy-start-fetch-config?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-proxy-start-fetch-config' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-proxy-single-failover',
      key: 'Single Proxy Failover',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provProxySingleFailover}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-proxy-single-failover? It applies when the proxy is provisioned.'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-proxy-single-failover' }))
          }
        />
      )
    },
    {
      key: 'Application Units (APU)',
      value: (
        <Box w='100%'>
          <Flex justify='space-between' mb={1} align='start'>
            <Box>
              <Text fontSize='sm' fontWeight='bold' color='var(--text-color)'>Application Units (APU) — per proxy</Text>
              <Text fontSize='11px' color='gray.500'>1 APU = 1 core · 1 GB · 10 GB</Text>
            </Box>
            <Text fontSize='sm' fontWeight='semibold' color='var(--text-color)'>
              {apuPerProxy} APU/proxy · plan {apuPerProxy * nProx} APU ({nProx} prox{nProx > 1 ? 'ies' : 'y'})
            </Text>
          </Flex>
          <RMSlider
            value={apuPerProxy}
            min={1}
            max={64}
            isDisabled={user?.grants['cluster-settings'] == false}
            confirmTitle='Confirm per-proxy APU reservation (technical resource contract) to: '
            onChange={(val) => {
              const delta = val - apuPerProxy
              if (delta !== 0) {
                dispatch(changePlanUnits({ clusterName: selectedCluster?.name, unit: 'APU', delta }))
              }
            }}
          />
        </Box>
      )
    },
    {
      key: 'Resources',
      value: (
        <Flex className={styles.resources}>
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={1}
            maxValue={25600}
            value={convertSize(selectedCluster?.config?.provProxyMemory, "M", "M")}
            text={'Memory'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={256}
            appendTextToValue='MB'
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm proxy memory change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-proxy-memory',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={1}
            maxValue={10000}
            value={convertSize(selectedCluster?.config?.provProxyDiskSize, "G", "G")}
            text={'Disk size'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={10}
            appendTextToValue='GB'
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm proxy disk size change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-proxy-disk-size',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={1}
            maxValue={256}
            value={selectedCluster?.config?.provProxyCpuCores}
            text={'Cores'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={1}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm proxy cpu cores change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-proxy-cpu-cores',
                      value: value
                    })
                  )
              )
            }}
          />
        </Flex>
      )
    }
  ]
  return (
    <VStack>
      {part === 'fragments' ? (
        <ConfigFragments selectedCluster={selectedCluster} user={user} type='proxy' />
      ) : (
        <TableType2 dataArray={dataObject} className={styles.table} />
      )}
      {isConfirmModalOpen && (
        <ConfirmModal
          isOpen={isConfirmModalOpen}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          onConfirmClick={() => {
            console.log('onConfirmClick clicked', confirmHandler)
            confirmHandler()
            closeConfirmModal()
          }}
        />
      )}
    </VStack>
  )
}

export default ProxyConfig
