// Port-forwarding a Service from your terminal, through hyve as you: the
// commands to copy (lib/portforward.ts), and where to open it after.
import { useState } from 'react'
import { request } from '../lib/api'
import { clusterBase } from '../lib/explorer'
import { useLoad } from '../lib/hooks'
import type { Obj } from '../lib/kube'
import { authCommand, forwardsOf, loginCommand } from '../lib/portforward'
import { Icon } from './Icon'
import { Modal } from './Modal'
import { ErrorBanner, Loading } from './ui'

function Command({ text }: { text: string }) {
  const [copied, setCopied] = useState(false)
  return (
    <div className="flex items-start gap-2">
      <code className="block min-w-0 flex-1 rounded-md bg-neutral-100 px-2.5 py-1.5 font-mono text-xs break-all dark:bg-neutral-900">{text}</code>
      <button
        type="button"
        className="btn btn-sm btn-tertiary shrink-0"
        onClick={() =>
          navigator.clipboard.writeText(text).then(
            () => {
              setCopied(true)
              setTimeout(() => setCopied(false), 1500)
            },
            () => {},
          )
        }
      >
        {copied ? 'Copied' : 'Copy'}
      </button>
    </div>
  )
}

// The commands for some Services on one cluster.
export function PortForwardSteps({ clusterId, services }: { clusterId: string; services: Obj[] }) {
  const all = services.flatMap((s) => forwardsOf(s).map((f) => ({ s, f })))
  return (
    <div className="space-y-4 text-sm">
      <div className="space-y-1.5">
        <p>
          1. Point <code>kubectl</code> at this cluster, through hyve as you (once; sign in with <code>{loginCommand()}</code> first if you haven't):
        </p>
        <Command text={authCommand(clusterId)} />
      </div>
      <div className="space-y-1.5">
        <p>2. Forward the port, and leave it running:</p>
        {!all.length && <p className="text-muted">There's no TCP port to forward: the Service has no ports, no selector, or is an ExternalName.</p>}
        {all.map(({ s, f }) => (
          <div key={`${s.metadata.namespace}/${s.metadata.name}:${f.port}`} className="space-y-1">
            {(services.length > 1 || all.length > 1) && (
              <div className="text-muted text-xs">
                {s.metadata.name}, port {f.port}
                {f.name ? ` (${f.name})` : ''}
              </div>
            )}
            <Command text={f.command} />
            <div className="text-muted text-xs">
              Then open{' '}
              <a href={f.url} target="_blank" rel="noreferrer">
                {f.url}
              </a>
              . Your local port is {f.local}; change the first number if it's taken.
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}

// A dialog with the commands for some of a cluster's Services, read when
// it opens.
export function PortForwardDialog({
  clusterId,
  refs,
  title,
  onClose,
}: {
  clusterId: string
  refs: { namespace: string; name: string }[]
  title: string
  onClose: () => void
}) {
  const base = clusterBase(clusterId)
  const { data, error, loading } = useLoad(
    () =>
      Promise.all(
        refs.map((r) =>
          request<Obj>('GET', `${base}/api/v1/namespaces/${encodeURIComponent(r.namespace)}/services/${encodeURIComponent(r.name)}`).catch(() => null),
        ),
      ).then((l) => l.filter((s): s is Obj => !!s)),
    [clusterId, JSON.stringify(refs)],
    { live: false },
  )
  return (
    <Modal title={title} onClose={onClose} wide>
      <ErrorBanner error={error} />
      {loading ? <Loading /> : <PortForwardSteps clusterId={clusterId} services={data || []} />}
    </Modal>
  )
}

// A button that shows a Service's commands in a dialog.
export function PortForwardButton({ clusterId, service }: { clusterId: string; service: Obj }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      <button type="button" className="btn btn-secondary btn-sm inline-flex items-center gap-1.5" onClick={() => setOpen(true)}>
        <Icon name="terminal" size={14} />
        Port-forward
      </button>
      {open && (
        <Modal title={`Port-forward ${service.metadata.name}`} onClose={() => setOpen(false)} wide>
          <PortForwardSteps clusterId={clusterId} services={[service]} />
        </Modal>
      )}
    </>
  )
}
