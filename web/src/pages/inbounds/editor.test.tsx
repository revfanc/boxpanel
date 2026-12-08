import { act, screen, waitFor } from '@testing-library/react'
import { expect, it } from 'vitest'
import { EditInboundPage, NewInboundPage } from './editor'
import { deferred, failure, inbound, mockAPI, mountPage } from '@/test/resources'
import { zhCN as t } from '@/i18n/zh-CN'

it('falls back from unavailable Reality suggestions to manual entry, with optional failed probing', async () => {
  const suggestion = deferred<Response>()
  let fail = true
  const fetch = mockAPI({ 'POST /inbounds/suggest': () => suggestion.promise, '/reality/recommend?unused=1': () => Response.json({ targets: [] }), 'POST /reality/check': () => Response.json({ server: 'manual.example.com', ok: false, tls13: false, h2: false, latency_ms: 0 }), 'POST /inbounds': () => fail ? failure(409) : Response.json(inbound, { status: 201 }) })
  const { user, router } = mountPage(<NewInboundPage />, '/inbounds/new')
  expect(screen.queryByLabelText(t.inbounds.target)).not.toBeInTheDocument()
  await user.click(screen.getByRole('radio', { name: /VLESS/ }))
  expect(screen.getByText(t.inbounds.suggesting)).toBeVisible()
  await act(async () => suggestion.resolve(failure(409, 'reality_target_unavailable')))
  await user.type(await screen.findByLabelText(t.inbounds.target), 'manual.example.com')
  expect(screen.getByText(t.inbounds.manualHint)).toBeVisible()
  await user.click(screen.getByRole('button', { name: t.inbounds.recommend }))
  expect(await screen.findByText(t.inbounds.noTargets)).toBeVisible()
  await user.click(screen.getByRole('button', { name: t.inbounds.check }))
  await screen.findByText(t.inbounds.checkFailed)
  await user.click(screen.getByRole('button', { name: t.common.create }))
  await waitFor(() => expect(fetch.mock.calls.filter(([, init]) => init?.method === 'POST' && String(init.body).includes('manual.example.com')).length).toBeGreaterThan(1))
  expect(screen.getByLabelText(t.inbounds.target)).toHaveValue('manual.example.com')
  fail = false
  await user.click(screen.getByRole('button', { name: t.common.create }))
  await waitFor(() => expect(router.state.location.pathname).toBe('/inbounds'))
  const request = fetch.mock.calls.filter(([url]) => url.endsWith('/inbounds')).at(-1)?.[1]
  expect(JSON.parse(String(request?.body))).toMatchObject({ protocol: 'vless_reality', options: { server_name: 'manual.example.com', handshake_server: 'manual.example.com' } })
  expect(String(request?.body)).not.toContain('private_key')
  expect(String(request?.body)).not.toContain('public_key')
})
it('prefills Hysteria2, validates advanced options and displays pending creation', async () => {
  const response = deferred<Response>()
  const fetch = mockAPI({ 'POST /inbounds/suggest': () => Response.json({ protocol: 'hysteria2', port: 8443, options: { sni: 'www.bing.com', cert_mode: 'self_signed', up_mbps: 0, down_mbps: 0, port_hopping: { enabled: false, start: 20000, end: 30000 } } }), 'POST /inbounds': () => response.promise })
  const { user } = mountPage(<NewInboundPage />)
  await user.click(screen.getByText(t.inbounds.hysteriaHint))
  expect(screen.getByRole('radio', { name: /Hysteria2/ })).toBeChecked()
  expect(await screen.findByLabelText(t.inbounds.port)).toHaveValue(8443)
  await user.click(screen.getByText(t.common.advanced))
  await user.clear(screen.getByLabelText(t.inbounds.end))
  await user.type(screen.getByLabelText(t.inbounds.end), '10000')
  await user.click(screen.getByRole('button', { name: t.common.create }))
  expect(await screen.findByText(t.inbounds.rangeInvalid)).toBeVisible()
  await user.clear(screen.getByLabelText(t.inbounds.end))
  await user.type(screen.getByLabelText(t.inbounds.end), '30000')
  await user.click(screen.getByRole('button', { name: t.common.create }))
  expect(screen.getByRole('button', { name: t.common.saving })).toBeDisabled()
  const body = JSON.parse(String(fetch.mock.calls.at(-1)?.[1]?.body))
  expect(body.options).not.toHaveProperty('obfs_password')
  await act(async () => response.resolve(failure(422)))
  expect(await screen.findByText('Try again')).toBeVisible()
})
it('loads and edits existing nodes, with retry for a missing node and no credential writeback', async () => {
  let missing = true
  const fetch = mockAPI({ 'GET /inbounds/1': () => missing ? failure(404, 'not_found') : Response.json(inbound), 'PUT /inbounds/1': () => Response.json(inbound) })
  const { user, router } = mountPage(<EditInboundPage />, '/inbounds/1', '/inbounds/:id')
  expect(screen.getByText(t.common.loading)).toBeVisible()
  await screen.findByText('Try again')
  missing = false
  await user.click(screen.getByRole('button', { name: t.common.retry }))
  expect(await screen.findByLabelText(t.inbounds.target)).toHaveValue('example.com')
  await user.clear(screen.getByLabelText(t.inbounds.name))
  await user.type(screen.getByLabelText(t.inbounds.name), 'new remark')
  expect(screen.queryByText(t.common.applyHint)).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: t.common.save }))
  await waitFor(() => expect(router.state.location.pathname).toBe('/inbounds'))
  const body = JSON.parse(String(fetch.mock.calls.find(([, init]) => init?.method === 'PUT')?.[1]?.body))
  expect(body.remark).toBe('new remark')
  expect(body.options).not.toHaveProperty('public_key')
  expect(body.options).not.toHaveProperty('private_key')
})

