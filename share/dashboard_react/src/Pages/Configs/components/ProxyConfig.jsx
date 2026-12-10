import React, { useEffect, useState } from 'react'
import styles from '../styles.module.scss'
import TableType2 from '../../../components/TableType2'
import ConfirmModal from '../../../components/Modals/ConfirmModal'
import Gauge from '../../../components/Gauge'
import RMSwitch from '../../../components/RMSwitch'
import { Box, Flex, HStack, Text, VStack } from '@chakra-ui/react'
import AddRemovePill from '../../../components/AddRemovePill'
import ConfigFragments from './ConfigFragments'
import { addProxyTag, dropProxyTag } from '../../../redux/configSlice'
import { useDispatch, useSelector } from 'react-redux'
import { setSetting, switchSetting, changePlanUnits } from '../../../redux/settingsSlice'
import RMSlider from '../../../components/Sliders/RMSlider'
import { convertSize } from '../../../utility/common'

// the Proxies tab's sub-tabs (#2268): part 'resources' = System Resources (every row but the config
// fragments), 'available' / 'used' = the config fragments to add / in use; no part shows it all
const FRAGMENT_ROWS = ['Manage Config Fragments']
const partRows = (rows, part) => (!part ? rows : rows.filter((row) => !FRAGMENT_ROWS.includes(row.key)))

function ProxyConfig({ selectedCluster, user, part }) {
  const dispatch = useDispatch()
  const clusterProxies = useSelector((state) => state.cluster.clusterProxies)
  const nProx = clusterProxies?.length || 1
  const apuPerProxy = parseInt(selectedCluster?.config?.provProxyApu) || 2
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(null)
  const [availableTags, setAvailableTags] = useState([])
  const [usingTags, setUsingTags] = useState([])
  useEffect(() => {
    if (selectedCluster?.configurator?.modules?.proxy?.catalogue?.length > 0) {
      setAvailableTags(selectedCluster.configurator.modules.proxy.catalogue)
    }
  }, [selectedCluster?.configurator?.modules?.proxy?.catalogue])

  useEffect(() => {
    if (selectedCluster?.configurator?.modules?.proxy?.tags?.length > 0) {
      setUsingTags(selectedCluster.configurator.modules.proxy.tags)
    }
  }, [selectedCluster?.configurator?.modules?.proxy?.tags])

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

  // the config fragments (proxy tags): the Proxies tab's Available / Used Fragments sub-tabs (#2268)
  const availableFragments = (
    <HStack className={styles.tags}>
      {availableTags.map((tag) => {
        const isAdded = usingTags.find((x) => x.name === tag.name)
        if (isAdded) {
          return null
        }
        return (
          <AddRemovePill
            isDisabled={user?.grants['proxy-config-flag'] == false}
            text={tag.name}
            onAdd={(title) => {
              setConfirmTitle(title)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () => dispatch(addProxyTag({ clusterName: selectedCluster?.name, tag: tag.name }))
              )
            }}
          />
        )
      })}
    </HStack>
  )
  const usedFragments = (
    <HStack className={`${styles.tags} `}>
      {usingTags.map((tag) => {
        return (
          <AddRemovePill
            isDisabled={user?.grants['proxy-config-flag'] == false}
            text={tag}
            onRemove={(title) => {
              setConfirmTitle(title)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () => dispatch(dropProxyTag({ clusterName: selectedCluster?.name, tag: tag }))
              )
            }}
            used={true}
          />
        )
      })}
    </HStack>
  )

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
      key: 'Manage Config Fragments',
      value: (
        <VStack className={styles.configTagContainer}>
          <VStack className={`${styles.availableTags} ${styles.proxyTags}`}>
            <h4 className={styles.sectionTitle}>{'Available Config Fragments'}</h4>
            {availableFragments}
          </VStack>
          <VStack className={`${styles.addedTags} ${styles.proxyTags}`}>
            <h4 className={styles.sectionTitle}>{'Used Config Fragments'}</h4>
            {usedFragments}
          </VStack>
        </VStack>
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
        <Box className={styles.configTagContainer}>
          <ConfigFragments
            clusterName={selectedCluster?.name}
            type='proxy'
            module={selectedCluster?.configurator?.modules?.proxy}
            canEdit={user?.grants?.['proxy-config-flag'] !== false}
            onAdd={(tag) => dispatch(addProxyTag({ clusterName: selectedCluster?.name, tag }))}
            onRemove={(tag) => dispatch(dropProxyTag({ clusterName: selectedCluster?.name, tag }))}
          />
        </Box>
      ) : part === 'available' || part === 'used' ? (
        <Box className={styles.fragmentPanel}>{part === 'available' ? availableFragments : usedFragments}</Box>
      ) : (
        <TableType2 dataArray={partRows(dataObject, part)} className={styles.table} />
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
