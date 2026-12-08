import { RoutingEditor } from './routing'
import { useEffect, useId, useRef, useState } from 'react'
import { useNavigate, useParams, useSearchParams } from 'react-router'
import { useForm, useWatch } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { RadioGroup } from '@/components/ui/radio-group'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { Page, Panel, Field, Toggle, Submit, Notice, BackLink, Empty, RadioCard } from '@/components/ResourceUI'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { inboundQuery, refreshResources, serversQuery } from '@/lib/resources'
import { api } from '@/lib/api'
import { inboundListPath } from '@/lib/navigation'
import { useOperation } from '@/hooks/use-operation'
import { serializePolicy, inboundSchema, inboundDefaults, inboundBody, type InboundFormValues } from '@/schemas/inbound'
import type { Inbound, InboundRoutePolicy, InboundSuggestion, Protocol, RealityTarget, Server } from '@/types/api'
import { zhCN as t } from '@/i18n/zh-CN'

type InboundFormProps = {
  protocol: Protocol
  source?: Inbound | InboundSuggestion
  onSaved?: (inbound: Inbound) => void | Promise<void>
  onBusy?: (busy: boolean) => void
  submitLabel?: string
  initialTargets?: RealityTarget[]
  suggestionError?: unknown
  suggestionHint?: string
  target?: Server
  originalServer?: Server
}
// Only fields used by server generation/firewall affect the restart reminder.
function appliedFields(values: Partial<InboundFormValues>) {
  if (!values.enabled) return [false]
  return [values.enabled, values.port, values.tag,
    ...(values.protocol === 'vless_reality'
      ? [values.server_name, values.handshake_server || values.server_name, values.handshake_port, values.short_ids?.split(',').map((id) => id.trim())]
      : [values.sni, values.up_mbps, values.down_mbps, values.obfs_password, values.clear_obfs, values.hopping, ...(values.hopping ? [values.start, values.end] : [])]),
  ]
}