it('reminds of interruption only when an edit affects the core or firewall', async () => {
  mockAPI()
  const { user } = mountPage(<EditInboundPage />, '/inbounds/1', '/inbounds/:id')
  await screen.findByLabelText(t.inbounds.port)
  expect(screen.queryByText(t.common.applyHint)).not.toBeInTheDocument()
  await user.clear(screen.getByLabelText(t.inbounds.port))
  await user.type(screen.getByLabelText(t.inbounds.port), '9443')
  expect(screen.getByText(t.common.applyHint)).toBeVisible()
})

it('selects a reachable or offline server for creation and bypasses local Reality checks', async () => {
  const local = { id: 1, name: 'Local', is_local: true, status: 'local' }
  const edge = { id: 2, name: 'Edge', is_local: false, status: 'offline' }
  const pending = { id: 3, name: 'Pending', is_local: false, status: 'pending' }
  const fetch = mockAPI({
    '/servers': () => Response.json([local, edge, pending]),
    'POST /inbounds/suggest': () => Response.json({
      protocol: 'vless_reality', port: 2053,
      options: { server_name: '', handshake_server: '', handshake_port: 443, fingerprint: 'chrome', short_ids: [] },
    }),
    'POST /inbounds': () => Response.json({ ...inbound, server_id: 2, key_status: 'pending' }, { status: 201 }),
  })
  const { user, router } = mountPage(<NewInboundPage />, '/inbounds/new')
  const select = await screen.findByRole('combobox', { name: t.inbounds.server })
  await user.click(select)
  expect(screen.queryByRole('option', { name: /Pending/ })).not.toBeInTheDocument()
  await user.click(await screen.findByRole('option', { name: /Edge/ }))
  await user.click(screen.getByRole('radio', { name: /VLESS/ }))
  await user.type(await screen.findByLabelText(t.inbounds.target), 'www.example.com')
  expect(screen.getByText(t.inbounds.remoteCheck)).toBeVisible()
  expect(screen.queryByRole('button', { name: t.inbounds.check })).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: t.inbounds.recommend })).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: t.common.create }))
  await waitFor(() => expect(router.state.location.pathname).toBe('/inbounds'))
  expect(router.state.location.search).toBe('')
  for (const route of ['/inbounds/suggest', '/inbounds']) {
    const request = fetch.mock.calls.find(([url, init]) => url.endsWith(route) && init?.method === 'POST')
    expect(JSON.parse(String(request?.[1]?.body))).toMatchObject({ server_id: 2 })
  }
})

