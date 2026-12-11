// What a cluster runs, app by app: each Fleet bundle that reaches it (one
// per fleet.yaml of a git Deployment, or a Helm or manifests Deployment's
// one), with what it applied there, and the addresses it can be opened at.
import { request } from "./api";
import {
  bdMessage,
  bdState,
  fleetId,
  forCluster,
  type Delivery,
  type Deployment,
} from "./delivery";
import { clusterBase } from "./explorer";
import { allSchemas, discover, urlFor, type Obj, type Schema } from "./kube";
import { bundleMessage, bundleState, shortBundleName } from "./repos";

export type Res = {
  apiVersion: string;
  kind: string;
  namespace?: string;
  name: string;
  state: string;
  message: string;
  clusters: string[];
};

export type App = {
  key: string;
  name: string;
  d: Deployment;
  why: string[];
  bundle: Obj;
  // This cluster's BundleDeployment of the bundle, when it has one.
  bds: Obj[];
  state: string;
  message: string;
  resources: Res[];
  namespaces: string[];
};

export type AppGroup = {
  d: Deployment;
  why: string[];
  state?: { state: string; message: string };
  apps: App[];
};

// The Fleet cluster ("namespace/name") a BundleDeployment is for.
export function clusterOf(bd: Obj): string {
  const l = bd.metadata.labels || {};
  return l["fleet.cattle.io/cluster"]
    ? `${l["fleet.cattle.io/cluster-namespace"] || bd.metadata.namespace}/${l["fleet.cattle.io/cluster"]}`
    : bd.metadata.namespace || "";
}

// What Fleet applied, with what isn't ready or was changed.
export function resourcesOf(bds: Obj[]): Res[] {
  const out = new Map<string, Res>();
  const key = (r: any) =>
    `${r.apiVersion}/${r.kind}/${r.namespace || ""}/${r.name}`;
  for (const bd of bds) {
    const cluster = clusterOf(bd);
    for (const r of bd.status?.resources || []) {
      const k = key(r);
      const e: Res = out.get(k) || {
        apiVersion: r.apiVersion,
        kind: r.kind,
        namespace: r.namespace,
        name: r.name,
        state: "Ready",
        message: "",
        clusters: [],
      };
      e.clusters.push(cluster);
      out.set(k, e);
    }
    for (const r of bd.status?.nonReadyStatus || []) {
      const e = out.get(key(r));
      if (!e) continue;
      e.state = r.summary?.state || "NotReady";
      e.message = (r.summary?.message || []).join("; ");
    }
    for (const r of bd.status?.modifiedStatus || []) {
      const k = key(r);
      const e = out.get(k) || {
        apiVersion: r.apiVersion,
        kind: r.kind,
        namespace: r.namespace,
        name: r.name,
        state: "",
        message: "",
        clusters: [cluster],
      };
      e.state = r.missing ? "Missing" : r.delete ? "Extra" : "Modified";
      e.message = r.patch || "";
      out.set(k, e);
    }
  }
  // What isn't ready first: that's what the bundle is opened for.
  const rank = (r: Res) => (r.state === "Ready" ? 1 : 0);
  return [...out.values()].sort(
    (a, b) =>
      rank(a) - rank(b) ||
      a.kind.localeCompare(b.kind) ||
      (a.namespace || "").localeCompare(b.namespace || "") ||
      a.name.localeCompare(b.name),
  );
}

// The Deployments that reach a cluster, each with its apps there.
export function appsOn(dl: Delivery, cluster: Obj | "host"): AppGroup[] {
  const id = fleetId(cluster);
  return forCluster(dl, cluster).map(({ d, why, state }) => {
    const here = d.bds.filter((bd) => clusterOf(bd) === id);
    const apps = d.bundles.map((bundle): App => {
      const bds = here.filter(
        (bd) =>
          bd.metadata.labels?.["fleet.cattle.io/bundle-name"] ===
          bundle.metadata.name,
      );
      const resources = resourcesOf(bds);
      const name =
        d.kind === "GitRepo" ? shortBundleName(d.model, bundle) : d.name;
      return {
        key: `${bundle.metadata.namespace}/${bundle.metadata.name}`,
        name,
        d,
        why,
        bundle,
        bds,
        state: bds.length
          ? bdState(bds[0])
          : dl.detailed
            ? "Not yet"
            : bundleState(bundle),
        message: bds.length ? bdMessage(bds[0]) : bundleMessage(bundle),
        resources,
        namespaces: byUse(
          resources.map((r) => r.namespace).filter((n): n is string => !!n),
        ),
      };
    });
    apps.sort((a, b) => a.name.localeCompare(b.name));
    return { d, why, state, apps };
  });
}

