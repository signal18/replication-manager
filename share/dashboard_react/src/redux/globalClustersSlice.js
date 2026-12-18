import { createSlice, createAsyncThunk } from '@reduxjs/toolkit'
import { handleError, showErrorBanner, showSuccessBanner, showWarningBanner } from '../utility/common'
import { globalClustersService } from '../services/globalClustersService'

const getThunkTypePrefix = (actionType) => actionType.replace(/\/(pending|fulfilled|rejected)$/, '')

// A thunk can opt in via `pendingKeyFor` to dedupe by arg (e.g. clusterName)
// instead of by type prefix alone, so unrelated targets don't block each other.
const pendingKeyResolvers = {} // typePrefix -> (arg) => string | undefined

const getPendingKey = (typePrefix, arg) => {
  const resolver = pendingKeyResolvers[typePrefix]
  if (resolver) {
    const suffix = resolver(arg)
    if (suffix) {
      return `${typePrefix}:${suffix}`
    }
  }
  return typePrefix
}

const shouldTrackThunk = (action) => {
  if (!action?.meta?.requestId) {
    return false
  }
  return getThunkTypePrefix(action.type).startsWith('globalClusters/')
}

const createGuardedAsyncThunk = (typePrefix, payloadCreator, options = {}) => {
  const { condition, pendingKeyFor, bypassPendingGuard, ...restOptions } = options
  if (pendingKeyFor) {
    pendingKeyResolvers[typePrefix] = pendingKeyFor
  }
  return createAsyncThunk(typePrefix, payloadCreator, {
    ...restOptions,
    condition: (arg, api) => {
      const skipGuard = bypassPendingGuard ? bypassPendingGuard(arg) : false
      if (!skipGuard) {
        const pendingKey = getPendingKey(typePrefix, arg)
        if (api.getState()?.globalClusters?.pendingThunks?.[pendingKey]) {
          return false
        }
      }
      if (condition) {
        const result = condition(arg, api)
        if (result === false) {
          return false
        }
      }
      return true
    }
  })
}

export const getClusters = createGuardedAsyncThunk('globalClusters/getClusters', async ({ }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getClusters()
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
});

export const setServerActiveStatus = createGuardedAsyncThunk('globalClusters/setServerActiveStatus', async (_, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.setServerActiveStatus()
    if (status === 200) {
      showSuccessBanner(typeof data === 'string' ? data : 'Server active/standby switched', status, thunkAPI)
      return { data, status }
    } else {
      throw new Error(data)
    }
  } catch (error) {
    showErrorBanner('Switch active/standby failed', error, thunkAPI)
    return handleError(error, thunkAPI)
  }
});

export const addCluster = createGuardedAsyncThunk('globalClusters/addCluster', async ({ clusterName, formdata }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.addCluster(clusterName, formdata)
    if (status === 200) {
      showSuccessBanner("Add cluster '" + clusterName + "' is successful!", status, thunkAPI)
      return { data, status }
    } else {
      throw new Error(data)
    }
  } catch (error) {
    showErrorBanner("Add cluster '" + clusterName + "' is failed!", error, thunkAPI)
    return handleError(error, thunkAPI)
  }
})

export const dropCluster = createGuardedAsyncThunk('globalClusters/dropCluster', async ({ clusterName }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.dropCluster(clusterName)
    if (status === 200) {
      showSuccessBanner("Drop cluster '" + clusterName + "' is successful!", status, thunkAPI)
      return { data, status }
    } else {
      throw new Error(data)
    }
  } catch (error) {
    showErrorBanner("Drop cluster '" + clusterName + "' is failed!", error, thunkAPI)
    return handleError(error, thunkAPI)
  }
})

export const renameCluster = createGuardedAsyncThunk('globalClusters/renameCluster', async ({ clusterName, newClusterName }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.renameCluster(clusterName, newClusterName)
    if (status === 200) {
      showSuccessBanner("Rename cluster '" + clusterName + "' is successful!", status, thunkAPI)
      return { data, status }
    } else {
      throw new Error(data)
    }
  } catch (error) {
    showErrorBanner("Rename cluster '" + clusterName + "' is failed!", error, thunkAPI)
    return handleError(error, thunkAPI)
  }
})

