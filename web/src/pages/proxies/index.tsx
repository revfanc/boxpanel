import { useId, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Dialog, DialogContent, DialogTitle } from '@/components/ui/dialog'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { Confirm, Field, Toggle } from '@/components/ResourceUI'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { networkLabel, zhCN as t } from '@/i18n/zh-CN'
import { api } from '@/lib/api'
import { proxiesQuery } from '@/lib/resources'
import { useOperation } from '@/hooks/use-operation'
import type { SavedProxy, ProxyProtocol, ProxyTestResult } from '@/types/api'

const ex = t.exitServers
const kinds = ['socks5', 'http', 'https'] as const

function TestResult({ result }: { result: ProxyTestResult }) {
  return <output>{result.ip && <span>{ex.proxyIP(result.ip)}</span>} {result.tcp && networkLabel(result)}</output>
}

interface EditorProps {
  saved?: SavedProxy
  done: (id: number) => void
  cancel: () => void
}

export function ProxyEditor({ saved, done, cancel }: EditorProps) {
  const id = useId()
  const cache = useQueryClient()
  const op = useOperation()
  const proxy = saved?.proxy
  const [name, setName] = useState(saved?.name ?? '')
  const [kind, setKind] = useState<ProxyProtocol>(proxy?.type ?? 'socks5')
  const [udpIPv4, setUDPIPv4] = useState(proxy?.udp_ipv4 ?? false)
  const [host, setHost] = useState(proxy?.host ?? '')
  const [port, setPort] = useState(String(proxy?.port ?? 1080))
  const [username, setUsername] = useState(proxy?.username ?? '')
  const [password, setPassword] = useState('')
  const [tested, setTested] = useState<{ key: string; result: ProxyTestResult }>()
  const savedPassword = proxy?.has_password && proxy.type === kind &&
    proxy.host === host.trim() && proxy.username === username && proxy.port === Number(port)
  const body = {
    name: name.trim(),
    proxy: {
      type: kind, host: host.trim(), port: Number(port), username,
      ...(kind === 'socks5' && udpIPv4 ? { udp_ipv4: true } : {}),
      ...(savedPassword && !password ? { use_saved_password: true } : { password }),
    },
  }
  const available = !!host.trim() && Number(port) > 0 && Number(port) <= 65535
  const key = JSON.stringify(body)
  function test() {
    setTested(undefined)
    void op.run(() => api<ProxyTestResult>('/proxies/test', {
      method: 'POST', body: { ...body, id: saved?.id },
    }), result => setTested({ key, result }))
  }
  function save() {
    void op.run(() => api<{ id: number }>(saved ? `/proxies/${saved.id}` : '/proxies', {
      method: saved ? 'PUT' : 'POST', body,
    }), async result => {
      await Promise.all([cache.invalidateQueries({ queryKey: proxiesQuery.queryKey }), cache.invalidateQueries({ queryKey: ['exit-targets'] })])
      done(result.id)
    })
  }
  return <Dialog open onOpenChange={open => { if (!open && !op.pending) cancel() }}>
    <DialogContent className="max-h-[90dvh] overflow-y-auto">
      <DialogTitle>{saved ? t.common.edit + ' · ' + saved.name : ex.add}</DialogTitle>
      <form onSubmit={e => { e.preventDefault(); e.stopPropagation(); if (available && name.trim()) save() }}>
        <fieldset disabled={op.pending} className="space-y-4">
          <Field label={ex.name} value={name} onChange={e => setName(e.target.value)} />
          <Label htmlFor={id + 'kind'}>{ex.kind}</Label>
          <ChoiceSelect id={id + 'kind'} value={kind} options={kinds.map(k => ({ value: k, label: k.toUpperCase() }))}
            onChange={value => setKind(value as ProxyProtocol)} />
          <Field label={ex.proxyHost} value={host} onChange={e => setHost(e.target.value)} />
          <Field label={ex.proxyPort} type="number" min={1} max={65535} value={port} onChange={e => setPort(e.target.value)} />
          <Field label={ex.proxyUser} value={username} onChange={e => setUsername(e.target.value)} />
          <Field label={ex.proxyPassword} type="password" autoComplete="new-password" placeholder={savedPassword ? ex.savedPassword : ''}
            value={password} onChange={e => setPassword(e.target.value)} />
          {kind === 'socks5' && <Toggle label={ex.proxyIPv4} hint={ex.proxyIPv4Hint} checked={udpIPv4} onChange={setUDPIPv4} />}
          <p className="text-sm text-muted-foreground">{kind === 'socks5' ? ex.proxyUDP : ex.proxyTCP}</p>
          <p className="text-sm text-muted-foreground">{ex.testHint}</p>
          <div className="flex flex-wrap items-center gap-3">
            <Button type="button" variant="outline" disabled={!available} onClick={test}>{ex.proxyTest}</Button>
            {tested?.key === key && <TestResult result={tested.result} />}
          </div>
          {op.error != null && <ErrorNotice error={op.error} />}
          <div className="flex gap-2">
            <Button type="submit" disabled={!available || !name.trim()}>{t.common.save}</Button>
            <Button type="button" variant="outline" onClick={cancel}>{t.common.cancel}</Button>
          </div>
        </fieldset>
      </form>
    </DialogContent>
  </Dialog>
}

