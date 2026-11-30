import { screen, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import { TrafficHistoryPanel } from './TrafficHistoryPanel'
import { mockAPI, mountPage } from '@/test/resources'
import { zhCN as t } from '@/i18n/zh-CN'

it('switches time ranges and distinguishes a missing sample from a measured zero', async () => {
  const h = t.trafficHistory
  const route = '/servers/1/traffic/history'
  const points = [{at:86400,usage:null},{at:172800,usage:{up:0,down:0}}]
  mockAPI({
    [route + '?metric=user&range=24h']: () => Response.json({step:3600,points:[]}),
    [route + '?metric=interface&range=24h']: () => Response.json({step:3600,points:[]}),
    [route + '?metric=interface&range=7d']: () => Response.json({step:86400,points}),
  })
  const {user} = mountPage(<TrafficHistoryPanel id={1} scope="servers" />)
  await screen.findByText(h.empty)
  await user.click(screen.getByRole('combobox',{name:h.metric}))
  await user.click(await screen.findByRole('option',{name:h.metrics.interface}))
  await user.click(screen.getByRole('combobox',{name:h.range}))
  await user.click(await screen.findByRole('option',{name:h.ranges['7d']}))
  await user.click(await screen.findByText(h.details))
  const table = within(screen.getByRole('table'))
  expect(table.getByText(h.noRecord)).toBeVisible()
  expect(table.getAllByRole('row')).toHaveLength(3)
})