export function InboundForm({ protocol, source, onSaved, onBusy, submitLabel, initialTargets, suggestionError, suggestionHint, target, originalServer }: InboundFormProps) {
  const existing = source && 'id' in source ? source : undefined
  const form = useForm<InboundFormValues>({ resolver: zodResolver(inboundSchema), defaultValues: inboundDefaults(protocol, source) })
  const values = useWatch({ control: form.control })
  const remote = target ? !target.is_local : !!existing?.key_status
  const moving = !!existing && !!target && target.id !== existing.server_id
  const routingServer = target?.id ?? existing?.server_id
  const [editedRoute, setRouteEdit] = useState<InboundRoutePolicy>()
  const policy = editedRoute ?? existing?.route_policy ?? {default:'direct' as const,failure:'block' as const,rules:[]}
  const changesConfig = !!editedRoute || moving || !existing || JSON.stringify(appliedFields(values)) !== JSON.stringify(appliedFields(inboundDefaults(protocol, existing)))
  const errors = form.formState.errors
  const save = useOperation()
  const client = useQueryClient()
  const navigate = useNavigate()
  const checkingServer = values.handshake_server || values.server_name || ''
  return <Panel title={protocol === 'vless_reality' ? t.inbounds.reality : t.inbounds.hysteria2}>
    <form className="space-y-5" noValidate onSubmit={form.handleSubmit((data) => {
      onBusy?.(true)
      const body = inboundBody(remote || moving ? { ...data, short_ids: '' } : data)
      if (target) body.server_id = target.id
      if (editedRoute) body.route_policy = serializePolicy(editedRoute) ?? undefined
      void save.run(() => api<Inbound>(existing ? `/inbounds/${existing.id}` : '/inbounds', { method: existing ? 'PUT' : 'POST', body }), async (inbound) => { await refreshResources(client); if (onSaved) await onSaved(inbound); else void navigate('/inbounds') }).finally(() => onBusy?.(false))
    })}>
      <fieldset disabled={save.pending} className="min-w-0 space-y-5">
        <Field label={t.inbounds.name} {...form.register('remark')} error={errors.remark?.message} />
        <Field label={t.inbounds.port} hint={protocol === 'vless_reality' ? t.inbounds.sharedRealityPort : undefined} type="number" placeholder={existing ? undefined : t.inbounds.suggestHint} {...form.register('port', { setValueAs: (value: string) => value === '' ? undefined : Number(value) })} error={errors.port?.message} />
        {protocol === 'vless_reality' ? <>
          <Field label={t.inbounds.target} {...form.register('server_name', { onChange: (event: { target: { value: string } }) => {
            // Keep a new node's default handshake in sync until explicitly customized.
            const old = form.getValues('handshake_server')
            if (!existing && (!old || old === values.server_name)) form.setValue('handshake_server', event.target.value)
          } })} error={errors.server_name?.message} hint={remote ? undefined : t.inbounds.manualHint} />
          <RealityProbes key={routingServer ?? 'local'} serverID={routingServer} unused={!existing} server={checkingServer}
            port={values.handshake_port ?? 443} target={target ?? originalServer} remote={remote} initialTargets={initialTargets}
            suggestionError={suggestionError} suggestionHint={suggestionHint} showSuggestion={!save.error}
            onSelect={(name) => {
              form.setValue('server_name', name, { shouldDirty: true, shouldValidate: true })
              form.setValue('handshake_server', name, { shouldDirty: true })
              form.setValue('handshake_port', 443)
            }} />
        </> : <Field label={t.inbounds.sni} {...form.register('sni')} error={errors.sni?.message} />}
        <details className="rounded-lg border p-4" open={Object.keys(errors).some((key) => !['remark', 'port', 'server_name', 'sni'].includes(key)) || undefined}>
          <summary className="cursor-pointer text-sm font-medium">{t.common.advanced}</summary>
          <div className="mt-5 min-w-0 space-y-4">
            <Field label={t.inbounds.tag} {...form.register('tag')} error={errors.tag?.message} />
            <Toggle label={t.common.enabled} checked={values.enabled ?? true} onChange={(value) => form.setValue('enabled', value)} />
            {protocol === 'vless_reality' ? <>
              <Field label={t.inbounds.handshake} {...form.register('handshake_server')} error={errors.handshake_server?.message} />
              <Field label={t.inbounds.handshakePort} type="number" {...form.register('handshake_port', { valueAsNumber: true })} error={errors.handshake_port?.message} />
              <Field label={t.inbounds.fingerprint} {...form.register('fingerprint')} error={errors.fingerprint?.message} />
              {!remote && !moving && <Field label={t.inbounds.shortIDs} {...form.register('short_ids')} error={errors.short_ids?.message} />}
              {!moving && existing?.protocol === 'vless_reality' && existing.options.public_key && <Field label={t.inbounds.publicKey} value={existing.options.public_key} readOnly />}
            </> : <>
              <div className="grid min-w-0 gap-4 sm:grid-cols-2"><Field label={t.inbounds.up} type="number" {...form.register('up_mbps', { valueAsNumber: true })} error={errors.up_mbps?.message} /><Field label={t.inbounds.down} type="number" {...form.register('down_mbps', { valueAsNumber: true })} error={errors.down_mbps?.message} /></div>
              <p className="text-xs text-muted-foreground">{t.inbounds.bandwidthHint}</p>
              <Field label={t.inbounds.obfs} type="password" autoComplete="new-password" disabled={values.clear_obfs} hint={t.inbounds.obfsHint} {...form.register('obfs_password')} error={errors.obfs_password?.message} />
              {existing && <Toggle label={t.inbounds.clearObfs} checked={values.clear_obfs ?? false} onChange={(value) => form.setValue('clear_obfs', value)} />}
              <Toggle label={t.inbounds.hopping} checked={values.hopping ?? false} onChange={(value) => form.setValue('hopping', value)} />
              <div className="grid min-w-0 gap-4 sm:grid-cols-2"><Field label={t.inbounds.start} type="number" {...form.register('start', { valueAsNumber: true })} error={errors.start?.message} /><Field label={t.inbounds.end} type="number" {...form.register('end', { valueAsNumber: true })} error={errors.end?.message} /></div>
            </>}
          </div>
        </details>
        <RoutingEditor serverID={routingServer} value={policy} onChange={setRouteEdit} />
        {remote && <Notice>{t.inbounds.remoteCheck}</Notice>}
        {moving && <Notice>{t.inbounds.moveHint}</Notice>}
        {changesConfig && <p className="text-sm text-muted-foreground">{remote ? t.inbounds.remoteApply : t.common.applyHint}</p>}
        <Submit pending={save.pending} label={submitLabel ?? (existing ? t.common.save : t.common.create)} />
      </fieldset>
      {save.error != null ? <ErrorNotice error={save.error} /> : protocol !== 'vless_reality' && suggestionError != null && <ErrorNotice error={suggestionError} />}
    </form>
  </Panel>
}