it('uses the server from the join wizard URL for a newly suggested node', async () => {
  const fetch = mockAPI({
    '/servers': () => Response.json([{ id: 1, name: 'Local', is_local: true, status: 'local' }, { id: 2, name: 'Edge', is_local: false, status: 'online' }]),
    'POST /inbounds/suggest': () => Response.json({ protocol: 'vless_reality', port: 443, options: { server_name: '', handshake_server: '', handshake_port: 443, fingerprint: 'chrome', short_ids: [] } }),
  })
  const { user } = mountPage(<NewInboundPage />, '/inbounds/new?server=2', '/inbounds/new')
  expect(await screen.findByRole('combobox', { name: t.inbounds.server })).toHaveTextContent('Edge')
  await user.click(screen.getByRole('radio', { name: /VLESS/ }))
  await screen.findByText(t.inbounds.remoteCheck)
  const request = fetch.mock.calls.find(([url]) => url.endsWith('/inbounds/suggest'))
  expect(JSON.parse(String(request?.[1]?.body))).toMatchObject({ server_id: 2 })
})

it('returns to the same global server filter after editing', async () => {
  mockAPI({ 'PUT /inbounds/1': () => Response.json(inbound) })
  const { user, router } = mountPage(<EditInboundPage />, '/inbounds/1?filter=1', '/inbounds/:id')
  expect(await screen.findByRole('link', { name: t.common.back })).toHaveAttribute('href', '/inbounds?filter=1')
  await user.click(await screen.findByRole('button', { name: t.common.save }))
  await waitFor(() => expect(router.state.location).toMatchObject({ pathname: '/inbounds', search: '?filter=1' }))
})

it('moves an inbound without sending its old Short IDs', async () => {
  const fetch = mockAPI({
    '/servers': () => Response.json([
      { id: 1, name: 'Local', is_local: true, status: 'local' },
      { id: 2, name: 'Edge', is_local: false, status: 'online' },
    ]),
    'PUT /inbounds/1': () => Response.json({ ...inbound, server_id: 2, key_status: 'pending' }),
  })
  const { user } = mountPage(<EditInboundPage />, '/inbounds/1', '/inbounds/:id')
  await user.click(await screen.findByRole('combobox', { name: t.inbounds.server }))
  await user.click(await screen.findByRole('option', { name: /Edge/ }))
  expect(screen.getByText(t.inbounds.moveHint)).toBeVisible()
  await user.click(screen.getByRole('button', { name: t.common.save }))
  await waitFor(() => {
    const request = fetch.mock.calls.find(([, init]) => init?.method === 'PUT')
    const body = JSON.parse(String(request?.[1]?.body))
    expect(body.server_id).toBe(2)
    expect(body.options).not.toHaveProperty('short_ids')
  })
})

it('stores the proxy target and the matched traffic scope', async () => {
  const ex=t.exitServers
  const fetch=mockAPI({
    '/exit-targets?server_id=1':()=>Response.json({direct:'direct',servers:[],proxies:[{target:'p:31',name:'media'}]}),
    'PUT /inbounds/1':()=>Response.json(inbound),
  })
  const {user}=mountPage(<EditInboundPage/>, '/inbounds/1','/inbounds/:id')
  await user.click(await screen.findByRole('combobox',{name:ex.target}))
  await user.click(await screen.findByRole('option',{name:'media'}))
  await user.click(screen.getByRole('combobox',{name:ex.mode}))
  await user.click(await screen.findByRole('option',{name:ex.onlyMatching}))
  await user.type(screen.getByRole('textbox',{name:ex.domains}),'api.example.org')
  await user.click(screen.getByRole('combobox', { name: ex.failure }))
  await user.click(await screen.findByRole('option', { name: ex.failures.direct }))
  expect(screen.getByText(ex.fallbackHint)).toBeVisible()
  await user.click(screen.getByRole('button', { name: t.common.save }))
  await waitFor(()=>expect(JSON.parse(String(fetch.mock.calls.find(([,init])=>init?.method==='PUT')?.[1]?.body)).route_policy)
    .toEqual({default:'direct',failure:'direct',rules:[{target:'p:31',match:{presets:['ai','streaming'],domains:['api.example.org'],domain_suffixes:[]}}]}))
})

