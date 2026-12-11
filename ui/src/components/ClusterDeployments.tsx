// A cluster's Deployments tab: what runs on it, app by app (lib/apps.ts),
// under the Deployment each came from and why that reaches the cluster.
// Each app shows its namespaces, how many objects it applied and how many
// aren't ready, the addresses it can be opened at, and its state here;
// opened, each object. Find an app by name, namespace, object or address,
// or show only what needs attention. Then the Secrets its provider and
// its environment's Deployments need.
import { Fragment, useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import {
  addressesFor,
  appsOn,
  isReady,
  type App,
  type AppGroup,
} from "../lib/apps";
import {
  HOST_WORKSPACE,
  loadDelivery,
  stateTone,
  targetArg,
  type Target,
} from "../lib/delivery";
import { LOCAL_CLUSTER } from "../lib/explorer";
import { useLoad } from "../lib/hooks";
import { can, type Obj } from "../lib/kube";
import { paths } from "../lib/routes";
import { clusterSecrets } from "../lib/secrets";
import { LABELS, TYPES } from "../lib/types";
import { BundleDetail } from "./BundleDetail";
import { Icon } from "./Icon";
import { SecretsSection } from "./SecretsSection";
import { Banner, EmptyState, ErrorBanner, Loading, Pill } from "./ui";
import { Table } from "./Table";

const SOURCE_LABEL = { git: "Git", helm: "Helm", manifests: "Manifests" };

function matches(a: App, q: string, urls: string[]): boolean {
  if (!q) return true;
  const hay = [
    a.name,
    a.d.name,
    ...a.namespaces,
    ...urls,
    ...a.resources.map((r) => `${r.kind} ${r.name}`),
  ]
    .join("\n")
    .toLowerCase();
  return q
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean)
    .every((w) => hay.includes(w));
}

