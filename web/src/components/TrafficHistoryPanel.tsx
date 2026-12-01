import { useId, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { Label } from '@/components/ui/label'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { Empty, Panel } from '@/components/ResourceUI'
import { zhCN as t } from '@/i18n/zh-CN'
import { api } from '@/lib/api'
import { bytes } from '@/lib/format'
import type { TrafficHistory, TrafficMetric, TrafficRange } from '@/types/api'

const h = t.trafficHistory
const ranges: TrafficRange[] = ['24h', '7d', '30d']
const day = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', timeZone: 'UTC' })
const hour = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', hourCycle: 'h23', timeZone: 'UTC' })

export function TrafficHistoryPanel({ scope, id, forwarded = false }: { scope: 'users' | 'servers'; id: number; forwarded?: boolean }) {
  const [range, setRange] = useState<TrafficRange>('24h')
  const [metric, setMetric] = useState<TrafficMetric>('user')
  const [dimension, setDimension] = useState('')
  const field = useId()
  const metrics: TrafficMetric[] = forwarded ? ['user', 'interface', 'forwarded'] : ['user', 'interface']
  metrics.push('inbound','outbound')
  const query = useQuery({
    queryKey: [scope, id, 'traffic-history', metric, range, dimension],
    queryFn: ({ signal }) => api<TrafficHistory>(`/${scope}/${id}/traffic/history?metric=${metric}&range=${range}${dimension ? '&dimension=' + encodeURIComponent(dimension) : ''}`, { signal }),
    refetchInterval: 60_000,
  })
  return <Panel title={h.title} hint={metric === 'user' ? h.userHint : metric === 'interface' ? h.interfaceHint : metric === "forwarded" ? h.forwardedHint : h.routeHint}>
    <div className="flex flex-wrap items-end gap-3">
      {scope === 'servers' && <div className="space-y-1">
        <Label htmlFor={field + '-metric'}>{h.metric}</Label>
        <ChoiceSelect id={field + '-metric'} value={metric} onChange={value => {setMetric(value as TrafficMetric);setDimension("")}}
          options={metrics.map(value => ({ value, label: h.metrics[value] }))} />
      </div>}
      {(metric === 'inbound' || metric === 'outbound') && <div className="space-y-1">
        <Label htmlFor={field + '-dimension'}>{h.dimension}</Label>
        <ChoiceSelect id={field + '-dimension'} value={dimension || '*'} onChange={v => setDimension(v === '*' ? '' : v)}
          options={[{ value: '*', label: h.all }, ...(query.data?.dimensions ?? []).map(value => ({value, label: metric === 'outbound' ? outcomeLabel(value,query.data?.outbound_names) : value}))]} />
      </div>}
      <div className="space-y-1">
        <Label htmlFor={field + '-range'}>{h.range}</Label>
        <ChoiceSelect id={field + '-range'} value={range} onChange={value => setRange(value as TrafficRange)}
          options={ranges.map(value => ({ value, label: h.ranges[value] }))} />
      </div>
    </div>
    {query.isPending ? <Loading /> : query.isError ? <ErrorNotice error={query.error} retry={() => { void query.refetch() }} /> :
      <HistoryBars data={query.data} />}
  </Panel>
}

function outcomeLabel(value: string,names?:Record<string,string>): string {
  if (value.startsWith('fallback/')) return h.fallback + outcomeLabel(value.slice(9),names)
  if (value === 'direct') return t.exitServers.directTarget
  return names?.[value] ?? value
}

function HistoryBars({ data }: { data: TrafficHistory }) {
  const { points, step } = data
  const format = (at: number) => (step === 3600 ? hour : day).format(at * 1000)
  const first = points.at(0), last = points.at(-1)
  if (!first || !last || !points.some(p => p.usage !== null)) return <Empty>{h.empty}</Empty>
  const peak = Math.max(1, ...points.map(p => Math.max(p.usage?.up ?? 0, p.usage?.down ?? 0)))
  const total = points.reduce((sum, p) => ({ up: sum.up + (p.usage?.up ?? 0), down: sum.down + (p.usage?.down ?? 0) }), { up: 0, down: 0 })
  return <>
    <div className="flex flex-wrap gap-4 text-sm tabular-nums">
      <span><i className="mr-1 inline-block size-2 rounded-sm bg-primary" />{t.users.upload} {bytes(total.up)}</span>
      <span><i className="mr-1 inline-block size-2 rounded-sm bg-chart-2" />{t.users.download} {bytes(total.down)}</span>
    </div>
    <div aria-hidden="true">
      <div className="flex h-32 items-end gap-px border-b">
        {points.map(({ at, usage }) => <div key={at} className="flex h-full min-w-0 flex-1 items-end justify-center gap-px"
          title={format(at) + ' UTC · ' + (usage ? t.users.upload + ' ' + bytes(usage.up) + ' · ' + t.users.download + ' ' + bytes(usage.down) : h.noRecord)}>
          {usage ? <>
            <span className="w-2/5 rounded-t-sm bg-primary" style={{ height: (usage.up / peak * 100) + '%', minHeight: usage.up ? 2 : 0 }} />
            <span className="w-2/5 rounded-t-sm bg-chart-2" style={{ height: (usage.down / peak * 100) + '%', minHeight: usage.down ? 2 : 0 }} />
          </> : <span className="w-full border-t border-dashed border-muted-foreground/40" />}
        </div>)}
      </div>
      <div className="flex justify-between text-xs text-muted-foreground"><span>{format(first.at)}</span><span>{format(last.at)} UTC</span></div>
    </div>
    <details className="text-sm"><summary className="cursor-pointer font-medium">{h.details}</summary>
      <table className="mt-2 w-full text-right tabular-nums">
        <thead><tr><th scope="col" className="text-left">{h.time}</th><th scope="col">{t.users.upload}</th><th scope="col">{t.users.download}</th></tr></thead>
        <tbody className="divide-y">{points.map(({at, usage}) => <tr key={at}>
          <th scope="row" className="py-1 text-left font-normal">{format(at)}</th>
          {usage ? <><td>{bytes(usage.up)}</td><td>{bytes(usage.down)}</td></> : <td colSpan={2} className="text-muted-foreground">{h.noRecord}</td>}
        </tr>)}</tbody>
      </table>
    </details>
  </>
}