export const fetchDynamicClustersFromGit = createGuardedAsyncThunk('globalClusters/fetchDynamicClustersFromGit', async (_, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.fetchDynamicClustersFromGit()
    if (status === 200) {
      const importedCount = data?.imported?.length || 0
      const errorCount = Object.keys(data?.errors || {}).length
      let message = importedCount > 0
        ? `Dynamic cluster import completed: ${importedCount} imported`
        : 'Dynamic cluster import completed: no new clusters imported'
      if (errorCount > 0) {
        message += ` (${errorCount} error${errorCount === 1 ? '' : 's'})`
      }
      if (importedCount === 0 && errorCount > 0) {
        showWarningBanner(message, status, thunkAPI)
      } else {
        showSuccessBanner(message, status, thunkAPI)
      }
      return { data, status }
    } else {
      throw new Error(typeof data === 'string' ? data : data?.error || 'Dynamic cluster import failed')
    }
  } catch (error) {
    showErrorBanner('Dynamic cluster import failed', error, thunkAPI)
    return handleError(error, thunkAPI)
  }
})

export const getClusterPeers = createGuardedAsyncThunk('globalClusters/getClusterPeers', async ({ }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getClusterPeers()
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
});

export const getClusterForSale = createGuardedAsyncThunk('globalClusters/getClusterForSale', async ({ }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getClusterForSale()
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
});

export const getClusterPeerNodes = createGuardedAsyncThunk('globalClusters/getClusterPeerNodes', async ({ }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getClusterPeerNodes()
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
});

export const getMonitoredData = createGuardedAsyncThunk('globalClusters/getMonitoredData', async ({ }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getMonitoredData()
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
});

export const switchGlobalSetting = createGuardedAsyncThunk(
  'globalClusters/switchGlobalSetting',
  async ({ setting, errMsgFunc }, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.switchGlobalSetting(setting)
      if (status === 200) {
        // Standby (DR) nodes apply the change in memory but never persist it — the
        // backend returns {warning} instead of staying silent. Surface it as a warning.
        if (data && data.warning) {
          showWarningBanner(data.warning, status, thunkAPI)
        } else {
          showSuccessBanner('Global setting switch is successful!', status, thunkAPI)
        }
        return { data, status }
      } else {
        throw new Error(data)
      }
    } catch (error) {
      console.log('error::', error)
      if (errMsgFunc) {
        showErrorBanner('Global setting switch is failed!', errMsgFunc(error), thunkAPI)
      } else {
        showErrorBanner('Global setting switch is failed!', error, thunkAPI)
      }
      return handleError(error, thunkAPI)
    }
  }
)

export const setGlobalSetting = createGuardedAsyncThunk(
  'globalClusters/setGlobalSetting',
  async ({ setting, value, errMsgFunc }, thunkAPI) => {
    try {
      const { data, status } = value !== "" ? await globalClustersService.setGlobalSetting(setting, value) : await globalClustersService.clearGlobalSetting(setting)
      if (status === 200) {
        if (data && data.warning) {
          showWarningBanner(data.warning, status, thunkAPI)
        } else {
          showSuccessBanner('Global setting is successfully changed!', status, thunkAPI)
        }
        return { data, status }
      } else {
        throw new Error(data)
      }
    } catch (error) {
      console.log('error::', error)
      if (errMsgFunc) {
        showErrorBanner('Global setting change is failed!', errMsgFunc(error), thunkAPI)
      } else {
        showErrorBanner('Global setting change is failed!', error, thunkAPI)
      }
      return handleError(error, thunkAPI)
    }
  }
)