function recommendPath(id: number | undefined, facility: string, unused: boolean): `/${string}` {
  const query = new URLSearchParams()
  if (id !== undefined) query.set('server_id', String(id))
  for (const domain of facility.split(/[\s,，]+/).filter(Boolean)) query.append('facility', domain)
  if (unused) query.set('unused', '1')
  return query.size ? `/reality/recommend?${query}` : '/reality/recommend'
}

function RealityProbes({ serverID, unused, server, port, target, remote, initialTargets, suggestionError, suggestionHint, showSuggestion, onSelect }: {
  serverID?: number; unused: boolean; server: string; port: number; target?: Server; remote: boolean
  initialTargets?: RealityTarget[]; suggestionError?: unknown; suggestionHint?: string; showSuggestion: boolean
  onSelect: (server: string) => void
}) {
  const activeRequest = useRef<AbortController | undefined>(undefined)
  useEffect(() => () => activeRequest.current?.abort(), [])
  function startRequest() {
    const controller = new AbortController()
    activeRequest.current = controller
    return controller.signal
  }
  const recommend = useOperation()
  const check = useOperation()
  const [facility, setFacility] = useState('')
  const [targets, setTargets] = useState(initialTargets)
  const [checked, setChecked] = useState<{ result: RealityTarget; port: number }>()
  const result = checked?.result.server === server && checked.port === port ? checked.result : undefined
  const unavailable = remote && target && (target.status === 'offline' ? t.inbounds.probeOffline
    : (target.protocol ?? 0) < 10 ? t.inbounds.probeUpgrade : undefined)
  const error = check.error ?? recommend.error ?? (showSuggestion && !recommend.success ? suggestionError : undefined)
  return <>
    {unavailable ? <Notice>{unavailable}</Notice> : <>
      <Field label={t.inbounds.facilityNames} hint={t.inbounds.facilityHint} value={facility} maxLength={3072}
        onChange={(event) => setFacility(event.target.value)} />
      <div className="flex flex-wrap gap-2">
        <Button type="button" variant="outline" disabled={recommend.pending || check.pending} onClick={() => {
          setTargets(undefined)
          void recommend.run(() => api<{ targets: RealityTarget[] }>(recommendPath(serverID, facility, unused), { signal: startRequest() }), (response) => {
            setTargets(response.targets)
            const first = response.targets[0]
            if (unused && first) onSelect(first.server)
          })
        }}>{recommend.pending ? t.inbounds.recommending : t.inbounds.recommend}</Button>
        <Button type="button" variant="outline" disabled={recommend.pending || check.pending || !server} onClick={() => {
          setChecked(undefined)
          void check.run(() => api<RealityTarget>('/reality/check', { method: 'POST', signal: startRequest(), body: { server_id: serverID, server, port } }),
            (result) => setChecked({ result, port }))
        }}>{check.pending ? t.inbounds.checking : t.inbounds.check}</Button>
      </div>
      {(recommend.pending || check.pending) && remote && <Notice>{t.inbounds.probeWaiting}</Notice>}
      {targets?.length === 0 && ((!suggestionHint && !suggestionError) || recommend.success) && <Empty>{t.inbounds.noTargets}</Empty>}
      {!!targets?.length && <div className="flex flex-wrap gap-2">{targets.map((item) =>
        <Button key={item.server} type="button" variant="outline" className="h-auto max-w-full flex-col items-start gap-0.5 whitespace-normal text-left" onClick={() => onSelect(item.server)}>
          <span>{item.server} · {item.locality && `${t.inbounds.locality[item.locality]} · `}{item.latency_ms} ms</span>
          {item.ip && <span className="break-all font-mono text-xs text-muted-foreground">{item.ip}</span>}
        </Button>
      )}</div>}
      {result && <Notice>{result.ok ? `${t.inbounds.checkOK} · ${result.latency_ms} ms` : result.hint || t.inbounds.checkFailed}</Notice>}
    </>}
    {error != null ? <ErrorNotice error={error} /> : showSuggestion && !recommend.success && suggestionHint && <Notice>{suggestionHint}</Notice>}
  </>
}

