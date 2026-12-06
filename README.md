<p align="center">
  <img src="images/banner.svg" alt="Hyve Banner" width="800">
</p>

# Hyve

Build Kubernetes clusters, deliver apps, control access. hyve makes clusters from templates with [Cluster API](https://cluster-api.sigs.k8s.io/), or imports ones you already have, and delivers what runs on them with [Fleet](https://fleet.rancher.io/). A **ClusterTemplate** is a Cluster API ClusterClass with defaults, locked variables and an expiry schedule. hyve's host endpoint is what users sign in to, what decides who reaches which cluster, and what each cluster's agent connects to.

[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

## How it works

- **Clusters** are Cluster API `Cluster`s in an environment (a namespace). One labelled `hyve.io/template` is filled in from its template when it's created, whether that's by the CLI, `kubectl`, GitOps or the UI. The template's locked variables stay locked.
- **Templates** live beside their ClusterClass. A template holds the cluster's settings, not what runs on it.
- **Deployments** are plain Fleet `HelmOp`s, `GitRepo`s and `Bundle`s, aimed at ClusterGroups. hyve keeps a group for each template and each environment (CAAPF keeps one per ClusterClass), so `hyve deploy create --to template/NAME` reaches every cluster made from a template, wherever it is.
- **Secrets** are plain Kubernetes Secrets. A Deployment names the Secrets it needs, and Fleet copies them to its clusters. hyve holds no values, so fill the Secrets however your install manages them.
- **Expiry**: hyve-controller deletes a cluster when its `hyve.io/expires-at` passes, set from the template's schedule or `--ttl`.
- **Signing in**: `hyve login <url>` signs in to the hyve host. Every command then reaches the management cluster through `<url>/k8s/clusters/local` as you, and `hyve cluster auth` gives kubectl access to a cluster the same way: an environment's clusters, or `local`, the host cluster itself, which `hyve cluster list` shows first.

## Install

```bash
brew install cbridges1/tap/hyve                   # macOS and Linux
# or: go install github.com/cbridges1/hyve@latest
hyve install --host-url https://hyve.example.com --host-tls-cert tls.crt --host-tls-key tls.key
```

`hyve install` puts hyve-controller and the host endpoint on the cluster your kubeconfig points at, with whatever's missing of cert-manager, Cluster API (through the CAPI Operator), CAAPF and Fleet. `hyve local up` does the same on a K3s container in Docker on your machine, and `hyve install --replace-rancher` takes over a cluster that runs Rancher, keeping Fleet and Cluster API.

## Quick start

```bash
hyve login https://hyve.example.com
hyve env create dev && hyve env use dev
hyve template create capd-small --class capd --workers 1 --schedule "0 20 * * *"
hyve deploy create podinfo --helm podinfo --repo https://stefanprodan.github.io/podinfo --version 6.7.1 --to template/capd-small
hyve cluster create demo -t capd-small
hyve cluster deployments demo             # what's on it, and why
hyve cluster kubeconfig demo > demo.yaml
hyve ui                                   # the web UI, signed in
```

`hyve ui` opens the UI, served by the host (or through the CLI at `http://127.0.0.1:30445` when the host's certificate is from a private CA).

`hyve template render -f template.yaml -f class.yaml` prints what a template produces without touching a cluster. `hyve template convert` converts old hyve Templates and herd ClusterTemplates.

## Development

```bash
task ui             # build the UI for the binary to embed
task build          # build the binary
task check          # go vet + tests
task local          # build the binary and a hyve:dev image (which builds the UI), then hyve local up with them
HYVE_HOST=https://127.0.0.1:30444 task ui:dev    # the UI with hot reload, against a running host
```

The docs are in [hyve-website](https://cbridges1.github.io/hyve-website/).