export const reloadClustersPlan = createGuardedAsyncThunk('globalClusters/reloadClustersPlan', async ({ download = true }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.reloadClustersPlan(download)
    showSuccessBanner('All clusters plan reloaded!', status, thunkAPI)
    return { data, status }
  } catch (error) {
    console.log('error::', error)
    showErrorBanner('Failed to reload clusters plans!', error, thunkAPI)
    return handleError(error, thunkAPI)
  }
}
)

export const reloadClustersPlanInfo = createGuardedAsyncThunk('globalClusters/reloadClustersPlanInfo', async ({ download = true }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.reloadClustersPlanInfo(download)
    showSuccessBanner('All clusters plan info reloaded!', status, thunkAPI)
    return { data, status }
  } catch (error) {
    console.log('error::', error)
    showErrorBanner('Failed to reload clusters plan info!', error, thunkAPI)
    return handleError(error, thunkAPI)
  }
}
)

export const registerInstance = createGuardedAsyncThunk(
  'globalClusters/registerInstance',
  async ({ uri, plan, email, password, signUp }, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.register({ uri, plan, email, password, signUp })
      if (status === 202) {
        showSuccessBanner('Cloud18 registration started', status, thunkAPI)
        return { data, status }
      } else {
        throw new Error(typeof data === 'object' ? (data?.error || JSON.stringify(data)) : data)
      }
    } catch (error) {
      showErrorBanner('Registration failed!', error, thunkAPI)
      return handleError(error, thunkAPI)
    }
  }
)

export const confirmRegisterInstance = createGuardedAsyncThunk(
  'globalClusters/confirmRegisterInstance',
  async ({ email, password, uri }, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.confirmRegister(email, password, uri)
      if (status === 201) {
        if (data?.connect_error) {
          showSuccessBanner(
            `Registered successfully — connect will retry once GitLab is reachable`,
            status,
            thunkAPI
          )
        } else {
          showSuccessBanner('Registration complete — Cloud18 is now connected!', status, thunkAPI)
        }
        return { data, status }
      } else {
        throw new Error(typeof data === 'object' ? (data?.error || JSON.stringify(data)) : data)
      }
    } catch (error) {
      showErrorBanner('Confirmation failed!', error, thunkAPI)
      return handleError(error, thunkAPI)
    }
  }
)

export const pollRegisterStatus = createGuardedAsyncThunk(
  'globalClusters/pollRegisterStatus',
  async (_, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.getRegisterStatus()
      return { data, status }
    } catch (error) {
      return handleError(error, thunkAPI)
    }
  }
)

export const fetchSubscriptionPlans = createGuardedAsyncThunk(
  'globalClusters/fetchSubscriptionPlans',
  async (_, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.getSubscriptionPlans()
      return { data, status }
    } catch (error) {
      return handleError(error, thunkAPI)
    }
  }
)

export const fetchSubscription = createGuardedAsyncThunk(
  'globalClusters/fetchSubscription',
  async (_, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.getSubscription()
      return { data, status }
    } catch (error) {
      return handleError(error, thunkAPI)
    }
  }
)

export const updateSubscription = createGuardedAsyncThunk(
  'globalClusters/updateSubscription',
  async ({ plan }, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.changeSubscription(plan)
      if (status === 200 || status === 201 || status === 202) {
        showSuccessBanner(status === 202 ? `Plan ${plan} requested: Cloud18 applies it` : `Subscription changed to ${plan}`, status, thunkAPI)
        return { data, status }
      }
      throw new Error(typeof data === 'object' ? (data?.error || JSON.stringify(data)) : data)
    } catch (error) {
      showErrorBanner('Subscription change failed!', error, thunkAPI)
      return handleError(error, thunkAPI)
    }
  }
)

export const unregisterInstance = createGuardedAsyncThunk(
  'globalClusters/unregisterInstance',
  async (_, thunkAPI) => {
    try {
      const { data, status } = await globalClustersService.unregister()
      if (status === 200) {
        showSuccessBanner('Unregistered from Cloud18 — URI fields are now editable', status, thunkAPI)
        return { data, status }
      }
      throw new Error(typeof data === 'object' ? (data?.error || JSON.stringify(data)) : data)
    } catch (error) {
      showErrorBanner('Unregister failed!', error, thunkAPI)
      return handleError(error, thunkAPI)
    }
  }
)

