import { screen, waitFor, within } from '@testing-library/react'
import { expect, it } from 'vitest'
import { ProxiesPage } from './index'
import { mockAPI, mountPage } from '@/test/resources'
import { networkLabel, zhCN as t } from '@/i18n/zh-CN'

const ex = t.exitServers

it('tests unsaved proxy parameters on the panel and saves the same draft', async () => {
  const requests: Record<string, unknown>[] = []
  mockAPI({
    'POST /proxies/test': init => {
      requests.push(JSON.parse(String(init.body)))
      return Response.json({ip:'8.8.4.4',tcp:'available',udp:'unsupported'})
    },
    'POST /proxies': init => {
      requests.push(JSON.parse(String(init.body)))
      return Response.json({id:10}, {status:201})
    },
  })
  const {user} = mountPage(<ProxiesPage/>, '/proxies')
  await user.click(await screen.findByRole('button', {name:ex.add}))
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(screen.getAllByRole('combobox')).toHaveLength(1)
  await user.type(screen.getByLabelText(ex.name), 'Office')
  await user.click(screen.getByRole('combobox', {name:ex.kind}))
  await user.click(await screen.findByRole('option', {name:'HTTPS'}))
  await user.type(screen.getByLabelText(ex.proxyHost), 'proxy.example.org')
  await user.click(screen.getByRole('button', {name:ex.proxyTest}))
  expect(await screen.findByText(ex.proxyIP('8.8.4.4'))).toBeVisible()
  await user.click(screen.getByRole('button', {name:t.common.save}))
  await waitFor(() => expect(requests).toHaveLength(2))
  expect(requests[0]).toEqual(requests[1])
  expect(requests[1]).toEqual({name:'Office', proxy:{type:'https',host:'proxy.example.org',port:1080,username:'',password:''}})
  await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
})

it('shows counts per inbound and unhealthy entry, and tests a saved proxy with its stored password', async () => {
  const proxy = {type:'https',host:'proxy.example.org',port:443,username:'alice',has_password:true}
  const requests: unknown[] = []
  mockAPI({
    '/proxies': () => Response.json([{id:2, name:'Office', proxy, inbound_count:3, unhealthy:1, pending:1, paths:[{entry_id:1,entry:'Edge',tcp:'unknown',udp:'unsupported'}]}]),
    'POST /proxies/test': init => {
      requests.push(JSON.parse(String(init.body)))
      return Response.json({ip:'8.8.4.4',tcp:'available',udp:'unsupported'})
    },
  })
  const {user} = mountPage(<ProxiesPage/>, '/proxies')
  const table = within(await screen.findByRole('table', {name:ex.title}))
  expect(table.getAllByRole('columnheader')).toHaveLength(7)
  expect(table.getByRole('rowheader', {name:'Office'})).toBeVisible()
  for (const name of ['HTTPS','proxy.example.org:443',ex.withAuth,'3']) {
    expect(table.getByRole('cell',{name})).toBeVisible()
  }
  expect(table.getByText(ex.proxyHealth(3, 1, 1))).toBeVisible()
  expect(table.getByText(`Edge · ${networkLabel({ tcp: 'unknown', udp: 'unsupported' })}`)).toBeVisible()
  await user.click(table.getByRole('button',{name:ex.proxyTest}))
  expect(await table.findByText(ex.proxyIP('8.8.4.4'))).toBeVisible()
  expect(requests).toEqual([{id:2,proxy:{type:'https',host:'proxy.example.org',port:443,username:'alice',use_saved_password:true}}])
  await user.click(table.getByRole('button',{name:t.common.edit}))
  const editor = within(screen.getByRole('dialog'))
  expect(editor.getByLabelText(ex.proxyPassword)).toHaveValue('')
  expect(editor.getAllByRole('combobox')).toHaveLength(1)
})
