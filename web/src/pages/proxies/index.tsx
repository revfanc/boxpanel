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
import { bytes, expiry } from '@/lib/format'
import { proxiesQuery, serversQuery } from '@/lib/resources'
import { useOperation } from '@/hooks/use-operation'
import type { SavedProxy, InstanceStatus, ProxyProtocol } from '@/types/api'

const ex = t.exitServers
const kinds = ['socks5', 'http', 'https'] as const

export function Instances({ items }: { items: InstanceStatus[] }) {
  if (!items.length) return <p className="text-sm text-muted-foreground">{ex.unused}</p>
  return <ul className="divide-y">{items.map(instance =>
    <li key={instance.entry_id + '/' + instance.target} className="space-y-1 py-3 text-sm">
      <Link to={`/servers/${instance.entry_id}?tab=exit`} className="font-medium underline">{instance.entry_name}</Link>
      <span> · {instance.name} · {ex.states[instance.status]}</span>
      {!!instance.checked_at && <p>{ex.checked(expiry(instance.checked_at))}</p>}
      {instance.forwarded && <p>{t.users.upload} {bytes(instance.forwarded.up)} · {t.users.download} {bytes(instance.forwarded.down)}</p>}
      {instance.exit_ip && <p>{ex.proxyIP(instance.exit_ip)}</p>}
      {!!instance.port && <p>{ex.cloudFirewall(instance.port, instance.source)}</p>}
    </li>
  )}</ul>
}

interface EditorProps {
  saved?: SavedProxy
  serverID?: number
  done: (id: number) => void
  cancel: () => void
}

export function ProxyEditor({ saved, serverID, done, cancel }: EditorProps) {
  const id = useId()
  const servers = useQuery(serversQuery)
  const cache = useQueryClient()
  const op = useOperation()
  const proxy = saved?.proxy
  const [name, setName] = useState(saved?.name ?? '')
  const [kind, setKind] = useState<ProxyProtocol>(proxy?.type ?? 'socks5')
  const [via, setVia] = useState(saved?.via_server_id || 0)
  const [entry, setEntry] = useState(serverID ?? 0)
  const [host, setHost] = useState(proxy?.host ?? '')
  const [port, setPort] = useState(String(proxy?.port ?? 1080))
  const [username, setUsername] = useState(proxy?.username ?? '')
  const [password, setPassword] = useState('')
  const [tested, setTested] = useState<{ key: string; ip: string }>()
  const choices = (servers.data ?? []).map(s => ({
    value: String(s.id), label: s.name, disabled: !s.is_local && (s.protocol ?? 0) < 7,
  }))
  const viaOptions = [{ value: '0', label: ex.noVia }, ...choices.map(s => ({
    ...s, disabled: s.disabled || s.value === String(serverID),
  }))]
  if (via && !choices.some(s => s.value === String(via))) {
    viaOptions.push({ value: String(via), label: ex.viaInvalid, disabled: true })
  }
  const entryID = entry || servers.data?.find(s => s.is_local)?.id
  const savedPassword = proxy?.has_password && proxy.type === kind &&
    proxy.host === host.trim() && proxy.username === username && proxy.port === Number(port)
  const body = {
    name: name.trim(), via_server_id: via,
    proxy: {
      type: kind, host: host.trim(), port: Number(port), username,
      ...(savedPassword && !password ? { use_saved_password: true } : { password }),
    },
  }
  const available = !!host.trim() && Number(port) > 0 && Number(port) <= 65535
  const key = JSON.stringify([entryID, body])
  function test() {
    setTested(undefined)
    void op.run(() => api<{ ip: string }>('/proxies/test', {
      method: 'POST', body: { ...body, server_id: entryID, id: saved?.id },
    }), result => setTested({ key, ip: result.ip }))
  }
  function save() {
    void op.run(() => api<{ id: number }>(saved ? `/proxies/${saved.id}` : '/proxies', {
      method: saved ? 'PUT' : 'POST', body,
    }), async result => {
      await Promise.all([cache.invalidateQueries({ queryKey: proxiesQuery.queryKey }), cache.invalidateQueries({ queryKey: ['exit-targets'] })])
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
    <ChoiceSelect id={id + 'kind'} value={kind} options={kinds.map(k => ({ value: k, label: k.toUpperCase() }))}
      onChange={value => setKind(value as ProxyProtocol)} />
    <Field label={ex.proxyHost} value={host} onChange={e => setHost(e.target.value)} />
    <Field label={ex.proxyPort} type="number" min={1} max={65535} value={port} onChange={e => setPort(e.target.value)} />
    <Field label={ex.proxyUser} value={username} onChange={e => setUsername(e.target.value)} />
    <Field label={ex.proxyPassword} type="password" autoComplete="new-password" placeholder={savedPassword ? ex.savedPassword : ''}
      value={password} onChange={e => setPassword(e.target.value)} />
    <p className="text-sm text-muted-foreground">{kind === 'socks5' ? ex.proxyUDP : ex.proxyTCP}</p>
    <Label htmlFor={id + 'via'}>{ex.via}</Label>
    <ChoiceSelect id={id + 'via'} value={String(via)} onChange={value => setVia(Number(value))}
      options={viaOptions} />
    {via !== 0 && kind !== 'https' && <p className="text-sm">{ex.encryptedAuth}</p>}
    <div className="flex flex-wrap items-center gap-3">
      <Label htmlFor={id + 'entry'}>{ex.entry}</Label>
      <ChoiceSelect id={id + 'entry'} value={String(entryID ?? '')} options={choices} onChange={value => setEntry(Number(value))} />
      <Button type="button" variant="outline" disabled={!available || !entryID || via === entryID} onClick={test}>{ex.proxyTest}</Button>
      {tested?.key === key && <output>{ex.proxyIP(tested.ip)}</output>}
    </div>
    {op.error != null && <ErrorNotice error={op.error} />}
    <div className="flex gap-2">
      <Button type="button" disabled={!available || !name.trim()} onClick={save}>{t.common.save}</Button>
      <Button type="button" variant="outline" onClick={cancel}>{t.common.cancel}</Button>
    </div>
  </fieldset>
}

export function ProxiesPage() {
  const query = useQuery(proxiesQuery)
  const cache = useQueryClient()
  const [editing, setEditing] = useState<number>()
  const [removing, setRemoving] = useState<SavedProxy>()
  const op = useOperation()
  function remove() {
    if (!removing) return
    void op.run(() => api(`/proxies/${removing.id}`, { method: 'DELETE' }), async () => {
      setRemoving(undefined)
      setEditing(undefined)
      await Promise.all([cache.invalidateQueries({ queryKey: proxiesQuery.queryKey }), cache.invalidateQueries({ queryKey: ['exit-targets'] })])
    })
  }
  if (query.isPending) return <Loading />
  if (!query.data) return <ErrorNotice error={query.error} retry={() => { void query.refetch() }} />
  return <div className="space-y-5">
    <div className="flex items-center justify-between">
      <h1 className="text-2xl font-semibold">{ex.title}</h1>
      <Button onClick={() => setEditing(0)}>{ex.add}</Button>
    </div>
    {editing !== undefined && <ProxyEditor key={editing} saved={query.data.find(d => d.id === editing)}
      done={() => setEditing(undefined)} cancel={() => setEditing(undefined)} />}
    {!query.data.length && <p>{ex.empty}</p>}
    {query.data.map(d => <Panel key={d.id} title={d.name} hint={d.proxy.type.toUpperCase()}>
      {d.via_status && <p>{ex.viaInvalid} · {ex.reasons[d.via_status]}</p>}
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
