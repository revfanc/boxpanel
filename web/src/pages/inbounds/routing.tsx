import { useId, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { Notice } from '@/components/ResourceUI'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { zhCN as t } from '@/i18n/zh-CN'
import { serverExitQuery, serversQuery } from '@/lib/resources'
import type { InboundRoutePolicy } from '@/types/api'

const ex = t.exitServers
const inherit = ':inherit'
type Step = InboundRoutePolicy['rules'][number]

export function RoutingEditor({serverID, value, onChange}: {
  serverID?: number; value: InboundRoutePolicy | null; onChange: (policy: InboundRoutePolicy | null) => void
}) {
  const [open,setOpen] = useState(false)
  const servers = useQuery({...serversQuery, enabled: open && !serverID})
  const id = serverID ?? servers.data?.find(server => server.is_local)?.id
  const settings = useQuery({...serverExitQuery(id ?? 0), enabled: open && !!id})
  const label = useId()
  const data = settings.data
  const options = [{value:'direct',label:ex.directTarget},
    ...(data?.has_default ? [{value:'default',label:ex.defaultResource}] : []),
    ...Array.from(new Set([...(data?.outbounds ?? []), ...(data?.shared_outbounds ?? [])])).map(name => ({value:name,label:name}))]
  const choices = (selected: string) => options.some(option => option.value === selected)
    ? options : [...options,{value:selected,label:ex.missing(selected),disabled:true}]
  function updateRule(index: number, step: Step) {
    if (value) onChange({...value, rules:value.rules.map((existing,i) => i === index ? step : existing)})
  }
  return <details className="rounded-lg border p-4" open={open} onToggle={e => setOpen(e.currentTarget.open)}>
    <summary className="cursor-pointer text-sm font-medium">{ex.routing} · {value ? value.default === 'direct' ? ex.directTarget : value.default === 'default' ? ex.defaultResource : value.default : ex.inherit}</summary>
    {open && <div className="mt-4 space-y-4">
      {settings.isError || (!id && servers.isError) ? <ErrorNotice error={settings.error ?? servers.error} retry={() => {void (id ? settings.refetch() : servers.refetch())}} />
        : !data ? <Loading /> : !data.routing_supported ? <Notice>{ex.needsUpgrade}</Notice> : <>
        <Label htmlFor={label}>{ex.defaultTarget}</Label>
        <ChoiceSelect id={label} value={value?.default ?? inherit} options={[{value:inherit,label:ex.inherit},...choices(value?.default ?? 'direct')]}
          onChange={target => onChange(target === inherit ? null : {default:target,rules:value?.rules ?? []})} />
        {value && <>
          <p className="text-sm text-muted-foreground">{ex.routeHint}</p>
          {value.rules.map((step,i) => <fieldset key={i} className="space-y-3 rounded-md border p-3">
            <legend>{ex.ruleNumber(i+1)}</legend>
            <Label htmlFor={label + '-target-' + i}>{ex.ruleTarget}</Label>
            <ChoiceSelect id={label + '-target-' + i} value={step.outbound} options={choices(step.outbound)}
              onChange={outbound => updateRule(i,{...step,outbound})} />
            <div className="flex flex-wrap gap-4">{(['ai','streaming'] as const).map(preset =>
              <Label key={preset}><Checkbox checked={step.match.presets.includes(preset)} onCheckedChange={checked =>
                updateRule(i,{...step,match:{...step.match,presets:checked ? [...step.match.presets,preset] : step.match.presets.filter(p => p !== preset)}})} />
                {ex.presets[preset]}</Label>)}</div>
            {(['domains','domain_suffixes'] as const).map(field => <div key={field} className="space-y-2">
              <Label htmlFor={label + field + i}>{field === 'domains' ? ex.domains : ex.suffixes}</Label>
              <Textarea id={label + field + i} rows={2} value={step.match[field].join('\n')} onChange={e =>
                updateRule(i,{...step, match:{...step.match,[field]:e.target.value.split('\n')}})} />
            </div>)}
            <div className="flex gap-2"><Button type="button" variant="outline" disabled={i===0} onClick={() => {
              const rules = [...value.rules]
              rules.splice(i-1,0,...rules.splice(i,1))
              onChange({...value,rules})
            }}>{ex.moveUp}</Button>
              <Button type="button" variant="outline" onClick={() => onChange({...value,rules:value.rules.filter((_,index) => index!==i)})}>{ex.removeRule}</Button></div>
          </fieldset>)}
          <Button type="button" variant="outline" disabled={value.rules.length>=32} onClick={() => onChange({...value,rules:[...value.rules,
            {outbound:'direct',match:{presets:[],domains:[],domain_suffixes:[]}}]})}>{ex.addRule}</Button>
        </>}
      </>}
    </div>}
  </details>
}
