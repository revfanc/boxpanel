import { useId, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChoiceSelect } from '@/components/ChoiceSelect'
import { ErrorNotice } from '@/components/Feedback'
import { Button } from '@/components/ui/button'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { zhCN as t } from '@/i18n/zh-CN'
import { outboundsQuery } from '@/lib/resources'
import { OutboundEditor } from '@/pages/outbounds'
import type { DestinationMatch, InboundRoutePolicy } from '@/types/api'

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
  const query = useQuery(outboundsQuery)
  const [advanced, setAdvanced] = useState(false)
  const [creating, setCreating] = useState(false)
  const id = useId()
  const definitions = query.data ?? []
  const options = [{ value: '0', label: ex.directTarget }, ...definitions.map(d => ({
    value: String(d.id), label: d.name,
    disabled: !!serverID && (d.exit_id === serverID || definitions.some(v => v.id === d.via_id && v.exit_id === serverID)),
  }))]
  function choices(selected: number) {
    return options.some(o => o.value === String(selected)) ? options :
      [...options, { value: String(selected), label: ex.missing(selected), disabled: true }]
  }
  const singleRule = value.default === 0 && value.rules.length === 1 ? value.rules[0] : undefined
  const simple = value.rules.length === 0 || !!singleRule
  const selected = singleRule?.outbound ?? value.default
  function select(target: number) {
    onChange(singleRule && target !== 0
      ? { default: 0, rules: [{ ...singleRule, outbound: target }] }
      : { default: target, rules: [] })
  }
  function moveUp(index: number) {
    const rules = value.rules.slice()
    rules.splice(index - 1, 0, ...rules.splice(index, 1))
    onChange({ ...value, rules })
  }
  return <fieldset className="space-y-4 rounded-lg border p-4">
    <legend>{ex.routing}</legend>
    {query.isError && <ErrorNotice error={query.error} retry={() => { void query.refetch() }} />}
    {simple && !advanced && <>
      <Label htmlFor={id}>{ex.target}</Label>
      <ChoiceSelect id={id} value={String(selected)} options={[...choices(selected), { value: 'new', label: ex.add }]}
        onChange={v => v === 'new' ? setCreating(true) : select(Number(v))} />
      {selected > 0 && <>
        <Label htmlFor={id + 'scope'}>{ex.mode}</Label>
        <ChoiceSelect id={id + 'scope'} value={singleRule ? 'matched' : 'all'}
          options={[{ value: 'all', label: ex.all }, { value: 'matched', label: ex.onlyMatching }]}
          onChange={v => onChange(v === 'all' ? { default: selected, rules: [] }
            : { default: 0, rules: [{ match: initialMatch(), outbound: selected }] })} />
      </>}
      {singleRule && <MatchFields value={singleRule.match}
        change={match => onChange({ default: 0, rules: [{ match, outbound: selected }] })} />}
    </>}
    {creating && <OutboundEditor definitions={definitions} serverID={serverID}
      done={n => { select(n); setCreating(false) }} cancel={() => setCreating(false)} />}
    <details className="space-y-3" open={advanced} onToggle={e => setAdvanced(e.currentTarget.open)}>
      <summary className="cursor-pointer">{ex.advanced}</summary>
      {advanced && <>
        <p className="text-sm text-muted-foreground">{ex.routeHint}</p>
        <Label htmlFor={id + 'default'}>{ex.unmatched}</Label>
        <ChoiceSelect id={id + 'default'} value={String(value.default)} options={choices(value.default)}
          onChange={v => onChange({ ...value, default: Number(v) })} />
        {value.rules.map((rule, index) => {
          function replace(next: typeof rule) {
            onChange({ ...value, rules: value.rules.map((r, i) => i === index ? next : r) })
          }
          return <fieldset key={index} className="space-y-3 rounded-md border p-3">
            <legend>{ex.ruleNumber(index + 1)}</legend>
            <ChoiceSelect aria-label={ex.ruleTarget} value={String(rule.outbound)} options={choices(rule.outbound)}
              onChange={v => replace({ ...rule, outbound: Number(v) })} />
            <MatchFields value={rule.match} change={match => replace({ ...rule, match })} />
            <Button type="button" variant="outline" disabled={index === 0} onClick={() => moveUp(index)}>{ex.moveUp}</Button>
            <Button type="button" variant="outline"
              onClick={() => onChange({ ...value, rules: value.rules.filter((_, i) => i !== index) })}>{ex.removeRule}</Button>
          </fieldset>
        })}
        <Button type="button" variant="outline" disabled={value.rules.length >= 32}
          onClick={() => onChange({ ...value, rules: [...value.rules, { outbound: 0, match: initialMatch() }] })}>{ex.addRule}</Button>
      </>}
    </details>
  </fieldset>
}
