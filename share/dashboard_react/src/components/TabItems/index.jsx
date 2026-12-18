import React, { useEffect, useRef } from 'react'
import { useSelector } from 'react-redux'
import { Tabs, TabList, Tab, TabPanels, TabPanel } from '@chakra-ui/react'
import styles from './styles.module.scss'

// focusScope: the tab bar of a level (the cluster's tabs, the instance's): a setting to show
// (state.common.settingFocus, Vigie's "Open") selects one of its tabs only at its own level. A tab
// bar without it is inside a page, mounted only when the page is shown.
function TabItems({ variant = 'enclosed', options, tabContents, tabIndex, onChange, className, tabPrefix = [], tabSuffix = [], blinkLabels = [], focusScope }) {
  // a setting to show: select the first tab of its path this bar has, once per request
  const focus = useSelector((state) => state.common?.settingFocus)
  const applied = useRef(null)
  const labels = options.map((o) => (typeof o === 'string' ? o : ''))
  const labelKey = labels.join('\u0001')
  useEffect(() => {
    if (!focus?.tabs?.length || !onChange || applied.current === focus.id) return
    if (focusScope && focus.scope !== focusScope) return
    for (const name of focus.tabs) {
      const i = labels.indexOf(name)
      if (i >= 0) {
        applied.current = focus.id
        if (i !== tabIndex) onChange(i)
        return
      }
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [focus?.id, labelKey, focusScope])
  return (
    <Tabs variant={variant} className={className} size='lg' index={tabIndex} onChange={onChange}>
      <TabList className={styles.tabList}>
        {...tabPrefix}
        {options.map((option, index) => {
          // A string option whose label is in blinkLabels gets the red blink (e.g. the
          // Settings tab on a Standby node, to flag that changes there won't persist).
          const shouldBlink = typeof option === 'string' && blinkLabels.includes(option)
          return (
            <Tab key={index} className={`${styles.tab} ${shouldBlink ? styles.blink : ''}`}>
              {option}
            </Tab>
          )
        })}
        {...tabSuffix}
      </TabList>
      <TabPanels>
        {tabContents.map((content, index) => (
          <TabPanel key={index} px='0' py='2' className={styles.tabPanel}>
            {index === tabIndex && tabContents[index]}
          </TabPanel>
        ))}
      </TabPanels>
    </Tabs>
  )
}

export default TabItems
