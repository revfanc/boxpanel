import { screen, waitFor } from '@testing-library/react'
import { expect, it } from 'vitest'
import { OutboundsPage } from './index'
import { ServerExitTab } from '@/pages/servers/outbounds'
import { mockAPI, mountPage } from '@/test/resources'
import { zhCN as t } from '@/i18n/zh-CN'

const ex = t.exitServers

it('tests unsaved proxy parameters through a managed hop and saves the same draft', async () => {
  const requests: Record<string, unknown>[] = []
  mockAPI({
    '/outbounds': () => Response.json([{id:9,name:'Relay',kind:'managed',exit_id:2,via_id:0,failure:'block',instances:[],unhealthy:0}]),
    'POST /outbounds/test': init => {
      requests.push(JSON.parse(String(init.body)))
      return Response.json({ip:'8.8.4.4'})
    },
    'POST /outbounds': init => {
      requests.push(JSON.parse(String(init.body)))
      return Response.json({id:10}, {status:201})
    },
  })
  const {user} = mountPage(<OutboundsPage/>, '/outbounds')
  await user.click(await screen.findByRole('button', {name:ex.add}))
  await user.type(screen.getByLabelText(ex.name), 'Office')
  await user.click(screen.getByRole('combobox', {name:ex.kind}))
  await user.click(await screen.findByRole('option', {name:'HTTPS'}))
  await user.type(screen.getByLabelText(ex.proxyHost), 'proxy.example.org')
  await user.click(screen.getByRole('combobox', {name:ex.via}))
  await user.click(await screen.findByRole('option', {name:'Relay'}))
  await user.click(screen.getByRole('button', {name:ex.proxyTest}))
  expect(await screen.findByText(ex.proxyIP('8.8.4.4'))).toBeVisible()
  await user.click(screen.getByRole('button', {name:t.common.save}))
  await waitFor(() => expect(requests).toHaveLength(2))
  expect(requests[0]).toEqual({...requests[1], server_id:1})
  expect(requests[1]).toMatchObject({kind:'https', via_id:9, external_proxy:{host:'proxy.example.org'}})
})

it('shows a read-only server view during a rolling upgrade', async () => {
  mockAPI({'/servers/2/exit': () => Response.json({server_id:2,supported:false,instances:[],incoming:[],forwarded:{up:0,down:0}})})
  mountPage(<ServerExitTab serverID={2}/>)
  expect(await screen.findByText(ex.waiting)).toBeVisible()
  expect(screen.queryByRole('combobox')).toBeNull()
  expect(screen.queryByRole('button',{name:t.common.save})).toBeNull()
})
