import { Flex } from '@chakra-ui/react'
import React, { useState } from 'react'
import styles from './styles.module.scss'

import ConfirmModal from '../../components/Modals/ConfirmModal'

import TabItems from '../../components/TabItems'
import SectionFrame from '../../components/SectionFrame'
import CloudSettings from './CloudSettings'
import MarketplaceSettings from './MarketplaceSettings'
import { useDispatch, useSelector } from 'react-redux'
import GlobalSettings from './GlobalSettings'
import ArbitrationSettings from './ArbitrationSettings'
import { setGlobalSetting } from '../../redux/globalClustersSlice'
import AppTemplateRepoSection from '../Settings/components/AppTemplateRepoSection'
import StandbyBanner from '../../components/StandbyBanner'

// the Setup tabs, by name: /setup/<name> opens one (#2657). Orchestrators is last so the tab
// indexes saved before it keep pointing at the same tabs.
export const SETUP_TABS = ['Cloud18', 'Monitoring Units', 'HTTP & API', 'Logs', 'Arbitration', 'AI Assistant', 'Orchestrators']
export const setupTabPath = (name) => '/setup/' + encodeURIComponent(name.toLowerCase())

function ClustersGlobalSettings({ user, section }) {
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmHandler, setConfirmHandler] = useState(null)
  const [confirmTitle, setConfirmTitle] = useState('')
  const dispatch = useDispatch()

  const {
    globalClusters: { monitor }
  } = useSelector((state) => state)

  const canEditGlobalSettings = user?.grants?.['cluster-settings'] !== false && (user?.User === 'admin' || user?.grants?.['cluster-settings'] !== undefined)

  const openConfirmModal = (title, handler) => {
    setIsConfirmModalOpen(true)
    setConfirmHandler(handler)
    setConfirmTitle(title)
  }
  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmHandler(null)
    setConfirmTitle('')
  }
  // the global settings' tabs (#2268): Cloud18 (Registration / Support / Marketplace), Monitoring
  // Units, HTTP & API, Logs, Arbitration, AI Assistant (Vigie, then the MCP server), Orchestrators (#2657); a
  // section of the URL (/setup/orchestrators) opens its tab
  const sectionTab = SETUP_TABS.findIndex((t) => t.toLowerCase() === String(section || '').toLowerCase())
  const [globalTab, setGlobalTab] = useState(() => (sectionTab >= 0 ? sectionTab : parseInt(localStorage.getItem('globalSettingsTab'), 10) || 0))
  const changeGlobalTab = (index) => {
    setGlobalTab(index)
    localStorage.setItem('globalSettingsTab', String(index))
  }
  const [cloud18Tab, setCloud18Tab] = useState(0)
  // Cloud18 > Marketplace: Pricing and Gateway & Domain for a Cloud18 instance only
  const [marketplaceTab, setMarketplaceTab] = useState(0)
  const marketplaceTabs = ['Peering', ...(monitor?.config?.cloud18 ? ['Pricing', 'Gateway & Domain'] : []), 'Apps']
  return (
    <Flex className={styles.settingsContainer}>
      <StandbyBanner />
      <TabItems
        className={styles.fullWidthTabs}
        options={SETUP_TABS}
        tabIndex={globalTab}
        onChange={changeGlobalTab}
        tabContents={[
          <TabItems
            key='cloud18'
            className={styles.fullWidthTabs}
            options={['Registration', 'Support', 'Marketplace']}
            tabIndex={cloud18Tab}
            onChange={setCloud18Tab}
            tabContents={[
              <CloudSettings key='registration' config={monitor?.config} openConfirmModal={openConfirmModal} part='registration' />,
              <GlobalSettings key='support' config={monitor?.config} openConfirmModal={openConfirmModal} cards={['Alerts']} />,
              <TabItems
                key='marketplace'
                className={styles.fullWidthTabs}
                options={marketplaceTabs}
                tabIndex={Math.min(marketplaceTab, marketplaceTabs.length - 1)}
                onChange={setMarketplaceTab}
                tabContents={[
                  <CloudSettings key='peering' config={monitor?.config} openConfirmModal={openConfirmModal} part='marketplace' />,
                  ...(monitor?.config?.cloud18
                    ? [
                        <SectionFrame key='pricing' title='Pricing'>
                          <MarketplaceSettings config={monitor?.config} part='pricing' />
                        </SectionFrame>,
                        <SectionFrame key='gateway' title='Gateway and Domain'>
                          <MarketplaceSettings config={monitor?.config} part='gateway' />
                        </SectionFrame>
                      ]
                    : []),
                  <React.Fragment key='templates'>
                    <SectionFrame title='App Templates Repo'>
                      <AppTemplateRepoSection
                scope='global'
                config={monitor?.config}
                canEdit={canEditGlobalSettings}
                onSet={(setting, value) => dispatch(setGlobalSetting({ setting, value }))}
              />
                    </SectionFrame>
                    <SectionFrame title='App Containers'>
                      <MarketplaceSettings config={monitor?.config} part='apps' />
                    </SectionFrame>
                  </React.Fragment>
                ]}
              />
            ]}
          />,
          <GlobalSettings key='units' config={monitor?.config} openConfirmModal={openConfirmModal} cards={['Monitoring Units']} />,
          <GlobalSettings key='http' config={monitor?.config} openConfirmModal={openConfirmModal} cards={['HTTP & API']} />,
          <GlobalSettings key='logs' config={monitor?.config} openConfirmModal={openConfirmModal} cards={['Logs']} />,
          <SectionFrame key='arbitration' title='Arbitration'>
            <ArbitrationSettings config={monitor?.config} />
          </SectionFrame>,
          <GlobalSettings key='assistant' config={monitor?.config} openConfirmModal={openConfirmModal} cards={['Vigie', 'AI Assistant (MCP)']} />,
          <GlobalSettings key='orchestrators' config={monitor?.config} openConfirmModal={openConfirmModal} cards={['Orchestrators']} />
        ]}
      />

      {isConfirmModalOpen && (
        <ConfirmModal
          isOpen={isConfirmModalOpen}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          onConfirmClick={() => {
            confirmHandler()
            closeConfirmModal()
          }}
        />
      )}
    </Flex>
  )
}

export default ClustersGlobalSettings