export function ClusterDeployments({ cluster }: { cluster: Obj | "host" }) {
  const host = cluster === "host";
  const ns = host ? HOST_WORKSPACE : cluster.metadata.namespace!;
  const name = host ? "local" : cluster.metadata.name;
  const proxyId = host ? LOCAL_CLUSTER : `${ns}.${name}`;
  const [open, setOpen] = useState<Set<string>>(new Set());
  const [params, setParams] = useSearchParams();
  const q = params.get("q") || "";
  const attention = params.get("show") === "attention";
  const set = (k: string, v: string) =>
    setParams(
      (p) => {
        const n = new URLSearchParams(p);
        if (v) n.set(k, v);
        else n.delete(k);
        return n;
      },
      { replace: true },
    );

  const { data, error, loading } = useLoad(
    async (r) => {
      const dl = await loadDelivery(r);
      return { dl, groups: appsOn(dl, cluster) };
    },
    // The labels decide which groups it's in.
    [ns, name, host ? "" : JSON.stringify(cluster.metadata.labels || {})],
  );
  const groups: AppGroup[] = data?.groups || [];
  const apps = groups.flatMap((g) => g.apps);
  // Read after the apps, so they show at once; not live (that would read
  // every kind with an address on each change).
  const appKeys = apps.map((a) => `${a.key}:${a.resources.length}`).join(",");
  const addrs = useLoad(() => addressesFor(proxyId, apps), [proxyId, appKeys], {
    live: false,
  });
  if (loading) return <Loading />;

  const urlsOf = (a: App) => addrs.data?.get(a.key) || [];
  const needsAttention = (a: App) =>
    !isReady(a.state) || a.resources.some((r) => !isReady(r.state));
  const attentionCount = apps.filter(needsAttention).length;
  const shown = groups
    .map((g) => ({
      ...g,
      apps: g.apps.filter(
        (a) => (!attention || needsAttention(a)) && matches(a, q, urlsOf(a)),
      ),
    }))
    .filter((g) => g.apps.length || (!q && !attention));
  const toggle = (id: string) =>
    setOpen((o) => {
      const n = new Set(o);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });
  const tpl = host ? "" : cluster.metadata.labels?.[LABELS.TEMPLATE];
  const here: Target = host
    ? { kind: "host" }
    : { kind: "cluster", env: ns, name };

  return (
    <div>
      <ErrorBanner error={error} />
      {data && !data.dl.detailed && (
        <Banner>
          Each app's state here needs access to Fleet's per-cluster namespaces;
          its Deployment's page has its totals.
        </Banner>
      )}
      {!groups.length ? (
        <EmptyState>Nothing is deployed here yet.</EmptyState>
      ) : (
        <>
          <div className="mb-4 flex flex-wrap items-center gap-3">
            <div className="relative w-full sm:w-72">
              <span className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-neutral-400">
                <Icon name="search" size={15} />
              </span>
              <input
                className="pl-8"
                placeholder="Find an app, object or address"
                aria-label="Find an app"
                value={q}
                onChange={(e) => set("q", e.target.value)}
              />
            </div>
            <div
              className="flex gap-1 rounded-lg bg-neutral-100 p-1 text-sm dark:bg-neutral-900"
              role="radiogroup"
              aria-label="Show"
            >
              {[
                { v: "", label: `All (${apps.length})` },
                {
                  v: "attention",
                  label: `Needs attention (${attentionCount})`,
                },
              ].map((o) => (
                <button
                  key={o.v}
                  type="button"
                  role="radio"
                  aria-checked={(o.v === "attention") === attention}
                  onClick={() => set("show", o.v)}
                  className={`rounded-md px-3 py-1 transition-colors ${
                    (o.v === "attention") === attention
                      ? "bg-white text-neutral-900 shadow-sm dark:bg-neutral-700 dark:text-neutral-100"
                      : "text-neutral-500 hover:text-neutral-700 dark:hover:text-neutral-300"
                  }`}
                >
                  {o.label}
                </button>
              ))}
            </div>
            <span className="text-muted text-sm sm:ml-auto">
              {apps.filter((a) => isReady(a.state)).length} of {apps.length}{" "}
              apps ready, from {groups.length}{" "}
              {groups.length === 1 ? "Deployment" : "Deployments"}
            </span>
          </div>
          {!shown.length && (
            <EmptyState>
              {attention && !q ? "Every app here is ready." : "No app matches."}
            </EmptyState>
          )}
          <div className="space-y-6">
            {shown.map((g) => (
              <section key={`${g.d.namespace}/${g.d.name}`}>
                <div className="mb-2 flex flex-wrap items-baseline gap-x-3 gap-y-1">
                  <h3 className="m-0">
                    <Link to={paths.deployment(g.d.namespace, g.d.name)}>
                      {g.d.name}
                    </Link>
                  </h3>
                  {g.d.paused && <Pill tone="busy" label="Paused" />}
                  <span className="text-muted min-w-0 text-sm break-all">
                    {SOURCE_LABEL[g.d.sourceKind]} {g.d.source}
                  </span>
                  <span className="text-muted text-sm">
                    · {g.why.join(", ") || "no longer targeted"}
                  </span>
                </div>
                {!g.apps.length ? (
                  <p className="text-muted text-sm">
                    No apps yet{g.state?.message ? `: ${g.state.message}` : "."}
                  </p>
                ) : (
                  <div className="overflow-x-auto">
                    <Table>
                      <thead>
                        <tr>
                          <th>App</th>
                          <th>Namespace</th>
                          <th>Objects</th>
                          <th>Open</th>
                          <th>State here</th>
                        </tr>
                      </thead>
                      <tbody>
                        {g.apps.map((a) => {
                          const notReady = a.resources.filter(
                            (r) => !isReady(r.state),
                          ).length;
                          const urls = urlsOf(a);
                          return (
                            <Fragment key={a.key}>
                              <tr
                                className="cursor-pointer"
                                onClick={() => toggle(a.key)}
                              >
                                <td className="whitespace-nowrap">
                                  <span
                                    className={`mr-1.5 inline-block align-middle transition-transform ${open.has(a.key) ? "rotate-90" : ""}`}
                                  >
                                    <Icon name="chevronRight" size={14} />
                                  </span>
                                  <span className="font-medium">{a.name}</span>
                                </td>
                                <td className="text-sm whitespace-nowrap">
                                  {a.namespaces[0] || (
                                    <span className="text-muted">-</span>
                                  )}
                                  {a.namespaces.length > 1 && (
                                    <span
                                      className="text-muted"
                                      title={a.namespaces.join(", ")}
                                    >
                                      {" "}
                                      +{a.namespaces.length - 1}
                                    </span>
                                  )}
                                </td>
                                <td className="text-sm whitespace-nowrap">
                                  {a.resources.length}
                                  {notReady > 0 && (
                                    <span className="ml-1.5 text-amber-700 dark:text-amber-400">
                                      {notReady} not ready
                                    </span>
                                  )}
                                </td>
                                <td className="text-sm">
                                  {urls.length ? (
                                    <div className="flex flex-col gap-0.5">
                                      {urls.map((u) => (
                                        <a
                                          key={u}
                                          href={u}
                                          target="_blank"
                                          rel="noreferrer"
                                          onClick={(e) => e.stopPropagation()}
                                          className="inline-flex items-center gap-1 whitespace-nowrap"
                                        >
                                          {u.replace(/^https?:\/\//, "")}
                                          <Icon name="external" size={13} />
                                        </a>
                                      ))}
                                    </div>
                                  ) : (
                                    <span className="text-muted">-</span>
                                  )}
                                </td>
                                <td>
                                  <Pill
                                    tone={
                                      a.state === "Not yet"
                                        ? "idle"
                                        : stateTone(a.state)
                                    }
                                    label={a.state}
                                  />
                                  {a.message && (
                                    <div className="text-muted mt-1 line-clamp-2 max-w-md text-xs">
                                      {a.message}
                                    </div>
                                  )}
                                </td>
                              </tr>
                              {open.has(a.key) && (
                                <tr>
                                  <td colSpan={5}>
                                    <BundleDetail
                                      bundle={a.bundle}
                                      bds={a.bds}
                                      backLabel={name}
                                    />
                                  </td>
                                </tr>
                              )}
                            </Fragment>
                          );
                        })}
                      </tbody>
                    </Table>
                  </div>
                )}
              </section>
            ))}
          </div>
        </>
      )}
      {can(TYPES.FLEET_HELM_OP, "create") && (
        <div className="mt-6 flex flex-wrap gap-2">
          <Link
            className="btn btn-secondary"
            to={paths.newDeployment([targetArg(here)])}
          >
            Deploy to this cluster
          </Link>
          {tpl && (
            <Link
              className="btn btn-tertiary"
              to={paths.newDeployment([`template/${tpl}`])}
            >
              Deploy to every {tpl} cluster
            </Link>
          )}
        </div>
      )}
      <p className="text-muted mt-2.5 text-sm">
        CLI: <code>hyve cluster deployments {name}</code>,{" "}
        <code>hyve deploy create NAME ... --to {targetArg(here)}</code>
      </p>
      {!host && (
        <>
          <h3 className="mt-6">Secrets</h3>
          <p className="text-muted text-sm">
            The credentials its Cluster API provider reads, and what Deployments
            living in {ns} copy to clusters, from {ns}.
          </p>
          <SecretsSection
            load={(r) => clusterSecrets(r, cluster, data?.dl.deployments || [])}
            deps={[ns, name, data?.dl.deployments.length]}
            hint={`In ${ns}, the environment: providers read credentials here for every cluster in it.`}
            empty="Its provider and its environment's Deployments don't need a Secret here."
          />
        </>
      )}
    </div>
  );
}
