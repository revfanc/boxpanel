import { useQuery } from '@tanstack/react-query'
import { Button } from '@/components/ui/button'
import { Notice, Panel } from '@/components/ResourceUI'
import { ErrorNotice, Loading } from '@/components/Feedback'
import { checkQuery } from '@/lib/resources'
import { zhCN as t } from '@/i18n/zh-CN'

const icons = { ok: '✅', warn: '⚠️', error: '❌' } as const

// HostCheckPanel is read-only on purpose: the panel never shells out to change
// host settings, so an exposed panel cannot silently rewrite sshd or sysctl.
export function HostCheckPanel() {
  const check = useQuery(checkQuery)
  const hardening = check.data?.hardening
  const body = !hardening?.supported ? <Notice>{t.host.unsupported}</Notice> : <>
    <dl className="grid gap-3 text-sm sm:grid-cols-2 lg:grid-cols-4">
      {[[t.host.port, String(hardening.ssh.port)],
        [t.host.password, hardening.ssh.password_auth ? t.host.allowed : t.host.closed],
        [t.host.rootLogin, hardening.ssh.root_login],
        [t.host.keys, hardening.ssh.key_users_known === false ? t.host.unknown : String(hardening.ssh.key_users)]].map(([label, value]) => <div key={label} className="min-w-0">
          <dt className="text-muted-foreground">{label}</dt>
          <dd className="mt-1 break-words font-medium">{value}</dd>
        </div>)}
    </dl>
    <ul className="space-y-3">{hardening.items.map((item) => <li key={item.id} className="space-y-2 rounded-lg border p-4">
      <p className="font-medium">{icons[item.level]} {t.host.levels[item.level]} · {item.title}</p>
      <p className="text-sm leading-6 text-muted-foreground">{item.hint}</p>
    </li>)}</ul>
    <Notice>{t.host.readonly}</Notice>
    <Button variant="outline" disabled={check.isFetching} onClick={() => { void check.refetch() }}>{t.common.refresh}</Button>
  </>
  return <Panel title={t.host.title} hint={t.host.hint}>
    {check.isPending ? <Loading /> : check.isError ? <ErrorNotice error={check.error} retry={() => { void check.refetch() }} /> : body}
  </Panel>
}
