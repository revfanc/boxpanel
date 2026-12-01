import type { ComponentProps } from 'react'
import { Select, SelectContent, SelectGroup, SelectLabel, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'

export function ChoiceSelect({ value, options, onChange, name, disabled, ...trigger }: Omit<ComponentProps<typeof SelectTrigger>, 'onChange' | 'value' | 'name' | 'disabled' | 'children'> & {
  value: string
  options: { value: string; label: string; group?: string; disabled?: boolean }[]
  onChange: (value: string) => void
  name?: string
  disabled?: boolean
}) {
  const item = (option: typeof options[number]) => <SelectItem key={option.value} value={option.value} disabled={option.disabled}>{option.label}</SelectItem>
  return <Select name={name} value={value} items={options} disabled={disabled}
    onValueChange={(next) => { if (next !== null) onChange(next) }}>
    <SelectTrigger {...trigger}><SelectValue /></SelectTrigger>
    <SelectContent align="start" alignItemWithTrigger={false}>
      {options.map((option,i) => {
        if (!option.group) return item(option)
        if (options[i-1]?.group === option.group) return null
        return <SelectGroup key={option.group}><SelectLabel>{option.group}</SelectLabel>{options.filter(o=>o.group===option.group).map(item)}</SelectGroup>
      })}
    </SelectContent>
  </Select>
}
