import React, { useCallback, useMemo, useState } from 'react'
import { Box, Flex, Slider, SliderFilledTrack, SliderThumb, SliderTrack, Text, Tooltip } from '@chakra-ui/react'
import { useDispatch, useSelector } from 'react-redux'
import PropTypes from 'prop-types'
import { setAppSetting } from '../../redux/settingsSlice'
import { getUnitRatios } from '../../utility/unitRatios'
import { convertSize } from '../../utility/common'
import Gauge from '../Gauge'
import ConfirmModal from '../Modals/ConfirmModal'
import styles from './styles.module.scss'

// AppResources: the sizing of one app (its plan: its template's prov-app-* values and its own
// overrides), edited with the App Unit slider (unit mode) or the memory, disk and cores gauges
// (manual mode), through the app's setting API (apps/{app}/settings/actions/set). The app page's
// Resources row and Configs > Apps > <type> > Resources: one component for both.

function AppUnitSlider({ value, min, max, step, isDisabled, formatFn, onChange }) {
  const [draft, setDraft] = useState(null)
  const [showTooltip, setShowTooltip] = useState(false)
  const current = draft !== null ? draft : value
  const safeMin = min > 0 ? min : 1
  const safeMax = max > safeMin ? max : safeMin + 256

  return (
    <Box w='100%'>
      <Flex justify='space-between' mb={1}>
        <Text fontSize='sm' fontWeight='bold' color='var(--text-color)'>App Unit</Text>
        <Text fontSize='sm' fontWeight='semibold' color='var(--text-color)'>{formatFn(current)}</Text>
      </Flex>
      <Slider
        min={safeMin}
        max={safeMax}
        step={step > 0 ? step : 1}
        value={Math.max(current, safeMin)}
        isDisabled={isDisabled}
        onChange={(v) => setDraft(v)}
        onMouseEnter={() => setShowTooltip(true)}
        onMouseLeave={() => setShowTooltip(false)}
        onChangeEnd={(v) => {
          setDraft(null)
          if (v !== value && onChange) onChange(v)
        }}
      >
        <SliderTrack h='8px' borderRadius='full' bg='gray.200'>
          <SliderFilledTrack bg='teal.400' />
        </SliderTrack>
        <Tooltip label={formatFn(current)} placement='top' isOpen={showTooltip || draft !== null} hasArrow>
          <SliderThumb boxSize={5} bg='teal.500' />
        </Tooltip>
      </Slider>
      <Flex justify='space-between' mt={1}>
        <Text fontSize='9px' color='gray.500'>{safeMin} App Unit</Text>
        <Text fontSize='9px' color='gray.500'>{safeMax} App Unit</Text>
      </Flex>
    </Box>
  )
}

AppUnitSlider.propTypes = {
  value: PropTypes.number,
  min: PropTypes.number,
  max: PropTypes.number,
  step: PropTypes.number,
  isDisabled: PropTypes.bool,
  formatFn: PropTypes.func,
  onChange: PropTypes.func,
}

