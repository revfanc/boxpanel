import { useQuery } from '@tanstack/react-query'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { Notice, Panel } from '@/components/ResourceUI'
import { zhCN as t } from '@/i18n/zh-CN'
import { bytes } from '@/lib/format'
import { serverExitQuery } from '@/lib/resources'
import { Instances } from '@/pages/outbounds'

export function ServerExitTab({ serverID }: { serverID: number }) {
  const query = useQuery(serverExitQuery(serverID))
  if (query.isPending) return <Loading />
  if (!query.data) return <ErrorNotice error={query.error} retry={() => { void query.refetch() }} />
  const { supported, instances, incoming, forwarded } = query.data
  return <>
    {!supported && <Notice>{t.exitServers.waiting}</Notice>}
    <Panel title={t.exitServers.outgoing}><Instances items={instances} /></Panel>
    <Panel title={t.exitServers.incoming}><Instances items={incoming} /></Panel>
    <Panel title={t.exitServers.forwarded} hint={t.exitServers.forwardedHint}>
      <p>{t.users.upload} {bytes(forwarded.up)} · {t.users.download} {bytes(forwarded.down)}</p>
    </Panel>
  </>
}