export const getTermsData = createGuardedAsyncThunk('globalClusters/getTermsData', async ({ baseURL = '' }, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getTermsData(baseURL)
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

export const getGlobalMetrics = createGuardedAsyncThunk('globalClusters/getGlobalMetrics', async ({ baseURL = '' } = {}, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getGlobalMetrics(baseURL)
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

export const getGlobalLogs = createGuardedAsyncThunk('globalClusters/getGlobalLogs', async ({ baseURL = '' } = {}, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getGlobalLogs(baseURL)
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

// the instance Security Logs and Access Logs rings, stored next to the global log in
// state.globalLogs (security, access) as the cluster logs are in state.cluster.clusterLogs
export const getGlobalSecurityLogs = createGuardedAsyncThunk('globalClusters/getGlobalSecurityLogs', async ({ baseURL = '' } = {}, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getGlobalSecurityLogs(baseURL)
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

export const getGlobalAccessLogs = createGuardedAsyncThunk('globalClusters/getGlobalAccessLogs', async ({ baseURL = '' } = {}, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getGlobalAccessLogs(baseURL)
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

export const getGlobalAlerts = createGuardedAsyncThunk('globalClusters/getGlobalAlerts', async ({ baseURL = '' } = {}, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getGlobalAlerts(baseURL)
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

export const getGlobalJobs = createGuardedAsyncThunk('globalClusters/getGlobalJobs', async ({ baseURL = '' } = {}, thunkAPI) => {
  try {
    const { data, status } = await globalClustersService.getGlobalJobs(baseURL)
    if (status !== 200) {
      throw new Error(data)
    }
    return { data, status }
  } catch (error) {
    return handleError(error, thunkAPI)
  }
})

export const refreshAppTemplateRepo = createGuardedAsyncThunk(
  'globalClusters/refreshAppTemplateRepo',
  async ({ clusterName, silent = false, forceRefresh = false }, thunkAPI) => {
    try {
      const baseURL = thunkAPI.getState()?.auth?.baseURL || ''
      const { data, status, headers } = await globalClustersService.refreshAppTemplateRepo(clusterName, baseURL, forceRefresh)
      if (status !== 200) {
        throw new Error(data)
      }
      const repoError = headers?.get?.('x-app-template-repo-error') || null
      return { data, status, repoError }
    } catch (error) {
      if (!silent) {
        showErrorBanner('Error while refreshing app template repository', error, thunkAPI)
      }
      return handleError(error, thunkAPI)
    }
  },
  {
    // Dedupe per cluster: an in-flight refresh for cluster A shouldn't block one for cluster B.
    pendingKeyFor: (arg) => arg?.clusterName,
    // An explicit forceRefresh must always reach the backend, even if a silent
    // refresh for the same cluster is already in flight.
    bypassPendingGuard: (arg) => Boolean(arg?.forceRefresh)
  }
)

export const getAppTemplateStructureGuide = createGuardedAsyncThunk(
  'globalClusters/getAppTemplateStructureGuide',
  async ({ clusterName, silent = false }, thunkAPI) => {
    try {
      const baseURL = thunkAPI.getState()?.auth?.baseURL || ''
      const { data, status } = await globalClustersService.getAppTemplateStructureGuide(clusterName, baseURL)
      if (status !== 200) {
        throw new Error(data)
      }
      return { data, status }
    } catch (error) {
      if (!silent) {
        showErrorBanner('Error while loading template structure guide', error, thunkAPI)
      }
      return handleError(error, thunkAPI)
    }
  }
)

const initialState = {
  loading: false,
  pendingThunks: {},
  error: null,
  clusters: [],
  // each polled list has had its first answer: the list shows a spinner only before it
  // (utility/listLoadState.js), never at each refresh
  clustersLoaded: false,
  clusterPeersLoaded: false,
  clusterForSaleLoaded: false,
  isDownList: {},
  isFailableList: {},
  clusterPeers: null,
  clusterForSale: null,
  peerNodes: null,
  monitor: null,
  appTemplatesByCluster: {},
  // requestId of the latest dispatched refreshAppTemplateRepo per cluster, so
  // an older in-flight request's response can't clobber a newer one's.
  latestAppTemplateRequestByCluster: {},
  templateGuideContent: '',
  templateGuideError: null,
  terms: ``,
  globalAlerts: { errors: [], warnings: [], infos: [] },
  globalMetrics: null,
  globalLogs: { general: { buffer: [], len: 0, line: 0 } },
  globalJobs: { runningJobs: [], recentCompletedJobs: [], resticCurrentTasks: [] }
}

export const globalClustersSlice = createSlice({
  name: 'globalClusters',
  initialState,
  reducers: {
    clearClusters: (state, action) => {
      Object.assign(state, initialState)
    }
  },
  extraReducers: (builder) => {
    builder
      .addCase(getClusters.pending, (state) => {
        state.loading = true
      })
      .addCase(getClusters.fulfilled, (state, action) => {
        state.loading = false
        state.clustersLoaded = true
        state.clusters = action.payload.data
        state.isDownList = action.payload.status == 200 ? action.payload.data?.reduce((acc, cluster) => {
          acc[cluster.name] = cluster.isDown
          return acc
        }, {}) : {}
        state.isFailableList = action.payload.status == 200 ? action.payload.data?.reduce((acc, cluster) => {
          acc[cluster.name] = cluster.isFailable
          return acc
        }, {}) : {}
      })
      .addCase(getClusters.rejected, (state, action) => {
        state.loading = false
        state.clustersLoaded = true
        state.error = action.error
      })
      .addCase(getMonitoredData.fulfilled, (state, action) => {
        state.monitor = action.payload.data
      })
      .addCase(getMonitoredData.rejected, (state, action) => {
        state.error = action.error
      })
      .addCase(getTermsData.fulfilled, (state, action) => {
        state.terms = action.payload.data
      })
      .addCase(getTermsData.rejected, (state, action) => {
        state.error = action.error
      })
      .addCase(getClusterPeers.fulfilled, (state, action) => {
        state.clusterPeers = action.payload.data
        state.clusterPeersLoaded = true
      })
      .addCase(getClusterPeers.rejected, (state, action) => {
        state.clusterPeersLoaded = true
        state.error = action.error
      })
      .addCase(getClusterForSale.fulfilled, (state, action) => {
        state.clusterForSale = action.payload.data
        state.clusterForSaleLoaded = true
      })
      .addCase(getClusterForSale.rejected, (state, action) => {
        state.clusterForSaleLoaded = true
        state.error = action.error
      })
      .addCase(getClusterPeerNodes.fulfilled, (state, action) => {
        state.peerNodes = action.payload.data
      })
      .addCase(getClusterPeerNodes.rejected, (state, action) => {
        state.error = action.error
      })
      .addCase(refreshAppTemplateRepo.pending, (state, action) => {
        const clusterName = action.meta.arg?.clusterName
        if (clusterName) {
          state.latestAppTemplateRequestByCluster[clusterName] = action.meta.requestId
        }
      })
      .addCase(refreshAppTemplateRepo.fulfilled, (state, action) => {
        const clusterName = action.meta.arg?.clusterName
        if (!clusterName) {
          return
        }
        // A newer request for this cluster has since been dispatched; discard this stale response.
        if (state.latestAppTemplateRequestByCluster[clusterName] !== action.meta.requestId) {
          return
        }
        const templateRows = Array.isArray(action.payload.data) ? action.payload.data : []
        const templateNames = templateRows.map((row) => row?.name).filter(Boolean)
        state.appTemplatesByCluster[clusterName] = {
          names: templateNames,
          metadata: templateRows,
          error: action.payload.repoError || null
        }
      })
      .addCase(refreshAppTemplateRepo.rejected, (state, action) => {
        const clusterName = action.meta.arg?.clusterName
        if (!clusterName) {
          return
        }
        if (state.latestAppTemplateRequestByCluster[clusterName] !== action.meta.requestId) {
          return
        }
        const existing = state.appTemplatesByCluster[clusterName]
        state.appTemplatesByCluster[clusterName] = {
          names: existing?.names || [],
          metadata: existing?.metadata || [],
          // handleError() rejects via rejectWithValue, so the real message is
          // in action.payload; action.error.message is just RTK's generic "Rejected".
          error: action.payload?.errorMessage || action.error?.message || 'Failed to refresh app template repository'
        }
      })
      .addCase(getAppTemplateStructureGuide.fulfilled, (state, action) => {
        state.templateGuideContent = action.payload?.data?.content || ''
        state.templateGuideError = null
      })
      .addCase(getAppTemplateStructureGuide.rejected, (state, action) => {
        state.templateGuideError = action.error?.message || 'Failed to load template structure guide'
      })
      .addCase(getGlobalAlerts.fulfilled, (state, action) => {
        state.globalAlerts = {
          errors: action.payload.data?.errors ?? [],
          warnings: action.payload.data?.warnings ?? [],
          infos: action.payload.data?.infos ?? []
        }
      })
      .addCase(getGlobalAlerts.rejected, (state, action) => {
        state.error = action.error
      })
      .addCase(getGlobalMetrics.fulfilled, (state, action) => {
        state.globalMetrics = action.payload.data
      })
      .addCase(getGlobalMetrics.rejected, (state, action) => {
        state.error = action.error
      })
      .addCase(getGlobalLogs.fulfilled, (state, action) => {
        state.globalLogs = {
          ...state.globalLogs,
          general: action.payload.data?.general ?? { buffer: [], len: 0, line: 0 }
        }
      })
      .addCase(getGlobalSecurityLogs.fulfilled, (state, action) => {
        state.globalLogs = { ...state.globalLogs, security: action.payload.data?.general ?? { buffer: [], len: 0 } }
      })
      .addCase(getGlobalAccessLogs.fulfilled, (state, action) => {
        state.globalLogs = { ...state.globalLogs, access: action.payload.data?.general ?? { buffer: [], len: 0 } }
      })
      .addCase(getGlobalLogs.rejected, (state, action) => {
        state.error = action.error
      })
      .addCase(getGlobalJobs.fulfilled, (state, action) => {
        state.globalJobs = {
          runningJobs: action.payload.data?.runningJobs ?? [],
          recentCompletedJobs: action.payload.data?.recentCompletedJobs ?? [],
          resticCurrentTasks: action.payload.data?.resticCurrentTasks ?? []
        }
      })
      .addCase(getGlobalJobs.rejected, (state, action) => {
        state.error = action.error
      })

    // Reference count, not a boolean: bypassPendingGuard can let two same-key
    // requests run at once, and a boolean would go false when only one of them finishes.
    builder.addMatcher(
      (action) => action.type.endsWith('/pending') && shouldTrackThunk(action),
      (state, action) => {
        const typePrefix = getThunkTypePrefix(action.type)
        const pendingKey = getPendingKey(typePrefix, action.meta.arg)
        state.pendingThunks[pendingKey] = (state.pendingThunks[pendingKey] || 0) + 1
      }
    )

    builder.addMatcher(
      (action) =>
        (action.type.endsWith('/fulfilled') || action.type.endsWith('/rejected')) && shouldTrackThunk(action),
      (state, action) => {
        const typePrefix = getThunkTypePrefix(action.type)
        const pendingKey = getPendingKey(typePrefix, action.meta.arg)
        const next = (state.pendingThunks[pendingKey] || 0) - 1
        state.pendingThunks[pendingKey] = next > 0 ? next : 0
      }
    )
  }
})

export const { clearClusters } = globalClustersSlice.actions

// this is for configureStore
export default globalClustersSlice.reducer
