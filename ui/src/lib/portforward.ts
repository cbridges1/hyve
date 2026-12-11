// The commands that forward a Service's ports to your machine, through
// hyve's proxy as you: `hyve cluster auth` points kubectl at the cluster,
// then `kubectl port-forward`. clusterId is the proxy's: "local", or
// "<environment>.<name>" for a child.
import type { Obj } from './kube'

export function authCommand(clusterId: string): string {
  if (clusterId === 'local') return 'hyve cluster auth local'
  const dot = clusterId.indexOf('.')
  return `hyve cluster auth ${clusterId.slice(dot + 1)} -e ${clusterId.slice(0, dot)}`
}

export function loginCommand(): string {
  return `hyve login ${window.location.origin}`
}

// A local port that needs no root: the Service's own from 1024 up, else
// one in the 8000s (80 is 8080, 443 is 8443).
export function localPort(port: number): number {
  if (port >= 1024) return port
  if (port === 80) return 8080
  if (port === 443) return 8443
  return 8000 + port
}

export type Forward = { port: number; name?: string; local: number; command: string; url: string }

// One per TCP port of a Service that has a selector (an ExternalName, or
// one without pods behind it, can't be forwarded).
export function forwardsOf(svc: Obj): Forward[] {
  const s = svc.spec || {}
  if (s.type === 'ExternalName' || !s.selector) return []
  return ((s.ports || []) as any[])
    .filter((p) => !p.protocol || p.protocol === 'TCP')
    .map((p) => {
      const local = localPort(p.port)
      const https = p.port === 443 || p.port === 8443 || /https|tls/i.test(p.name || '') || p.appProtocol === 'https'
      return {
        port: p.port,
        name: p.name,
        local,
        command: `kubectl -n ${svc.metadata.namespace} port-forward svc/${svc.metadata.name} ${local}:${p.port}`,
        url: `${https ? 'https' : 'http'}://localhost:${local}`,
      }
    })
}
