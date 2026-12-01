import { useId, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { Confirm, Field, Panel } from '@/components/ResourceUI'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { zhCN as t } from '@/i18n/zh-CN'
import { api } from '@/lib/api'
import { expiry } from '@/lib/format'
import { outboundsQuery, serversQuery } from '@/lib/resources'
import { useOperation } from '@/hooks/use-operation'
import type { Outbound, InstanceStatus, ExitFailure } from '@/types/api'

const ex = t.exitServers
const kinds = ['managed', 'socks5', 'http', 'https'] as const
const failures = ['block', 'direct'] as const

export function Instances({ items }: { items: InstanceStatus[] }) {
  if (!items.length) return <p className="text-sm text-muted-foreground">{ex.unused}</p>
  return <ul className="divide-y">{items.map(instance =>
    <li key={instance.entry_id + '/' + instance.outbound_id} className="space-y-1 py-3 text-sm">
      <Link to={`/servers/${instance.entry_id}?tab=exit`} className="font-medium underline">{instance.entry_name}</Link>
      <span> · {instance.name} · {ex.states[instance.status]}</span>
      {!!instance.checked_at && <p>{ex.checked(expiry(instance.checked_at))}</p>}
      {instance.exit_ip && <p>{ex.proxyIP(instance.exit_ip)}</p>}
      {!!instance.port && <p>{ex.cloudFirewall(instance.port, instance.source)}</p>}
    </li>
  )}</ul>
}

interface EditorProps {
  saved?: Outbound
  definitions: Outbound[]
  serverID?: number
  done: (id: number) => void
  cancel: () => void
}

export function OutboundEditor({ saved, definitions, serverID, done, cancel }: EditorProps) {
  const id = useId()
  const servers = useQuery(serversQuery)
  const cache = useQueryClient()
  const op = useOperation()
  const proxy = saved?.external_proxy
  const [name, setName] = useState(saved?.name ?? '')
  const [kind, setKind] = useState<Outbound['kind']>(saved?.kind ?? 'managed')
  const [failure, setFailure] = useState<ExitFailure>(saved?.failure ?? 'block')
  const [target, setTarget] = useState(saved?.exit_id || 0)
  const [via, setVia] = useState(saved?.via_id || 0)
  const [entry, setEntry] = useState(serverID ?? 0)
  const [host, setHost] = useState(proxy?.host ?? '')
  const [port, setPort] = useState(String(proxy?.port ?? 1080))
  const [username, setUsername] = useState(proxy?.username ?? '')
  const [password, setPassword] = useState('')
  const [tested, setTested] = useState<{ key: string; ip: string }>()
  const choices = (servers.data ?? []).map(s => ({
    value: String(s.id), label: s.name, disabled: !s.is_local && (s.protocol ?? 0) < 7,
  }))
  const entryID = entry || servers.data?.find(s => s.is_local)?.id
  const savedPassword = proxy?.has_password && proxy.type === kind &&
    proxy.host === host.trim() && proxy.username === username && proxy.port === Number(port)
  const body = {
    name: name.trim(), kind, failure,
    ...(kind === 'managed' ? { exit_id: target } : {
      via_id: via,
      external_proxy: {
        type: kind, host: host.trim(), port: Number(port), username,
        ...(savedPassword && !password ? { use_saved_password: true } : { password }),
      },
    }),
  }
  const available = kind === 'managed' ? !!target : !!host.trim() && Number(port) > 0 && Number(port) <= 65535
  const key = JSON.stringify([entryID, body])
  function test() {
    setTested(undefined)
    void op.run(() => api<{ ip: string }>('/outbounds/test', {
      method: 'POST', body: { ...body, server_id: entryID, id: saved?.id },
    }), result => setTested({ key, ip: result.ip }))
  }
  function save() {
    void op.run(() => api<{ id: number }>(saved ? `/outbounds/${saved.id}` : '/outbounds', {
      method: saved ? 'PUT' : 'POST', body,
    }), async result => {
      await cache.invalidateQueries({ queryKey: outboundsQuery.queryKey })
      done(result.id)
    })
  }
  if (servers.isError) return <ErrorNotice error={servers.error} retry={() => { void servers.refetch() }} />
  return <fieldset className="space-y-4 rounded-lg border p-4" disabled={op.pending}
    onKeyDown={e => {
      if (e.key === 'Enter' && e.target instanceof HTMLInputElement) {
        e.preventDefault()
        if (available && name.trim() && !op.pending && !e.nativeEvent.isComposing) save()
      }
    }}>
    <legend className="px-2 font-medium">{saved ? t.common.edit : ex.add}</legend>
    <Field label={ex.name} value={name} onChange={e => setName(e.target.value)} />
    <Label htmlFor={id + 'kind'}>{ex.kind}</Label>
    <ChoiceSelect id={id + 'kind'} value={kind} options={kinds.map(k => ({ value: k, label: k === 'managed' ? ex.managed : k.toUpperCase() }))}
      onChange={value => setKind(value as Outbound['kind'])} />
    {kind === 'managed' ? <>
      <Label htmlFor={id + 'target'}>{ex.managed}</Label>
      <ChoiceSelect id={id + 'target'} value={String(target)} options={[{ value: '0', label: ex.choose }, ...choices]}
        onChange={value => setTarget(Number(value))} />
    </> : <>
      <Field label={ex.proxyHost} value={host} onChange={e => setHost(e.target.value)} />
      <Field label={ex.proxyPort} type="number" min={1} max={65535} value={port} onChange={e => setPort(e.target.value)} />
      <Field label={ex.proxyUser} value={username} onChange={e => setUsername(e.target.value)} />
      <Field label={ex.proxyPassword} type="password" autoComplete="new-password" placeholder={savedPassword ? ex.savedPassword : ''}
        value={password} onChange={e => setPassword(e.target.value)} />
      <p className="text-sm text-muted-foreground">{kind === 'socks5' ? ex.proxyUDP : ex.proxyTCP}</p>
      <Label htmlFor={id + 'via'}>{ex.via}</Label>
      <ChoiceSelect id={id + 'via'} value={String(via)} onChange={value => setVia(Number(value))}
        options={[{ value: '0', label: ex.noVia }, ...definitions.filter(d => d.kind === 'managed' && d.id !== saved?.id)
          .map(d => ({ value: String(d.id), label: d.name }))]} />
    </>}
    <Label htmlFor={id + 'failure'}>{ex.failure}</Label>
    <ChoiceSelect id={id + 'failure'} value={failure} options={failures.map(f => ({ value: f, label: ex.failures[f] }))}
      onChange={value => setFailure(value as ExitFailure)} />
    {failure === 'direct' && <p className="text-sm text-muted-foreground">{ex.fallbackHint}</p>}
    <div className="flex flex-wrap items-center gap-3">
      <Label htmlFor={id + 'entry'}>{ex.entry}</Label>
      <ChoiceSelect id={id + 'entry'} value={String(entryID ?? '')} options={choices} onChange={value => setEntry(Number(value))} />
      <Button type="button" variant="outline" disabled={!available || !entryID} onClick={test}>{ex.proxyTest}</Button>
      {tested?.key === key && <output>{ex.proxyIP(tested.ip)}</output>}
    </div>
    {op.error != null && <ErrorNotice error={op.error} />}
    <div className="flex gap-2">
      <Button type="button" disabled={!available || !name.trim()} onClick={save}>{t.common.save}</Button>
      <Button type="button" variant="outline" onClick={cancel}>{t.common.cancel}</Button>
    </div>
  </fieldset>
}

export function OutboundsPage() {
  const query = useQuery(outboundsQuery)
  const cache = useQueryClient()
  const [editing, setEditing] = useState<number>()
  const [removing, setRemoving] = useState<Outbound>()
  const op = useOperation()
  function remove() {
    if (!removing) return
    void op.run(() => api(`/outbounds/${removing.id}`, { method: 'DELETE' }), async () => {
      setRemoving(undefined)
      setEditing(undefined)
      await cache.invalidateQueries({ queryKey: outboundsQuery.queryKey })
    })
  }
  if (query.isPending) return <Loading />
  if (!query.data) return <ErrorNotice error={query.error} retry={() => { void query.refetch() }} />
  return <div className="space-y-5">
    <div className="flex items-center justify-between">
      <h1 className="text-2xl font-semibold">{ex.title}</h1>
      <Button onClick={() => setEditing(0)}>{ex.add}</Button>
    </div>
    {editing !== undefined && <OutboundEditor key={editing} saved={query.data.find(d => d.id === editing)} definitions={query.data}
      done={() => setEditing(undefined)} cancel={() => setEditing(undefined)} />}
    {!query.data.length && <p>{ex.empty}</p>}
    {query.data.map(d => <Panel key={d.id} title={d.name} hint={d.kind === 'managed' ? ex.managed : d.kind.toUpperCase()}>
      <details>
        <summary className="cursor-pointer">{ex.summary(d.instances.length, d.unhealthy)}</summary>
        <Instances items={d.instances} />
      </details>
      <div className="flex gap-2">
        <Button variant="outline" onClick={() => setEditing(d.id)}>{t.common.edit}</Button>
        <Button variant="outline" onClick={() => { op.reset(); setRemoving(d) }}>{t.common.delete}</Button>
      </div>
    </Panel>)}
    <Confirm open={!!removing} onOpenChange={open => { if (!open) setRemoving(undefined) }} pending={op.pending} error={op.error}
      title={t.common.delete + ' · ' + (removing?.name ?? '')} description={ex.removeHint} onConfirm={remove} />
  </div>
}