function ProxyRow({ item, edit, remove }: { item: SavedProxy; edit: () => void; remove: () => void }) {
  const op = useOperation()
  const [tested, setTested] = useState<ProxyTestResult>()
  const { type, host, port, username, has_password } = item.proxy
  function test() {
    setTested(undefined)
    void op.run(() => api<ProxyTestResult>('/proxies/test', { method: 'POST', body: {
      id: item.id, proxy: { type, host, port, username, udp_ipv4: item.proxy.udp_ipv4, use_saved_password: has_password },
    } }), setTested)
  }
  return <tr className="align-top [&>td]:px-4 [&>td]:py-3">
    <th scope="row" className="px-4 py-3 font-medium">{item.name}</th>
    <td>{type.toUpperCase()}{item.proxy.udp_ipv4 && <div className="text-xs text-muted-foreground">{ex.proxyIPv4}</div>}</td>
    <td>{host.includes(':') ? '[' + host + ']' : host}:{port}</td>
    <td>{has_password ? ex.withAuth : ex.withoutAuth}</td>
    <td>{item.inbound_count}</td>
    <td>{ex.proxyHealth(item.inbound_count, item.unhealthy, item.pending)}{item.paths?.map(path => <div key={path.entry_id}>{path.entry} · {networkLabel(path)}</div>)}</td>
    <td>
      <div className="flex gap-2">
        <Button size="sm" variant="outline" disabled={op.pending} onClick={test}>{ex.proxyTest}</Button>
        <Button size="sm" variant="outline" disabled={op.pending} onClick={() => { setTested(undefined); op.reset(); edit() }}>{t.common.edit}</Button>
        <Button size="sm" variant="ghost" className="text-destructive" onClick={remove}>{t.common.delete}</Button>
      </div>
      {tested && <TestResult result={tested} />}
      {op.error != null && <ErrorNotice error={op.error} />}
    </td>
  </tr>
}

export function ProxiesPage() {
  const query = useQuery(proxiesQuery)
  const cache = useQueryClient()
  const [editing, setEditing] = useState<SavedProxy | null>()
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
      <Button onClick={() => setEditing(null)}>{ex.add}</Button>
    </div>
    {editing !== undefined && <ProxyEditor saved={editing ?? undefined}
      done={() => setEditing(undefined)} cancel={() => setEditing(undefined)} />}
    {!query.data.length ? <p>{ex.empty}</p> : <div className="overflow-x-auto rounded-xl border">
      <table className="w-full text-left text-sm" aria-label={ex.title}>
        <caption className="caption-top px-4 py-2 text-left text-sm text-muted-foreground">{ex.probeHint}</caption>
        <thead className="border-b bg-muted/40 text-muted-foreground"><tr>
          {[ex.name, ex.kind, ex.address, ex.auth, ex.inboundCount, ex.health, t.inbounds.actions].map(label =>
            <th scope="col" key={label} className="whitespace-nowrap px-4 py-3 font-medium">{label}</th>)}
        </tr></thead>
        <tbody className="divide-y">{query.data.map(item =>
          <ProxyRow key={item.id} item={item} edit={() => setEditing(item)}
            remove={() => { op.reset(); setRemoving(item) }} />)}</tbody>
      </table>
    </div>}
    <Confirm open={!!removing} onOpenChange={open => { if (!open) setRemoving(undefined) }} pending={op.pending} error={op.error}
      title={t.common.delete + ' · ' + (removing?.name ?? '')} description={ex.removeHint} onConfirm={remove} />
  </div>
}
