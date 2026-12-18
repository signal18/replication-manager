import { createSlice } from '@reduxjs/toolkit'

export const commonSlice = createSlice({
  name: 'common',
  // settingFocus: a setting to show (Vigie's "Open"): { id, scope ('cluster:<name>' or 'instance'),
  // cluster, page, tabs, section, setting, label }. The tab bars select the tabs it names (TabItems),
  // the cluster page opens the cluster and the section (Pages/Home), the popup highlights the row.
  // newClusterRequest: Vigie's "Create a cluster" asks the instance's page for the New cluster window.
  initialState: { isMobile: false, isTablet: false, isDesktop: false, settingFocus: null, newClusterRequest: null },
  reducers: {
    requestNewCluster: (state, action) => {
      state.newClusterRequest = action.payload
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
export const { setIsMobile, setIsTablet, setIsDesktop, focusSetting, clearSettingFocus, requestNewCluster } = commonSlice.actions

// this is for configureStore
export default commonSlice.reducer