function AppResources({ clusterName, appId, appConfig, config, user }) {
  const dispatch = useDispatch()
  const {
    provAppSizingMode: appSizingMode = '', provAppCpuCores = '', provAppMemory = '', provAppDiskSize = '', appStateful = false
  } = appConfig || {}
  // Effective mode resolution mirrors backend logic:
  // 1) app override when cluster allows it
  // 2) cluster mode when set
  // 3) existing app-stamped mode when cluster mode is unset
  // 4) legacy when neither is set
  const clusterSizingMode = config?.provAppSizingMode || ''
  const provAppSizingMode = appSizingMode || clusterSizingMode
  const isUnitMode = provAppSizingMode === 'unit'
  // Cluster policy says "unit" but this app itself is not explicitly unit-managed yet.
  // Preserve raw stored values on read; the first unit-based write normalizes them.
  const isLegacyAppInUnitCluster = isUnitMode && appSizingMode !== 'unit'

  // 1 unit = the manager's ratio of the app's PROFILE (resource-manager-ratio-apu, or
  // -dbu when the app is stateful), never a number typed here.
  const clusterData = useSelector((state) => state.cluster?.clusterData)
  const ratios = getUnitRatios(clusterData)
  const unitRatio = appStateful ? ratios.database : ratios.compute
  const unitName = appStateful ? 'DBU' : 'APU'
  const baseCore = unitRatio.coresPerUnit || 1
  const baseMem = unitRatio.memMBPerUnit || 1
  const baseDisk = unitRatio.diskGBPerUnit || 1

  // Derive unit from raw stored resources (used for legacy apps that haven't been normalised yet).
  const derivedUnitFromResources = useMemo(() => {
    const cores = parseInt(provAppCpuCores) || 0
    const memMB = parseFloat(convertSize(provAppMemory, 'M', 'M')) || 0
    const diskGB = parseFloat(convertSize(provAppDiskSize, 'G', 'G')) || 0
    if (!cores && !memMB && !diskGB) return 1
    return Math.max(1, Math.ceil(Math.max(
      cores ? cores / baseCore : 0,
      memMB ? memMB / baseMem : 0,
      diskGB ? diskGB / baseDisk : 0
    )))
  }, [provAppCpuCores, provAppMemory, provAppDiskSize, baseCore, baseMem, baseDisk])

  // The unit count is DERIVED from the declared shape, never stored (tracked in graphite
  // as apu.<cluster>.<app>.plan_apu / plan_dbu). The slider is a sizing helper: it writes
  // the three prov-app-* values at the ratio through the prov-app-units setting.
  const maxAppUnit = 256
  const sliderDisplayValue = derivedUnitFromResources || 1

  // the slider's label: at rest the app's plan and its declared shape (its template and overrides,
  // the numbers of the plan table), while dragged the shape the chosen units would set
  const declaredLabel = useMemo(() => {
    const memMB = parseFloat(convertSize(provAppMemory, 'M', 'M')) || 0
    const mem = memMB >= 1024 ? `${+(memMB / 1024).toFixed(1)}GB` : `${memMB}MB`
    const disk = parseFloat(convertSize(provAppDiskSize, 'G', 'G')) || 0
    return `${parseInt(provAppCpuCores) || 0} cores, ${mem} mem, ${disk}GB disk per instance`
  }, [provAppCpuCores, provAppMemory, provAppDiskSize])
  const formatAppUnit = useCallback((unit) => {
    const mem = unit * baseMem
    const memLabel = mem >= 1024 ? `${mem / 1024}GB` : `${mem}MB`
    return `${unit} ${unitName} — ${unit * baseCore} cores, ${memLabel} mem, ${unit * baseDisk}GB disk per instance`
  }, [unitName, baseCore, baseMem, baseDisk])

  const sliderLabel = useCallback(
    (unit) =>
      unit === sliderDisplayValue
        ? `${unit} ${unitName} planned — declared ${declaredLabel}`
        : `set ${formatAppUnit(unit)}`,
    [sliderDisplayValue, unitName, declaredLabel, formatAppUnit]
  )


  const [appUnitConfirmState, setAppUnitConfirmState] = useState({ isOpen: false, title: '', handler: null })
  const closeAppUnitConfirm = useCallback(() => setAppUnitConfirmState({ isOpen: false, title: '', handler: null }), [])

  return (
    <>
    <Flex direction='column' gap={4} w='100%'>
      {isUnitMode && isLegacyAppInUnitCluster && (
        <Text fontSize='xs' color='orange.500'>
          Legacy resource values preserved. The next unit edit snaps this app onto whole {unitName} (derived: {derivedUnitFromResources} {unitName}).
        </Text>
      )}
      <AppUnitSlider
        isDisabled={user?.grants['app-config'] == false}
        value={sliderDisplayValue}
        min={1}
        max={maxAppUnit}
        step={1}
        formatFn={sliderLabel}
        onChange={(unit) => {
          const needsModeSwitch = provAppSizingMode !== 'unit'
          setAppUnitConfirmState({
            isOpen: true,
            title: needsModeSwitch
              ? `Switch to unit sizing: ${formatAppUnit(unit)} (reprovision needed)`
              : `Confirm ${formatAppUnit(unit)} (reprovision needed)`,
            handler: () => {
              const saveUnits = () => dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-units', value: unit }))
              if (needsModeSwitch) {
                dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-sizing-mode', value: 'unit' })).unwrap().then(saveUnits)
              } else {
                saveUnits()
              }
            }
          })
        }}
      />
      <Flex className={styles.resources} flexWrap='wrap'>
        <Gauge
          isDisabled={user?.grants['app-config'] == false}
          minValue={256}
          maxValue={262144}
          value={parseFloat(convertSize(provAppMemory, 'M', 'M')) || 0}
          text={'Memory'}
          width={150}
          height={105}
          hideMinMax={false}
          showStep={true}
          step={256}
          appendTextToValue='MB'
          handleStepChange={(value) => {
            const needsModeSwitch = provAppSizingMode !== 'manual'
            const memLabel = value >= 1024 ? `${value / 1024}GB` : `${value}MB`
            setAppUnitConfirmState({
              isOpen: true,
              title: needsModeSwitch ? `Switch to Manual — set memory to ${memLabel}` : `Confirm memory change to ${memLabel}`,
              handler: () => {
                const save = () => dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-memory', value: String(value) }))
                if (needsModeSwitch) {
                  dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-sizing-mode', value: 'manual' })).unwrap().then(save)
                } else { save() }
              }
            })
          }}
        />
        <Gauge
          isDisabled={user?.grants['app-config'] == false}
          minValue={1}
          maxValue={10000}
          value={parseFloat(convertSize(provAppDiskSize, 'G', 'G')) || 0}
          text={'Disk size'}
          width={150}
          height={105}
          hideMinMax={false}
          showStep={true}
          step={10}
          appendTextToValue='GB'
          handleStepChange={(value) => {
            const needsModeSwitch = provAppSizingMode !== 'manual'
            setAppUnitConfirmState({
              isOpen: true,
              title: needsModeSwitch ? `Switch to Manual — set disk to ${value}GB` : `Confirm disk size change to ${value}GB`,
              handler: () => {
                const save = () => dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-disk-size', value: String(value) }))
                if (needsModeSwitch) {
                  dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-sizing-mode', value: 'manual' })).unwrap().then(save)
                } else { save() }
              }
            })
          }}
        />
        <Gauge
          isDisabled={user?.grants['app-config'] == false}
          minValue={1}
          maxValue={256}
          value={parseInt(provAppCpuCores) || 0}
          text={'Cores'}
          width={150}
          height={105}
          hideMinMax={false}
          showStep={true}
          step={1}
          handleStepChange={(value) => {
            const needsModeSwitch = provAppSizingMode !== 'manual'
            setAppUnitConfirmState({
              isOpen: true,
              title: needsModeSwitch ? `Switch to Manual — set cores to ${value}` : `Confirm CPU cores change to ${value}`,
              handler: () => {
                const save = () => dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-cpu-cores', value: String(value) }))
                if (needsModeSwitch) {
                  dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-sizing-mode', value: 'manual' })).unwrap().then(save)
                } else { save() }
              }
            })
          }}
        />
      </Flex>
    </Flex>
      <ConfirmModal
        isOpen={appUnitConfirmState.isOpen}
        closeModal={closeAppUnitConfirm}
        title={appUnitConfirmState.title}
        onConfirmClick={() => {
          appUnitConfirmState.handler?.()
          closeAppUnitConfirm()
        }}
      />
    </>
  )
}

AppResources.propTypes = {
  clusterName: PropTypes.string,
  appId: PropTypes.string,
  appConfig: PropTypes.object,
  config: PropTypes.object,
  user: PropTypes.object
}

export default AppResources
