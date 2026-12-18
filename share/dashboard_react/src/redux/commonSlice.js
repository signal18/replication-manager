import { createSlice } from '@reduxjs/toolkit'

export const commonSlice = createSlice({
  name: 'common',
  // settingFocus: a setting to show (Vigie's "Open"): { id, scope ('cluster:<name>' or 'instance'),
  // cluster, page, tabs, section, setting, label }. The tab bars select the tabs it names (TabItems),
  // the cluster page opens the cluster and the section (Pages/Home), the popup highlights the row.
  // newClusterRequest: Vigie's "Create a cluster" asks the instance's page for the New cluster window:
  // { id, prefill } (prefill: the values its chat asked, the window's own fields), null when none.
  // clusterRequest: Vigie's "Open <cluster>", "Create an app in <cluster>", "Add a server to <cluster>"
  // and the MCP tools' windows: { id, cluster, dialog ('', 'new-server', 'new-child', 'new-staging'),
  // type ('', 'app'), prefill (the values its chat asked) }. The cluster page opens
  // the cluster's dashboard (Pages/Home), which opens the New server window when asked
  // (Pages/Dashboard/components/ClusterDetail), then clears it.
  initialState: { isMobile: false, isTablet: false, isDesktop: false, settingFocus: null, newClusterRequest: null, clusterRequest: null },
  reducers: {
    requestNewCluster: (state, action) => {
      state.newClusterRequest = action.payload
    },
    requestCluster: (state, action) => {
      state.clusterRequest = action.payload
    },
    clearClusterRequest: (state, action) => {
      if (state.clusterRequest && (!action.payload || state.clusterRequest.id === action.payload)) {
        state.clusterRequest = null
      }
    },
    focusSetting: (state, action) => {
      state.settingFocus = action.payload
    },
    clearSettingFocus: (state, action) => {
      if (state.settingFocus && (!action.payload || state.settingFocus.id === action.payload)) {
        state.settingFocus = null
      }
    },
    setIsMobile: (state, action) => {
      state.isMobile = action.payload
    },
    setIsTablet: (state, action) => {
      state.isTablet = action.payload
    },
    setIsDesktop: (state, action) => {
      state.isDesktop = action.payload
    }
  }
})

// this is for dispatch
export const { setIsMobile, setIsTablet, setIsDesktop, focusSetting, clearSettingFocus, requestNewCluster, requestCluster, clearClusterRequest } =
  commonSlice.actions

// this is for configureStore
export default commonSlice.reducer
