import {
  Checkbox,
  Flex,
  FormControl,
  FormErrorMessage,
  FormHelperText,
  FormLabel,
  Input,
  Modal,
  ModalBody,
  ModalCloseButton,
  ModalContent,
  ModalFooter,
  ModalHeader,
  ModalOverlay,
  Stack
} from '@chakra-ui/react'
import { useEffect, useMemo, useReducer } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { addServer, connectDockerRegistry } from '../../redux/clusterSlice'
import Dropdown from '../Dropdown'
import RMButton from '../RMButton'
import { useTheme } from '../../ThemeProvider'
import parentStyles from './styles.module.scss'
import PasswordControl from '../PasswordControl'
import RMIconButton from '../RMIconButton'
import { HiRefresh } from 'react-icons/hi'
import { refreshAppTemplateRepo } from '../../redux/globalClustersSlice'
import PropTypes from 'prop-types'
import formsSpec from '../../../../assistant/forms.json'
import { checkField, formField, prefillValues } from '../../utility/formSpec'

const parsePortValue = (value) => {
  if (value === undefined || value === null || value === '') return null
  const parsed = Number(value)
  return Number.isInteger(parsed) && parsed > 0 && parsed <= 65535 ? parsed : null
}

const parseFirstHostPort = (hosts) => {
  if (!hosts || typeof hosts !== 'string') return null
  const firstHost = hosts.split(',').map((item) => item.trim()).find(Boolean)
  if (!firstHost) return null

  const match = firstHost.match(/:(\d+)$/)
  if (!match) return null

  return parsePortValue(match[1])
}

const initialState = {
  formData: {
    host: '',
    port: '',
    monitorType: '',
    dockerImage: '',
    tag: '',
    monitorOnly: false,
    dockerRegistry: {
      private: false,
      authType: 'password',
      url: '',
      username: '',
      password: '',
      template: ''
    },
  },
  serviceRepos: [],
  templateOptions: [],
  tagOptions: [],
  errors: {
    monitorType: '',
    host: '',
    port: '',
    dockerImage: '',
    registryUrl: '',
    dockerUser: '',
    dockerPassword: '',
  }
}

const formReducer = (state, action) => {
  switch (action.type) {
    case 'SET_FORM_DATA':
      return { ...state, formData: { ...state.formData, ...action.payload } }
    case 'SET_SERVICE_REPOS':
      return { ...state, serviceRepos: action.payload }
    case 'SET_TEMPLATE_OPTIONS':
      return { ...state, templateOptions: action.payload }
    case 'SET_TAG_OPTIONS':
      return { ...state, tagOptions: action.payload }
    case 'FILL_VERSION_DROPDOWN': {
      const selectedType = action.payload?.type || ''
      const defaultPort = action.payload?.defaultPort
      const repolist = selectedType === 'shardproxy' ? 'mariadb' : selectedType
      const repo = state.serviceRepos.find((r) => r.name === repolist)
      const template = selectedType === 'app' ? state.formData.dockerRegistry.template : ''

      return {
        ...state,
        formData: {
          ...state.formData,
          monitorType: selectedType,
          dockerImage: selectedType === 'app' ? state.formData.dockerImage : (repo?.image || ''),
          tag: '',
          port: defaultPort ?? state.formData.port,
          dockerRegistry: {
            ...state.formData.dockerRegistry,
            template
          }
        },
        tagOptions: repo?.options || []
      }
    }
    case 'SET_ERRORS':
      return { ...state, errors: { ...state.errors, ...action.payload } }
    case 'SET_PRIVATE_REGISTRY_USAGE':
      return {
        ...state,
        formData: {
          ...state.formData,
          dockerRegistry: {
            ...state.formData.dockerRegistry,
            private: action.payload,
            url: action.payload ? state.formData.dockerRegistry.url : '',
            username: action.payload ? state.formData.dockerRegistry.username : '',
            password: action.payload ? state.formData.dockerRegistry.password : ''
          }
        }
      }
    case 'SET_REGISTRY_CREDENTIALS':
      return {
        ...state,
        formData: {
          ...state.formData,
          dockerRegistry: {
            ...state.formData.dockerRegistry,
            ...action.payload
          }
        }
      }
    case 'SET_DOCKER_TEMPLATE':
      return {
        ...state,
        formData: {
          ...state.formData,
          dockerRegistry: {
            ...state.formData.dockerRegistry,
            template: action.payload || ''
          }
        }
      }
    case 'RESET_FORM':
      return {
        ...initialState,
        serviceRepos: state.serviceRepos,
        templateOptions: state.templateOptions,
        tagOptions: state.tagOptions,
      }
    case 'RESET':
      return initialState
    default:
      return state
  }
}

