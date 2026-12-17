// The settings that change without reinstalling (GET/PUT /v1/settings/host):
// how long sign-ins last, the host's audit log, kubectl shell and trusted
// proxies, and the agents' address and image with the controller's
// switches. The install's values (the chart's) are defaults: one changed
// here wins until it's reset, and re-running the install changes the rest.
import { useEffect, useState, type ReactNode } from 'react'
import { errorMessage, hostSettings, type HostSetting, type HostSettingKey } from '../lib/api'
import { Checkbox, TextField } from './form'
import { Card, ErrorBanner } from './ui'

// Under a setting: the install's value, and a way back to it when it was
// changed here.
export function InstallValue({ overridden, install, disabled, onReset }: { overridden: boolean; install: ReactNode; disabled?: boolean; onReset: () => void }) {
  if (!overridden) return <p className="hint mt-1 mb-0">The install's setting.</p>
  return (
    <p className="hint mt-1 mb-0">
      Changed here; the install's is {install}.{' '}
      <button type="button" className="underline-offset-2 hover:underline" disabled={disabled} onClick={onReset}>
        Use the install's
      </button>
    </p>
  )
}

type Field = { key: HostSettingKey; label: string; hint?: ReactNode; placeholder?: string }

const groups: { title: string; intro: ReactNode; fields: Field[] }[] = [
  {
    title: 'Sessions',
    intro: 'How long a sign-in lasts, in the browser and the CLI. Durations such as 16h, or 96h for 4 days.',
    fields: [
      { key: 'sessionTTL', label: 'Ends after, unused', hint: 'Each use extends it, up to the longest below.' },
      { key: 'sessionMaxAge', label: 'Ends after, at most', hint: 'However much it is used; the browser keeps its cookie this long.' },
    ],
  },
  {
    title: 'Host',
    intro: 'How the host serves people and clusters.',
    fields: [
      { key: 'auditLog', label: "Audit log: a JSON line on the host's output for each request to a cluster (who, which cluster, what, the answer)" },
      { key: 'shellImage', label: 'Kubectl shell image', hint: 'Has kubectl, helm and k9s. Empty turns the shell off.' },
      {
        key: 'trustedProxies',
        label: 'Trusted proxies',
        placeholder: '10.42.0.0/16, 192.0.2.10',
        hint: "Addresses or CIDRs, comma-separated, of proxies in front of the host whose X-Forwarded-For is believed, so sign-in limits see each person's address.",
      },
    ],
  },
  {
    title: 'Agents and controller',
    intro: 'Saving any of these restarts the controller to apply them, in a few seconds.',
    fields: [
      {
        key: 'publicURL',
        label: "Host's public URL",
        placeholder: 'https://hyve.example.com',
        hint: "Where child clusters' agents connect, and where single sign-on and email links go. It has to answer as this hyve host.",
      },
      { key: 'agentImage', label: 'Agent image', hint: 'The cattle-cluster-agent each child cluster runs.' },
      { key: 'fleetCopyDownstream', label: "Copy Deployments' Secrets to their clusters (Fleet's downstream resources)" },
      { key: 'lazyProviders', label: 'Add Cluster API providers when a ClusterClass or bundle first needs them' },
    ],
  },
]

function Group({ title, intro, fields, all, onSaved }: (typeof groups)[number] & { all: HostSetting[]; onSaved: (s: HostSetting[]) => void }) {
  const byKey = Object.fromEntries(all.map((s) => [s.key, s])) as Record<HostSettingKey, HostSetting>
  const [form, setForm] = useState<Partial<Record<HostSettingKey, string>>>({})
  const [saving, setSaving] = useState(false)
  const [result, setResult] = useState<{ ok: boolean; message: string } | null>(null)
  const shown = fields.filter((f) => byKey[f.key])
  const value = (k: HostSettingKey) => form[k] ?? byKey[k].value
  const changed = shown.filter((f) => value(f.key) !== byKey[f.key].value)

  async function save(set: Partial<Record<HostSettingKey, string>>, reset: HostSettingKey[] = []) {
    setSaving(true)
    setResult(null)
    try {
      const s = await hostSettings.update(set, reset)
      setForm({})
      onSaved(s.settings)
      setResult({ ok: true, message: 'Saved.' })
    } catch (e) {
      setResult({ ok: false, message: errorMessage(e) })
    } finally {
      setSaving(false)
    }
  }

  if (!shown.length) return null
  return (
    <Card title={title}>
      <p className="text-muted mt-0 mb-4 text-sm">{intro}</p>
      <div className="space-y-4">
        {shown.map((f) => {
          const s = byKey[f.key]
          const install = s.kind === 'bool' ? s.install === 'true' ? 'on' : 'off' : s.install ? <code>{s.install}</code> : 'empty'
          return (
            <div key={f.key}>
              {s.kind === 'bool' ? (
                <Checkbox
                  checked={value(f.key) === 'true'}
                  disabled={saving}
                  onChange={(v) => {
                    setForm({ ...form, [f.key]: String(v) })
                    setResult(null)
                  }}
                  label={f.label}
                />
              ) : (
                <TextField
                  label={f.label}
                  value={value(f.key)}
                  placeholder={f.placeholder}
                  disabled={saving}
                  onChange={(v) => {
                    setForm({ ...form, [f.key]: v })
                    setResult(null)
                  }}
                />
              )}
              {f.hint && <p className="hint mt-1 mb-0">{f.hint}</p>}
              <InstallValue overridden={s.source === 'override'} install={install} disabled={saving} onReset={() => save({}, [f.key])} />
            </div>
          )
        })}
      </div>
      <div className="mt-4 flex flex-wrap items-center gap-3">
        <button
          type="button"
          className="btn btn-primary"
          disabled={saving || !changed.length}
          onClick={() => save(Object.fromEntries(changed.map((f) => [f.key, value(f.key)])))}
        >
          {saving ? 'Saving…' : 'Save'}
        </button>
        {changed.length > 0 && !saving && (
          <button type="button" className="btn btn-tertiary" onClick={() => setForm({})}>
            Undo changes
          </button>
        )}
        {result && (
          <span className={`text-sm break-words ${result.ok ? 'text-green-700 dark:text-green-400' : 'text-red-600 dark:text-red-400'}`}>{result.message}</span>
        )}
      </div>
    </Card>
  )
}

export function HostSettingsCards() {
  const [all, setAll] = useState<HostSetting[] | null>(null)
  const [error, setError] = useState<unknown>(null)
  useEffect(() => {
    hostSettings.get().then((s) => setAll(s.settings), setError)
  }, [])
  if (error) return <ErrorBanner error={error} />
  if (!all) return null
  return (
    <>
      {groups.map((g) => (
        <Group key={g.title} {...g} all={all} onSaved={setAll} />
      ))}
    </>
  )
}
