import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Confirm, Field, Notice } from '@/components/ResourceUI'
import { ErrorNotice } from '@/components/Feedback'
import { Button } from '@/components/ui/button'
import { useOperation } from '@/hooks/use-operation'
import { zhCN as t } from '@/i18n/zh-CN'
import { api } from '@/lib/api'
import { serverStatusQuery } from '@/lib/resources'
import type { CoreUpgradeJob, ServerStatus } from '@/types/api'

const labels = t.servers.coreUpgrade
const reasons: Readonly<Record<string, string>> = labels.errors
const stable = /^v?(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/

export function CoreUpgrade({ status }: { status: ServerStatus }) {
  const client = useQueryClient()
  const lookup = useOperation()
  const submit = useOperation()
  const [version, setVersion] = useState<string | null>(null)
  const [confirm, setConfirm] = useState(false)
  const [recommendation, setRecommendation] = useState('')
  const current = status.singbox?.version ?? ''
  const job = status.core_upgrade
  const busy = job && !['succeeded', 'failed', 'rolled_back'].includes(job.state)
  const path = `/servers/${status.server_id}/core-upgrade` as const
  const statusKey = serverStatusQuery(status.server_id).queryKey
  const check = () => lookup.run(() => api<{ version: string, newer: boolean }>(path), (result) => {
    setRecommendation(result.newer ? labels.recommended(result.version) : labels.current(result.version))
    setVersion(result.version)
  })
  return <>
    {status.core_upgrade_requires_agent && <Notice>{labels.agentRequired}</Notice>}
    {job && <Notice>{labels.states[job.state]} · {job.state === 'rolled_back' ? job.previous : job.target}
      {job.error && <>。{reasons[job.error]}</>}</Notice>}
    {status.can_upgrade_core && !busy && (version === null
      ? <Button variant="outline" disabled={lookup.pending} onClick={() => { void check() }}>{lookup.pending ? labels.checking : labels.action}</Button>
      : <div className="space-y-3">
        <Field label={labels.target} hint={recommendation} value={version} maxLength={40}
          onChange={(event) => setVersion(event.target.value.trim())} />
        <div className="flex gap-2">
          <Confirm open={confirm} onOpenChange={(open) => { submit.reset(); setConfirm(open) }}
            title={labels.action} description={labels.confirm(current, version)} pending={submit.pending} error={submit.error}
            trigger={<Button disabled={!stable.test(version) || version.replace(/^v/, '') === current}>{labels.install}</Button>}
            onConfirm={() => { void submit.run(() => api<CoreUpgradeJob>(path, { method: 'POST', body: { version } }), async (next) => {
              await client.cancelQueries({ queryKey: statusKey, exact: true })
              client.setQueryData(statusKey, (old) => old && ({ ...old, core_upgrade: next }))
              setConfirm(false)
              setVersion(null)
              await client.invalidateQueries({ queryKey: statusKey, exact: true })
            }) }} />
          <Button variant="outline" onClick={() => setVersion(null)}>{t.common.cancel}</Button>
        </div>
      </div>)}
    {lookup.error != null && <ErrorNotice error={lookup.error} retry={() => { void check() }} />}
  </>
}