// the monitor types, the fields and their checks: share/assistant/forms.json, the list Vigie's chat
// asks from too (one list, T2)
const serviceTypes = formsSpec.monitorTypes

const authTypes = [
  { name: 'Password', value: 'password' },
  { name: 'Token', value: 'token' },
]

function NewServerModal({ clusterName, isOpen, closeModal, initialType = '', initialValues = null }) {
  const dispatch = useDispatch()
  const { theme } = useTheme()
  const { globalClusters: { monitor, clusters, appTemplatesByCluster, pendingThunks } } = useSelector((state) => state)
  const appTemplateNamesRaw = appTemplatesByCluster[clusterName]?.names
  const appTemplateNames = useMemo(() => appTemplateNamesRaw || [], [appTemplateNamesRaw])
  const templateRepoError = appTemplatesByCluster[clusterName]?.error
  const appTemplateRefreshPendingKey = useMemo(
    () => clusterName ? `globalClusters/refreshAppTemplateRepo:${clusterName}` : 'globalClusters/refreshAppTemplateRepo',
    [clusterName]
  )
  const isRefreshingAppTemplates = Boolean(pendingThunks?.[appTemplateRefreshPendingKey])
  const [formState, formDispatch] = useReducer(formReducer, initialState)
  const { formData, tagOptions, templateOptions, errors } = formState
  const { host, port, monitorType, dockerImage, tag, monitorOnly, dockerRegistry } = formData
  const { private: isPrivateRegistry, url, username, password, authType, template } = dockerRegistry
  const isAppMonitor = monitorType === 'app'
  const isPortReadOnly = Boolean(monitorType) && !isAppMonitor
  const selectedCluster = clusters?.find((cluster) => cluster?.name === clusterName)
  const clusterConfig = selectedCluster?.config || {}

  const getDefaultPortForType = (type) => {
    switch (type) {
      case 'mariadb':
      case 'mysql':
      case 'percona':
        return parseFirstHostPort(clusterConfig?.dbServersHosts) ?? 3306
      case 'proxysql':
        return parsePortValue(clusterConfig?.proxysqlPort) ?? 3306
      case 'maxscale':
        return parsePortValue(clusterConfig?.maxscalePort) ?? 6603
      case 'haproxy':
        return parsePortValue(clusterConfig?.haproxyWritePort) ?? parsePortValue(clusterConfig?.haproxyReadPort) ?? 3306
      case 'shardproxy':
        return parseFirstHostPort(clusterConfig?.shardproxyServers) ?? 3306
      case 'sphinx':
        return parsePortValue(clusterConfig?.sphinxSqlPort) ?? parsePortValue(clusterConfig?.sphinxPort) ?? 9306
      case 'extvip':
        return parsePortValue(clusterConfig?.provProxyRoutePort) ?? 3306
      default:
        return null
    }
  }

  useEffect(() => {
    if (monitor?.serviceRepos?.length > 0) {
      const repos = monitor?.serviceRepos.map(entry => ({
        name: entry.name,
        image: entry.image,
        options: entry.tags?.results?.map(tagItem => ({
          name: tagItem.name,
          value: `${entry.image}:${tagItem.name}`
        }))
      }))

      formDispatch({ type: 'SET_SERVICE_REPOS', payload: repos })
    }
  }, [monitor?.serviceRepos])

  useEffect(() => {
    const templates = (appTemplateNames || []).map(item => ({
      name: item,
      value: item
    }))

    formDispatch({ type: 'SET_TEMPLATE_OPTIONS', payload: [{ name: 'No Template', value: '' }, ...templates] })

    // only against a loaded list: a template prefilled before the list arrives is kept
    if (template && appTemplateNames.length > 0 && !appTemplateNames.includes(template)) {
      formDispatch({ type: 'SET_DOCKER_TEMPLATE', payload: '' })
    }
  }, [appTemplateNames, template])

  const handleCreateNewServer = () => {
    const monitorTypeError = checkField(formField(formsSpec, 'new-server', 'monitorType'), monitorType)
    const hostError = checkField(formField(formsSpec, 'new-server', 'host'), host)
    const parsedPort = Number(port)
    const portCheck = checkField(formField(formsSpec, 'new-server', 'port'), port)
    const portError = portCheck === ''
      ? ''
      : (isPortReadOnly
        ? 'Port could not be resolved from cluster config for this monitor type'
        : portCheck)

    const nextErrors = {
      monitorType: monitorTypeError,
      host: hostError,
      port: portError,
      dockerImage: '',
      registryUrl: '',
      dockerUser: '',
      dockerPassword: ''
    }

    if (isAppMonitor && !monitorOnly) {
      if (!template && (!dockerImage || dockerImage.trim().length === 0)) {
        nextErrors.dockerImage = 'Docker image is required'
      }

      if (isPrivateRegistry && (!url || url.trim().length === 0)) {
        nextErrors.registryUrl = 'Registry URL is required'
      }

      if (isPrivateRegistry && (!username || username.trim().length === 0)) {
        nextErrors.dockerUser = 'Username is required'
      }

      if (isPrivateRegistry && (!password || password.length === 0)) {
        nextErrors.dockerPassword = authType === 'token' ? 'Token is required' : 'Password is required'
      }
    }

    formDispatch({ type: 'SET_ERRORS', payload: nextErrors })

    if (Object.values(nextErrors).some((err) => Boolean(err))) {
      return
    }

    let finalTag = ''
    if (isAppMonitor && monitorOnly) {
      // monitor-only app: no image nor template, checked by its monitor mode, never provisioned
      finalTag = ''
    } else if (isAppMonitor && dockerImage && dockerImage.trim().length > 0) {
      finalTag = dockerImage.trim()
    } else if (tag && tag.length > 0) {
      finalTag = tag
    }

    dispatch(addServer({
      clusterName,
      host: host.trim(),
      port: parsedPort,
      monitorType,
      tag: finalTag,
      dockerRegistry: isAppMonitor && monitorOnly ? { ...dockerRegistry, private: false, template: '', monitorOnly: true } : dockerRegistry
    }))

    closeModal()
  }

  const handleDockerAuth = () => {
    const urlError = url?.length === 0 && isPrivateRegistry ? 'Registry URL is required' : ''
    const userError = username?.length === 0 && isPrivateRegistry ? 'User is required' : ''
    const passError = password?.length === 0 && isPrivateRegistry ? (authType === 'token' ? 'Token is required' : 'Password is required') : ''

    formDispatch({ type: 'SET_ERRORS', payload: { registryUrl: urlError, dockerUser: userError, dockerPassword: passError } })
    if (urlError || userError || passError) {
      return
    }

    dispatch(connectDockerRegistry({ clusterName, dockerRegistry })).then(() => {
      // no-op
    }, (error) => {
      formDispatch({ type: 'SET_ERRORS', payload: { dockerPassword: error.message } })
    })
  }

  const handleRefreshAppTemplates = () => {
    if (!clusterName || isRefreshingAppTemplates) {
      return
    }
    dispatch(refreshAppTemplateRepo({ clusterName, forceRefresh: true }))
  }

  useEffect(() => {
    if (!isOpen) {
      formDispatch({ type: 'RESET_FORM' })
    } else if (clusterName) {
      dispatch(refreshAppTemplateRepo({ clusterName, silent: true }))
    }
  }, [isOpen, clusterName, dispatch])

  // a type the opener set (Vigie's "Create an app in <cluster>": app), as if chosen in the list, and
  // the values Vigie's chat asked (the window's own fields only): the user reviews them here
  useEffect(() => {
    if (!isOpen) return
    const pre = prefillValues(formsSpec, initialType === 'app' ? 'new-app' : 'new-server', initialValues)
    const type = initialType || pre.monitorType
    if (type) {
      formDispatch({ type: 'FILL_VERSION_DROPDOWN', payload: { type, defaultPort: getDefaultPortForType(type) } })
    }
    if (pre.host || pre.port) {
      formDispatch({ type: 'SET_FORM_DATA', payload: { ...(pre.host ? { host: pre.host } : {}), ...(pre.port ? { port: pre.port } : {}) } })
    }
    if (pre.template) {
      formDispatch({ type: 'SET_DOCKER_TEMPLATE', payload: pre.template })
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isOpen, initialType, initialValues])

  return (
    <Modal isOpen={isOpen} onClose={closeModal}>
      <ModalOverlay />
      <ModalContent className={theme === 'light' ? parentStyles.modalLightContent : parentStyles.modalDarkContent}>
        <ModalHeader>{'New server'}</ModalHeader>
        <ModalCloseButton />
        <ModalBody>
          <Stack spacing='5'>
            <FormControl isInvalid={Boolean(errors.monitorType)}>
              <FormLabel htmlFor='monitorType'>Monitor type</FormLabel>
              <Dropdown
                id='monitorType'
                isMenuPortalTarget={false}
                onChange={(option) => {
                  const selectedType = option?.value || ''
                  const defaultPort = getDefaultPortForType(selectedType)
                  formDispatch({ type: 'FILL_VERSION_DROPDOWN', payload: { type: selectedType, defaultPort } })
                }}
                options={serviceTypes}
                selectedValue={monitorType}
              />
              <FormErrorMessage>{errors.monitorType}</FormErrorMessage>
            </FormControl>

            {isAppMonitor && (
              <FormControl>
                <Checkbox
                  isChecked={monitorOnly}
                  onChange={(e) => formDispatch({ type: 'SET_FORM_DATA', payload: { monitorOnly: e.target.checked } })}
                >
                  Monitor only
                </Checkbox>
                <FormHelperText>A service that runs elsewhere: no image, never provisioned. Choose how it is checked (port, ping, http, https, https + certificate) in the app settings.</FormHelperText>
              </FormControl>
            )}

            {isAppMonitor && monitorOnly ? null : isAppMonitor ? (
              <>
                <FormControl>
                  <Flex className={parentStyles.modalFieldWithAction}>
                    <FormLabel htmlFor='template' mb={0}>Template</FormLabel>
                    <RMIconButton
                      onClick={handleRefreshAppTemplates}
                      icon={HiRefresh}
                      tooltip={isRefreshingAppTemplates ? 'Refreshing templates from repository…' : 'Refresh templates from repository'}
                      isDisabled={isRefreshingAppTemplates || !clusterName}
                    />
                  </Flex>
                  <Dropdown
                    id='template'
                    isMenuPortalTarget={false}
                    onChange={(option) => { formDispatch({ type: 'SET_DOCKER_TEMPLATE', payload: option?.value }) }}
                    options={templateOptions}
                    selectedValue={template}
                  />
                  <FormHelperText color={templateRepoError ? 'red.400' : undefined}>
                    {isRefreshingAppTemplates
                      ? 'Refreshing templates from repository…'
                      : (templateRepoError || 'Choose a template from the repository, or leave this blank to provide a Docker image manually.')}
                  </FormHelperText>
                </FormControl>

                {!template && (
                  <FormControl isInvalid={Boolean(errors.dockerImage)}>
                    <FormLabel htmlFor='dockerImage'>Docker image</FormLabel>
                    <Input
                      id='dockerImage'
                      type='text'
                      isRequired={true}
                      value={dockerImage}
                      onChange={(e) => {
                        formDispatch({ type: 'SET_FORM_DATA', payload: { dockerImage: e.target.value } })
                        if (errors.dockerImage) {
                          formDispatch({ type: 'SET_ERRORS', payload: { dockerImage: '' } })
                        }
                      }}
                    />
                    <FormErrorMessage>{errors.dockerImage}</FormErrorMessage>
                  </FormControl>
                )}
              </>
            ) : (
              <FormControl>
                <FormLabel htmlFor='tag'>Docker Version</FormLabel>
                <Dropdown
                  id='tag'
                  isMenuPortalTarget={false}
                  onChange={(option) => { formDispatch({ type: 'SET_FORM_DATA', payload: { tag: option?.value } }) }}
                  options={tagOptions}
                  selectedValue={tag}
                />
              </FormControl>
            )}

            <FormControl isInvalid={Boolean(errors.host)}>
              <FormLabel htmlFor='host'>Host</FormLabel>
              <Input
                id='host'
                type='text'
                isRequired={true}
                value={host}
                onChange={(e) => {
                  formDispatch({ type: 'SET_FORM_DATA', payload: { host: e.target.value } })

                  if (errors.host) {
                    formDispatch({ type: 'SET_ERRORS', payload: { host: '' } })
                  }
                }}
              />
              <FormErrorMessage>{errors.host}</FormErrorMessage>
            </FormControl>

            <FormControl isInvalid={Boolean(errors.port)}>
              <FormLabel htmlFor='port'>Port {isPortReadOnly ? '(From config)' : ''}</FormLabel>
              <Input
                id='port'
                type='number'
                min={1}
                max={65535}
                isRequired={true}
                value={port}
                isReadOnly={isPortReadOnly}
                className={isPortReadOnly ? parentStyles.readOnlyPortInput : ''}
                onChange={(e) => {
                  if (isPortReadOnly) return
                  formDispatch({ type: 'SET_FORM_DATA', payload: { port: e.target.value ? parseInt(e.target.value, 10) : '' } })
                  if (errors.port) {
                    formDispatch({ type: 'SET_ERRORS', payload: { port: '' } })
                  }
                }}
              />
              <FormErrorMessage>{errors.port}</FormErrorMessage>
              {isPortReadOnly && <FormHelperText className={parentStyles.portHintText}>Using cluster configured default port for this monitor type.</FormHelperText>}
            </FormControl>

            {isAppMonitor && !monitorOnly && (
              <>
                <FormControl>
                  <Checkbox
                    isChecked={isPrivateRegistry}
                    onChange={(e) =>
                      formDispatch({ type: 'SET_PRIVATE_REGISTRY_USAGE', payload: e.target.checked })
                    }
                  >
                    Use private Docker registry credentials
                  </Checkbox>
                </FormControl>

                {isPrivateRegistry && (
                  <>
                    <FormControl isInvalid={Boolean(errors.registryUrl)}>
                      <FormLabel htmlFor='dockerRegistryUrl'>Registry URL</FormLabel>
                      <Input
                        id='dockerRegistryUrl'
                        type='text'
                        value={url}
                        onChange={(e) =>
                          formDispatch({
                            type: 'SET_REGISTRY_CREDENTIALS',
                            payload: { url: e.target.value },
                          })
                        }
                      />
                      <FormErrorMessage>{errors.registryUrl}</FormErrorMessage>
                    </FormControl>

                    <FormControl isInvalid={Boolean(errors.dockerUser)}>
                      <FormLabel htmlFor='dockerRegistryUsername'>Username</FormLabel>
                      <Input
                        id='dockerRegistryUsername'
                        type='text'
                        value={username}
                        onChange={(e) =>
                          formDispatch({
                            type: 'SET_REGISTRY_CREDENTIALS',
                            payload: { username: e.target.value },
                          })
                        }
                      />
                      <FormErrorMessage>{errors.dockerUser}</FormErrorMessage>
                    </FormControl>

                    <FormControl>
                      <FormLabel htmlFor='dockerPassword'>Auth Type</FormLabel>
                      <Dropdown
                        id='type'
                        isMenuPortalTarget={false}
                        onChange={(option) => formDispatch({ type: 'SET_REGISTRY_CREDENTIALS', payload: { authType: option?.value } })}
                        options={authTypes}
                        selectedValue={authType}
                      />
                    </FormControl>

                    <FormControl isInvalid={Boolean(errors.dockerPassword)}>
                      <PasswordControl passwordError={errors.dockerPassword} inputClassName={theme === 'dark' ? parentStyles.darkLoginText : ''} labelClassName={theme === 'dark' ? parentStyles.darkLoginText : ''} className={`${parentStyles.revealButton} ${parentStyles.errorMessage} ${theme === 'dark' ? parentStyles.darkLoginText : ''}`} onChange={(e) => formDispatch({ type: 'SET_REGISTRY_CREDENTIALS', payload: { password: e.target.value } })} />
                    </FormControl>

                    <RMButton onClick={handleDockerAuth} size='medium'>
                      Connect
                    </RMButton>
                  </>
                )}
              </>
            )}
          </Stack>
        </ModalBody>

        <ModalFooter gap={3} margin='auto'>
          <RMButton colorScheme='blue' size='medium' variant='outline' onClick={closeModal}>
            Cancel
          </RMButton>
          <RMButton onClick={handleCreateNewServer} size='medium'>
            Add Monitor
          </RMButton>
        </ModalFooter>
      </ModalContent>
    </Modal>
  )
}

export default NewServerModal

NewServerModal.propTypes = {
  clusterName: PropTypes.string.isRequired,
  isOpen: PropTypes.bool.isRequired,
  closeModal: PropTypes.func.isRequired,
  initialType: PropTypes.string,
  initialValues: PropTypes.object
}
