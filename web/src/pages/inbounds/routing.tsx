import { useId, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { ErrorNotice } from '@/components/Feedback'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { zhCN as t } from '@/i18n/zh-CN'
import { exitTargetsQuery } from '@/lib/resources'
import { ProxyEditor } from '@/pages/proxies'
import type { DestinationMatch, InboundRoutePolicy, ExitTarget, TargetChoice, ExitFailure } from '@/types/api'

const ex = t.exitServers
const initialMatch = (): DestinationMatch => ({ presets: ['ai', 'streaming'], domains: [], domain_suffixes: [] })

function MatchFields({ value, change }: { value: DestinationMatch; change: (next: DestinationMatch) => void }) {
  const id = useId()
  return <div className="space-y-3">
    <div className="flex flex-wrap gap-3">
      {(['ai', 'streaming'] as const).map(preset => <Label key={preset}>
        <Checkbox checked={value.presets.includes(preset)} onCheckedChange={checked => change({
          ...value, presets: checked ? [...value.presets, preset] : value.presets.filter(p => p !== preset),
        })} />
        {ex.presets[preset]}
      </Label>)}
    </div>
    {(['domains', 'domain_suffixes'] as const).map(field => <div key={field}>
      <Label htmlFor={id + field}>{field === 'domains' ? ex.domains : ex.suffixes}</Label>
      <Textarea id={id + field} rows={2} value={value[field].join('\n')}
        onChange={e => change({ ...value, [field]: e.target.value.split('\n') })} />
    </div>)}
  </div>
}

interface RoutingProps {
  serverID?: number
  value: InboundRoutePolicy
  onChange: (policy: InboundRoutePolicy) => void
}

export function RoutingEditor({ serverID, value, onChange }: RoutingProps) {
  const query = useQuery(exitTargetsQuery(serverID))
  const [advanced, setAdvanced] = useState(false)
  const [creating, setCreating] = useState(false)
  const id = useId()
  const group = (items: TargetChoice[], name: string) => items.map(item => ({
    value: item.target,
    label: [item.name, item.reason ? ex.reasons[item.reason] : item.status && ex.states[item.status],
      item.inbound_count !== undefined && item.unhealthy !== undefined && ex.proxyHealth(item.inbound_count, item.unhealthy),
    ].filter(Boolean).join(' · '),
    group: name, disabled: !!item.reason,
  }))
  const options = [{ value: 'direct', label: ex.directTarget }, ...group(query.data?.servers ?? [], ex.servers),
    ...group(query.data?.proxies ?? [], ex.title)]
  function choices(selected: ExitTarget) {
    return options.some(o => o.value === selected) ? options :
      [...options, { value: selected, label: ex.missing(selected), disabled: true }]
  }
  const selectedTargets = new Set([value.default, ...value.rules.map(r => r.target)])
  const unavailable = [...(query.data?.servers ?? []), ...(query.data?.proxies ?? [])]
    .filter(item => selectedTargets.has(item.target) && item.reason)
  const singleRule = value.default === 'direct' && value.rules.length === 1 ? value.rules[0] : undefined
  const simple = value.rules.length === 0 || !!singleRule
  const selected = singleRule?.target ?? value.default
  function select(target: ExitTarget) {
    onChange(singleRule && target !== 'direct'
      ? { ...value, default: 'direct', rules: [{ ...singleRule, target }] }
      : { ...value, default: target, rules: [] })
  }
  function moveUp(index: number) {
    const rules = value.rules.slice()
    rules.splice(index - 1, 0, ...rules.splice(index, 1))
    onChange({ ...value, rules })
  }
  return <fieldset className="space-y-4 rounded-lg border p-4">
    <legend>{ex.routing}</legend>
    {query.isError && <ErrorNotice error={query.error} retry={() => { void query.refetch() }} />}
    {unavailable.map(item => <p key={item.target} className="text-sm">{item.name} · {ex.reasons[item.reason!]}</p>)}
    {simple && !advanced && <>
      <Label htmlFor={id}>{ex.target}</Label>
      <ChoiceSelect id={id} value={String(selected)} options={[...choices(selected), { value: 'new', label: ex.add }]}
        onChange={v => v === 'new' ? setCreating(true) : select(v as ExitTarget)} />
      {selected !== 'direct' && <>
        <Label htmlFor={id + 'scope'}>{ex.mode}</Label>
        <ChoiceSelect id={id + 'scope'} value={singleRule ? 'matched' : 'all'}
          options={[{ value: 'all', label: ex.all }, { value: 'matched', label: ex.onlyMatching }]}
          onChange={v => onChange(v === 'all' ? { ...value, default: selected, rules: [] }
            : { ...value, default: 'direct', rules: [{ match: initialMatch(), target: selected }] })} />
      </>}
      {singleRule && <MatchFields value={singleRule.match}
        change={match => onChange({ ...value, default: 'direct', rules: [{ match, target: selected }] })} />}
    </>}
    {creating && <ProxyEditor
      done={n => { select(`p:${n}`); setCreating(false) }} cancel={() => setCreating(false)} />}
    <Label htmlFor={id + 'failure'}>{ex.failure}</Label>
    <ChoiceSelect id={id + 'failure'} value={value.failure}
      options={(['block', 'direct'] as const).map(f => ({ value: f, label: ex.failures[f] }))}
      onChange={v => onChange({ ...value, failure: v as ExitFailure })} />
    {value.failure === 'direct' && <p className="text-sm">{ex.fallbackHint}</p>}
    <details className="space-y-3" open={advanced} onToggle={e => setAdvanced(e.currentTarget.open)}>
      <summary className="cursor-pointer">{ex.advanced}</summary>
      {advanced && <>
        <p className="text-sm text-muted-foreground">{ex.routeHint}</p>
        <Label htmlFor={id + 'default'}>{ex.unmatched}</Label>
        <ChoiceSelect id={id + 'default'} value={String(value.default)} options={choices(value.default)}
          onChange={v => onChange({ ...value, default: v as ExitTarget })} />
        {value.rules.map((rule, index) => {
          function replace(next: typeof rule) {
            onChange({ ...value, rules: value.rules.map((r, i) => i === index ? next : r) })
          }
          return <fieldset key={index} className="space-y-3 rounded-md border p-3">
            <legend>{ex.ruleNumber(index + 1)}</legend>
            <ChoiceSelect aria-label={ex.ruleTarget} value={String(rule.target)} options={choices(rule.target)}
              onChange={v => replace({ ...rule, target: v as ExitTarget })} />
            <MatchFields value={rule.match} change={match => replace({ ...rule, match })} />
            <Button type="button" variant="outline" disabled={index === 0} onClick={() => moveUp(index)}>{ex.moveUp}</Button>
            <Button type="button" variant="outline"
              onClick={() => onChange({ ...value, rules: value.rules.filter((_, i) => i !== index) })}>{ex.removeRule}</Button>
          </fieldset>
        })}
        <Button type="button" variant="outline" disabled={value.rules.length >= 32}
          onClick={() => onChange({ ...value, rules: [...value.rules, { target: 'direct', match: initialMatch() }] })}>{ex.addRule}</Button>
      </>}
    </details>
  </fieldset>
}
