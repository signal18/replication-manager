import React from 'react'
import { useDispatch } from 'react-redux'
import TextForm from '../../../components/TextForm'
import TableType2 from '../../../components/TableType2'
import parentStyles from '../styles.module.scss'
import { setSetting } from '../../../redux/settingsSlice'
import { settingJsonKey } from '../../../utility/orchestrator'

// The client's scripts around each orchestrator action (prov-<type>-<action>-pre-script and
// -post-script, config/prov_action_scripts.go): one row per action, its pre and post script. The
// lists are the server's ProvActionScriptActions. A program of the replication-manager host: the
// instance admin's (global-settings grant), base64 like every path.
const ACTIONS = {
  db: ['provision', 'unprovision', 'start', 'stop', 'restart', 'freeze', 'unfreeze', 'update-config', 'upgrade'],
  host: ['provision', 'unprovision', 'start', 'stop', 'reboot'],
  proxy: ['provision', 'unprovision', 'start', 'stop'],
  app: ['provision', 'unprovision', 'start', 'stop', 'restart', 'update-config', 'reload']
}
const NOUN = { db: 'database', host: 'host (VM)', proxy: 'proxy', app: 'app' }
// the types each tab of the configurator shows
const SCOPES = { db: ['db', 'host'], proxy: ['proxy'], app: ['app'] }

const title = (s) => s.charAt(0).toUpperCase() + s.slice(1).replace(/-/g, ' ')

function ProvActionScripts({ selectedCluster, user, scope = 'db' }) {
  const dispatch = useDispatch()
  const canEdit = user?.grants?.['global-settings'] !== false
  const scriptForm = (typ, action, phase) => {
    const setting = `prov-${typ}-${action}-${phase}-script`
    const when = phase === 'pre' ? 'before' : 'after'
    const rule =
      phase === 'pre'
        ? 'A failure cancels the action (ERR00153).'
        : 'It runs whatever the action returned (REPLICATION_MANAGER_ACTION_STATUS); a failure opens WARN0393 and undoes nothing.'
    return {
      clusterSetting: setting,
      key: `${title(phase)}-script`,
      value: (
        <TextForm
          value={selectedCluster?.config?.[settingJsonKey(setting)]}
          placeholder='/etc/replication-manager/scripts/script.sh'
          isDisabled={!canEdit}
          maxLength={1024}
          confirmTitle={`${setting} Change`}
          confirmBody={`Run on the replication-manager host ${when} the ${action} of a ${NOUN[typ]}: arguments host port user cluster, the credentials and the context in REPLICATION_MANAGER_* variables. ${rule} Empty: no script. Change "${setting}" to: `}
          onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting, value: btoa(value) }))}
        />
      )
    }
  }
  const rows = (SCOPES[scope] || []).flatMap((typ) =>
    ACTIONS[typ].map((action) => ({
      key: `${title(NOUN[typ])} ${title(action)}`,
      value: [scriptForm(typ, action, 'pre'), scriptForm(typ, action, 'post')]
    }))
  )
  return <TableType2 dataArray={rows} className={parentStyles.table} />
}

export default ProvActionScripts