export function SuggestedForm({ protocol, ...props }: Omit<InboundFormProps, 'source'>) {
  const server_id = props.target?.id
  const suggestion = useQuery({ queryKey: ['inbound-suggest', protocol, server_id], queryFn: ({ signal }) => api<InboundSuggestion>('/inbounds/suggest', { method: 'POST', body: { protocol, server_id, include_targets: protocol === 'vless_reality' }, signal }), retry: false, staleTime: 0, gcTime: 0, refetchOnWindowFocus: false, refetchOnReconnect: false })
  if (suggestion.isPending) return <Loading label={t.inbounds.suggesting} />
  const data = suggestion.data
  return <InboundForm protocol={protocol} source={data} initialTargets={data?.protocol === 'vless_reality' ? data.targets : undefined}
    suggestionError={suggestion.error} suggestionHint={data?.hint} {...props} />
}
function ServerSelect({ servers, selected, onChange }: { servers: Server[]; selected?: number | null; onChange: (server: Server) => void }) {
  const id = useId()
  const choices = servers.filter((server) => server.is_local || server.status === 'online' || server.status === 'offline')
  if (choices.length < 2 && (selected === undefined || choices.some((server) => server.id === selected))) return null
  const current = selected === undefined ? choices.find((server) => server.is_local)?.id : selected
  const available = choices.some((server) => server.id === current)
  const options = choices.map((server) => ({ value: String(server.id), label: server.is_local ? server.name : `${server.name} · ${t.servers.statuses[server.status]}` }))
  return <div className="space-y-2">
    <Label htmlFor={id}>{t.inbounds.server}</Label>
    <ChoiceSelect id={id} className="max-w-full" value={available ? String(current) : 'unknown'}
      options={available ? options : [{ value: 'unknown', label: t.common.unknown, disabled: true }, ...options]} onChange={(value) => {
      const server = choices.find((row) => String(row.id) === value)
      if (server) onChange(server)
    }} />
  </div>
}

export function NewInboundPage() {
  const servers = useQuery(serversQuery)
  const [params, setParams] = useSearchParams()
  const navigate = useNavigate()
  const [protocol, setProtocol] = useState<Protocol | null>(null)
  const requested = params.get('target') ?? params.get('server') ?? params.get('filter')
  const target = servers.data?.find((server) => String(server.id) === requested && server.status !== 'pending')
  const unavailable = requested !== null && !target
  const returnTo = inboundListPath(params)
  return <Page title={t.pages.newInbound} actions={<BackLink to={returnTo} />}>
    {servers.isError && <ErrorNotice error={servers.error} retry={() => { void servers.refetch() }} />}
    {servers.data && <ServerSelect servers={servers.data} selected={unavailable ? null : target?.id} onChange={(server) => {
      const next = new URLSearchParams(params)
      next.set('target', String(server.id))
      setParams(next, { replace: true })
    }} />}
    {unavailable && (servers.isPending ? <Loading /> : servers.data && <Notice>{t.inbounds.serverUnavailable}</Notice>)}
    <fieldset disabled={unavailable} className="min-w-0">
      <legend id="inbound-protocol" className="mb-3 text-sm font-medium">{t.inbounds.protocol}</legend>
      <RadioGroup aria-labelledby="inbound-protocol" value={protocol} onValueChange={(value) => {
        if (value === 'vless_reality' || value === 'hysteria2') setProtocol(value)
      }} disabled={unavailable} className="gap-4 sm:grid-cols-2">
        <RadioCard value="vless_reality" label={t.inbounds.reality} hint={t.inbounds.realityHint} className="p-5" />
        <RadioCard value="hysteria2" label={t.inbounds.hysteria2} hint={t.inbounds.hysteriaHint} className="p-5" />
      </RadioGroup>
    </fieldset>
    {protocol && !unavailable && <SuggestedForm key={`${protocol}:${target?.id ?? ''}`} protocol={protocol} target={target} onSaved={() => navigate(returnTo)} />}
  </Page>
}
export function EditInboundPage() {
  const { id = '' } = useParams()
  const [params] = useSearchParams()
  const returnTo = inboundListPath(params)
  const inbound = useQuery(inboundQuery(id))
  return <Page title={t.pages.editInbound} actions={<BackLink to={returnTo} />}>
    {inbound.isPending ? <Loading /> : inbound.isError ? <ErrorNotice error={inbound.error} retry={() => { void inbound.refetch() }} /> : <EditableInbound key={inbound.data.id} inbound={inbound.data} returnTo={returnTo} />}
  </Page>
}


function EditableInbound({ inbound, returnTo }: { inbound: Inbound; returnTo: string }) {
  const servers = useQuery(serversQuery)
  const navigate = useNavigate()
  const [target, setTarget] = useState<Server>()
  return <>
    {servers.isError && <ErrorNotice error={servers.error} retry={() => { void servers.refetch() }} />}
    {servers.data && <ServerSelect servers={servers.data} selected={target?.id ?? inbound.server_id} onChange={setTarget} />}
    <InboundForm protocol={inbound.protocol} source={inbound} target={target} originalServer={servers.data?.find((row) => row.id === inbound.server_id)}
      onSaved={() => navigate(returnTo)} />
  </>
}