// Each name once, the most used first.
function byUse(names: string[]): string[] {
  const n = new Map<string, number>();
  for (const x of names) n.set(x, (n.get(x) || 0) + 1);
  return [...n.keys()].sort(
    (a, b) => n.get(b)! - n.get(a)! || a.localeCompare(b),
  );
}

export const isReady = (state: string) => state === "Ready";

// Kinds that never carry an address, so aren't read for one.
const NO_ADDRESS = new Set([
  "apps",
  "batch",
  "rbac.authorization.k8s.io",
  "apiextensions.k8s.io",
  "admissionregistration.k8s.io",
  "policy",
  "storage.k8s.io",
  "coordination.k8s.io",
  "scheduling.k8s.io",
  "autoscaling",
  "certificates.k8s.io",
  "discovery.k8s.io",
  "node.k8s.io",
  "flowcontrol.apiserver.k8s.io",
  "fleet.cattle.io",
  "monitoring.coreos.com",
  "cert-manager.io",
]);

const groupOf = (apiVersion: string) =>
  apiVersion.includes("/") ? apiVersion.split("/")[0] : "";
const refKey = (
  group: string,
  kind: string,
  ns: string | undefined,
  name: string,
) => `${group}/${kind}/${ns || ""}/${name}`;

// The addresses an object says it's served at: an Ingress's hosts, an
// HTTPRoute's hostnames, or a URL in its status (an operator's, such as a
// tunnel's public resource).
export function addressesOf(o: Obj): string[] {
  const out: string[] = [];
  const host = (h: unknown) => typeof h === "string" && h && !h.includes("*");
  if (o.kind === "Ingress") {
    const tls = new Set<string>(
      (o.spec?.tls || []).flatMap((t: any) => t.hosts || []),
    );
    for (const r of o.spec?.rules || [])
      if (host(r.host))
        out.push(`${tls.has(r.host) ? "https" : "http"}://${r.host}`);
  } else if (o.kind === "HTTPRoute") {
    for (const h of o.spec?.hostnames || [])
      if (host(h)) out.push(`https://${h}`);
  } else {
    const u = o.status?.url;
    if (typeof u === "string" && /^https?:\/\/[^\s]+$/.test(u))
      out.push(u.replace(/\/$/, ""));
  }
  return out;
}

// Each app's addresses, from the objects it deployed that may have one.
// clusterId is the proxy's ("local", or "<namespace>.<name>").
export async function addressesFor(
  clusterId: string,
  apps: App[],
): Promise<Map<string, string[]>> {
  if (!apps.some((a) => a.resources.length)) return new Map();
  const base = clusterBase(clusterId);
  const schemas: Record<string, Schema> =
    clusterId === "local" ? allSchemas() : await discover(base);
  const byKind = new Map<string, { s: Schema; refs: Set<string> }>();
  for (const a of apps) {
    for (const r of a.resources) {
      const g = groupOf(r.apiVersion);
      if (
        g === "" ||
        NO_ADDRESS.has(g) ||
        (g === "networking.k8s.io" && r.kind !== "Ingress")
      )
        continue;
      const s = Object.values(schemas).find(
        (x) => x.group === g && x.kind === r.kind,
      );
      if (!s) continue;
      const e = byKind.get(s.id) || { s, refs: new Set<string>() };
      e.refs.add(refKey(g, r.kind, r.namespace, r.name));
      byKind.set(s.id, e);
    }
  }
  const found = new Map<string, string[]>();
  await Promise.all(
    [...byKind.values()].map(async ({ s, refs }) => {
      let items: Obj[];
      try {
        items =
          (await request("GET", urlFor(s, undefined, undefined, base)))
            ?.items || [];
      } catch {
        // Can't list them everywhere: read the few deployed, one by one.
        const one = [...refs].slice(0, 20).map((k) => {
          const [, , ns, name] = k.split("/");
          return request("GET", urlFor(s, ns || undefined, name, base)).catch(
            () => null,
          );
        });
        items = (await Promise.all(one)).filter(Boolean);
      }
      for (const o of items) {
        const k = refKey(
          s.group,
          s.kind,
          o.metadata?.namespace,
          o.metadata?.name,
        );
        if (!refs.has(k)) continue;
        const urls = addressesOf({ ...o, kind: s.kind });
        if (urls.length) found.set(k, urls);
      }
    }),
  );
  const out = new Map<string, string[]>();
  for (const a of apps) {
    const urls = a.resources.flatMap(
      (r) =>
        found.get(refKey(groupOf(r.apiVersion), r.kind, r.namespace, r.name)) ||
        [],
    );
    if (urls.length) out.set(a.key, [...new Set(urls)].sort());
  }
  return out;
}
