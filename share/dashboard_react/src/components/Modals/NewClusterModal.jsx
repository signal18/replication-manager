import {
  FormControl,
  FormErrorMessage,
  FormLabel,
  Input,
  Modal,
  ModalBody,
  ModalCloseButton,
  ModalContent,
  ModalFooter,
  ModalHeader,
  ModalOverlay,
  Stack,
  Text,
  Link
} from '@chakra-ui/react'
import React, { useEffect, useMemo, useState } from 'react'
import { useDispatch } from 'react-redux'
import { addCluster } from '../../redux/globalClustersSlice'
import formsSpec from '../../../../assistant/forms.json'
import { checkField, formField, prefillValues } from '../../utility/formSpec'
import Dropdown from '../Dropdown'
import RMButton from '../RMButton'
import { useTheme } from '../../ThemeProvider'
import parentStyles from './styles.module.scss'
import TableType2 from '../TableType2'
import { orchestratorChoices } from '../../utility/orchestrator'
import { addClusterShard } from '../../redux/clusterSlice'

function NewClusterModal({ plans, orchestrators, defaultOrchestrator, isOpen, closeModal, clusterHead = '', initialValues = null }) {
  const dispatch = useDispatch()
  const { theme } = useTheme()
  const [orchestratorOptions, setOrchestratorOptions] = useState([])
  const [planOptions, setPlanOptions] = useState([])
  const [planDetails, setPlanDetails] = useState(null)
  const [clusterName, setClusterName] = useState('')
  const [orchestrator, setOrchestrator] = useState(defaultOrchestrator)
  const [plan, setPlan] = useState('')
  const [clusterNameError, setClusterNameError] = useState('')
  const [orchestratorError, setOrchestratorError] = useState('')
  const [planError, setPlanError] = useState('')

  // the values Vigie's chat asked (the window's own fields): the user reviews them here
  useEffect(() => {
    if (!isOpen) return
    const pre = prefillValues(formsSpec, 'new-cluster', initialValues)
    if (pre.clusterName) setClusterName(pre.clusterName)
    if (pre.orchestrator) setOrchestrator(pre.orchestrator)
    if (pre.plan) {
      setPlan(pre.plan)
      setPlanDetails((plans || []).find((obj) => obj.plan === pre.plan) || null)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isOpen, initialValues])

  // the fields and their checks: share/assistant/forms.json, the questions Vigie's chat asks too
  const handleCreateNewCluster = () => {
    setClusterNameError('')
    setOrchestratorError('')

    const nameError = checkField(formField(formsSpec, 'new-cluster', 'clusterName'), clusterName)
    if (nameError) {
      setClusterNameError(nameError)
      return
    }

    const orchestratorCheck = checkField(formField(formsSpec, 'new-cluster', 'orchestrator'), orchestrator === 0 ? '' : orchestrator)
    if (orchestratorCheck) {
      setOrchestratorError(orchestratorCheck)
      return
    }

    if (clusterHead != "") {
      dispatch(addClusterShard({ clusterHead, clusterShard: clusterName, formdata: { orchestrator, plan } }))
    } else {
      dispatch(addCluster({ clusterName, formdata: { orchestrator, plan } }))
    }
    closeModal()
  }

  // the blocks as "name (type)", then the enabled types; the default preselected (#2657)
  const getOrchestratorOptions = (orcs = []) => [{ name: "No Orchestrator", value: '' }, ...orchestratorChoices(orcs)]
  const getPlanOptions = (plist = []) => [{ name: "No Plan", value: '' } ,...plist?.map((obj) => ({ name: obj.plan, value: obj.plan }))]

  const onPlanChange = (option) => {
    setPlan(option.value)
    setPlanDetails(plans.find((obj) => obj.plan === option.value))
    // console.log(plans,option)
  }

  useEffect(() => {
    if (orchestrators) setOrchestratorOptions(getOrchestratorOptions(orchestrators));
    if (plans) setPlanOptions(getPlanOptions(plans));
  },[plans,orchestrators])

  const dataObject = useMemo(() => planDetails ? [
    {
      key: 'Plan',
      value: planDetails?.plan
    },
    {
      key: 'DB Memory',
      value: planDetails?.dbmemory
    },
    {
      key: 'DB Core(s)',
      value: planDetails?.dbcores
    },
    {
      key: 'DB Data Size',
      value: planDetails?.dbdatasize
    },
    {
      key: 'DB System Size',
      value: planDetails?.dbSystemSize
    },
    {
      key: 'DB IOPS',
      value: planDetails?.dbiops
    },
    {
      key: 'DB CPU Freq',
      value: planDetails?.dbcpufreq
    },
    {
      key: 'Proxy Core(s)',
      value: planDetails?.prxcores
    },
    {
      key: 'Proxy Data Size',
      value: planDetails?.prxdatasize
    },
    {
      key: 'Infra Cost',
      value: planDetails?.infracost
    },
    {
      key: 'License Cost',
      value: planDetails?.licencecost
    },
    {
      key: 'DBA Cost',
      value: planDetails?.dbacost
    },
    {
      key: 'Sys Cost',
      value: planDetails?.syscost
    },
    {
      key: 'Devise',
      value: planDetails?.devise
    }
  ]: [], [planDetails])

  return (
    <Modal isOpen={isOpen} size={"lg"} onClose={closeModal}>
      <ModalOverlay />
      <ModalContent className={theme === 'light' ? parentStyles.modalLightContent : parentStyles.modalDarkContent}>
        <ModalHeader>{clusterHead ? `Sharded cluster (Spider) of ${clusterHead}` : 'New Cluster'}</ModalHeader>
        <ModalCloseButton />
        <ModalBody>
          <Stack spacing='5'>
            {clusterHead && (
              <Text fontSize='sm'>
                A new cluster whose masters become a shard of {clusterHead}: a Spider proxy federates each table across the shards' masters and keeps the federation pointed at the new master after a failover or switchover.{' '}
                <Link href='https://docs.signal18.io/architecture/topologies/sharding' isExternal textDecoration='underline'>Sharding documentation</Link>
              </Text>
            )}
            <FormControl isInvalid={clusterNameError}>
              <FormLabel htmlFor='clustername'>Cluster Name</FormLabel>
              <Input id='clustername' type='text' isRequired={true} value={clusterName} onChange={(e) => setClusterName(e.target.value)} />
              <FormErrorMessage>{clusterNameError}</FormErrorMessage>
            </FormControl>
            <FormControl isInvalid={orchestratorError}>
              <FormLabel htmlFor='plan'>Orchestrator</FormLabel>
              <Dropdown
                id='orchestrator'
                isMenuPortalTarget={false}
                onChange={(option) => {
                  setOrchestrator(option.value)
                }}
                selectedValue={defaultOrchestrator}
                options={orchestratorOptions}
                className={parentStyles.fullWidth}
              />
              <FormErrorMessage>{orchestratorError}</FormErrorMessage>
            </FormControl>
            <FormControl isInvalid={planError}>
              <FormLabel htmlFor='plan'>Cluster Plan</FormLabel>
              <Dropdown
                id='plan'
                isMenuPortalTarget={false}
                onChange={(option) => {
                  onPlanChange(option)
                }}
                options={planOptions}
                className={parentStyles.fullWidth}
              />
              <FormErrorMessage>{planError}</FormErrorMessage>
            </FormControl>
            { planDetails && (<TableType2 dataArray={dataObject} className={parentStyles.table} />) }
          </Stack>
        </ModalBody>

        <ModalFooter gap={3} margin='auto'>
          <RMButton colorScheme='blue' size='medium' variant='outline' onClick={closeModal}>
            No
          </RMButton>
          <RMButton onClick={handleCreateNewCluster} size='medium'>
            Yes
          </RMButton>
        </ModalFooter>
      </ModalContent>
    </Modal>
  )
}

export default NewClusterModal