it('recommends and verifies an SNI from the selected online VPS', async () => {
  const target = { server: 'rack.example', locality: 'facility', tls13: true, h2: true, ok: true, latency_ms: 7 }
  const fetch = mockAPI({
    '/servers': () => Response.json([{ id: 2, name: 'Edge', is_local: false, status: 'online', protocol: 10 }]),
    'POST /inbounds/suggest': () => Response.json({ protocol: 'vless_reality', port: 443, options: { server_name: '', short_ids: [] } }),
    '/reality/recommend?server_id=2&facility=rack.example&unused=1': () => Response.json({ targets: [target] }),
    'POST /reality/check': () => Response.json(target),
  })
  const { user } = mountPage(<NewInboundPage />, '/inbounds/new?target=2', '/inbounds/new')
  await user.click(await screen.findByRole('radio', { name: /VLESS/ }))
  await user.type(await screen.findByLabelText(t.inbounds.facilityNames), 'rack.example')
  await user.click(screen.getByRole('button', { name: t.inbounds.recommend }))
  await user.click(await screen.findByRole('button', { name: /rack.example.*7 ms/ }))
  expect(screen.getByLabelText(t.inbounds.target)).toHaveValue('rack.example')
  await user.click(screen.getByRole('button', { name: t.inbounds.check }))
  expect(await screen.findByText(`${t.inbounds.checkOK} · 7 ms`)).toBeVisible()
  const call = fetch.mock.calls.find(([url]) => url.endsWith('/reality/check'))
  expect(JSON.parse(String(call?.[1]?.body))).toEqual({ server_id: 2, server: 'rack.example', port: 443 })
})

it('creates a remote Reality inbound from one prefilled recommendation', async () => {
  const name = 'near.example'
  const target = { server: name, locality: 'prefix', latency_ms: 8, tls13: true, h2: true, ok: true }
  const fetch = mockAPI({
    '/servers': () => Response.json([{ id: 2, name: 'Edge', is_local: false, status: 'online', protocol: 12 }]),
    'POST /inbounds/suggest': () => Response.json({ protocol: 'vless_reality', port: 443, options: { server_name: name, handshake_server: name, handshake_port: 443, fingerprint: 'chrome' }, targets: [target] }),
    'POST /inbounds': () => Response.json(inbound, { status: 201 }),
  })
  const { user } = mountPage(<NewInboundPage />, '/inbounds/new?target=2', '/inbounds/new')
  await user.click(await screen.findByRole('radio', { name: /VLESS/ }))
  expect(await screen.findByLabelText(t.inbounds.target)).toHaveValue(name)
  expect(screen.getByLabelText(t.inbounds.port)).toHaveValue(443)
  expect(screen.getByRole('button', { name: /near.example.*8 ms/ })).toBeVisible()
  await user.click(screen.getByRole('button', { name: t.common.create }))
  await waitFor(() => {
    const save = fetch.mock.calls.find(([url, init]) => url.endsWith('/inbounds') && init?.method === 'POST')
    expect(JSON.parse(String(save?.[1]?.body))).toMatchObject({ server_id: 2, port: 443, options: { server_name: name, handshake_server: name } })
  })
  expect(fetch.mock.calls.filter(([url]) => url.includes('/inbounds/suggest') || url.includes('/reality/recommend'))).toHaveLength(1)
})
