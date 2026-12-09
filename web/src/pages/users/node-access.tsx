import { useId } from 'react'
import { Collapsible } from '@base-ui/react/collapsible'
import { useController, type Control } from 'react-hook-form'
import { useQuery } from '@tanstack/react-query'
import { ChevronDown } from 'lucide-react'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { ErrorNotice } from '@/components/Feedback'
import { inboundsQuery, serversQuery } from '@/lib/resources'
import { zhCN as t } from '@/i18n/zh-CN'
import type { UserFormValues } from '@/schemas/user'

export function NodeAccess({ control, error }: { control: Control<UserFormValues>; error?: string }) {
  const id = useId()
  const { field: { value: all, onChange: setAll, onBlur, ref } } = useController({ control, name: 'all_servers' })
  const { field: whole } = useController({ control, name: 'server_ids' })
  const { field: selected } = useController({ control, name: 'inbound_ids' })
  const servers = useQuery({ ...serversQuery, enabled: !all })
  const inbounds = useQuery({ ...inboundsQuery, enabled: !all })
  return <fieldset className="min-w-0 space-y-2">
    <legend className="mb-1 text-sm font-medium">{t.users.servers}</legend>
    <Label htmlFor={id} className="min-h-9 cursor-pointer gap-3 font-normal">
      <Checkbox id={id} checked={all} onCheckedChange={setAll} onBlur={onBlur} ref={ref} />
      {t.users.allServers}
    </Label>
    {!all && <>
      <p className="text-sm text-muted-foreground">{t.users.serversHint}</p>
      {(servers.isPending || inbounds.isPending) && <p role="status">{t.common.loading}</p>}
      {servers.isError && <ErrorNotice error={servers.error} retry={() => { void servers.refetch() }} />}
      {inbounds.isError && <ErrorNotice error={inbounds.error} retry={() => { void inbounds.refetch() }} />}
      {!inbounds.isPending && servers.data?.map((server) => {
        const nodes = inbounds.data?.filter((node) => node.server_id === server.id) ?? []
        const ids = new Set(nodes.map((node) => node.id))
        const full = whole.value.includes(server.id)
        const count = selected.value.filter((node) => ids.has(node)).length
        const supported = server.is_local || (server.protocol ?? 0) >= 14
        const serverName = server.is_local ? server.name : `${server.name} · ${server.public_host}`
        return <Collapsible.Root key={server.id} defaultOpen={servers.data.length === 1 || full || count > 0}
          className="min-w-0 rounded-lg border">
          <Collapsible.Trigger className="group flex min-h-11 w-full items-center gap-2 rounded-lg px-3 text-start text-sm focus-visible:ring-2 focus-visible:ring-ring">
            <ChevronDown aria-hidden className="size-4 shrink-0 -rotate-90 group-data-[panel-open]:rotate-0" />
            <span className="min-w-0 flex-1 break-words font-medium">{serverName}</span>
            <span className="shrink-0 text-xs text-muted-foreground">{full ? t.users.wholeServerSummary : inbounds.data && t.users.fixedNodes(count, nodes.length)}</span>
          </Collapsible.Trigger>
          <Collapsible.Panel className="space-y-1 border-t px-3 py-2">
            <Label className="min-h-9 cursor-pointer gap-3 font-normal">
              <Checkbox checked={full} onCheckedChange={(checked) => {
                whole.onChange(checked ? [...whole.value, server.id] : whole.value.filter((sid) => sid !== server.id))
                selected.onChange(selected.value.filter((iid) => !ids.has(iid)))
              }} />
              {t.users.wholeServer}
            </Label>
            {!supported && <p className="text-sm text-muted-foreground">{t.users.accessUpgrade}</p>}
            {inbounds.isSuccess && !nodes.length && <p className="text-sm text-muted-foreground">{t.users.noInbounds}</p>}
            {nodes.map((node) => <Label key={node.id} className="min-h-9 cursor-pointer gap-3 ps-5 font-normal">
              <Checkbox className="data-disabled:opacity-50" disabled={!supported && (full || !selected.value.includes(node.id))} checked={full || selected.value.includes(node.id)}
                onCheckedChange={(checked) => {
                  if (full) {
                    // Revoking an inherited node turns the remaining siblings into fixed grants.
                    whole.onChange(whole.value.filter((sid) => sid !== server.id))
                    selected.onChange([...selected.value.filter((iid) => !ids.has(iid)), ...nodes.filter((n) => n.id !== node.id).map((n) => n.id)])
                  } else {
                    selected.onChange(checked ? [...selected.value, node.id] : selected.value.filter((iid) => iid !== node.id))
                  }
                }} />
              <span className="min-w-0 break-all">{node.remark || node.tag} · {node.protocol === 'vless_reality' ? t.inbounds.reality : t.inbounds.hysteria2} · {node.port}{node.enabled ? '' : ` · ${t.common.disabled}`}</span>
            </Label>)}
          </Collapsible.Panel>
        </Collapsible.Root>
      })}
    </>}
    {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
  </fieldset>
}
