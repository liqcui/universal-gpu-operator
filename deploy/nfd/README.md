# NFD prerequisites

`nodeFeature` is the first component in the reconciliation order because every
other component's `nodeSelector` depends on a label NFD produces:

```
nfd-worker → NodeFeatureRule → accelerator.com/device=true → accelerator-agent DS
```

The operator **configures** NFD and **never installs** it. Two NFD workers on one
node alternately remove each other's labels, and the symptom is a DaemonSet that
oscillates between `desired=8` and `desired=0` with no error anywhere.

## Install NFD first

```bash
# Upstream chart. On an offline cluster, mirror the images and pass --set
# image.repository=... for both the worker and the gc.
helm repo add nfd https://kubernetes-sigs.github.io/node-feature-discovery/charts
helm install nfd nfd/node-feature-discovery \
  --namespace node-feature-discovery --create-namespace

# Or reuse the NFD that an existing GPU Operator already ships:
kubectl get ds -A | grep -E 'nfd-worker|node-feature-discovery-worker'
# GPU Operator: namespace gpu-operator, DaemonSet
#   gpu-operator-node-feature-discovery-worker
#   Deployment gpu-operator-node-feature-discovery-master
# Point the policy at it:
#   spec.nodeFeature.nfdNamespace: gpu-operator
```

## What the operator writes

| Object | Purpose |
| --- | --- |
| NodeFeatureRule `accelerator-detection` | One rule per enabled vendor, each setting `accelerator.com/device=true` |

The rule is **per vendor on purpose**. One combined rule produces the message
"the accelerator rule did not match"; six rules produce "the metax rule did not
match", which is the actual question being asked. Only `accelerator.com/device`
is an NFD label: `installed`, `ready`, `count`, `vendor`, `model` are written by
the node labeler from the enumerated devices.

The operator no longer renders a worker ConfigMap in its own namespace. NFD's
worker only reads `nfd-worker.conf` from its own namespace, so such a ConfigMap
could never be mounted across namespaces. When the worker's whitelist needs
widening, opt in explicitly:

```yaml
spec:
  nodeFeature:
    nfdNamespace: gpu-operator
    syncWorkerConfig: true   # default false
```

With `syncWorkerConfig` on, the controller finds the NFD worker by its DaemonSet
(both upstream `nfd-worker` and GPU Operator
`gpu-operator-node-feature-discovery-worker` are recognised), locates the
ConfigMap that DaemonSet actually mounts, and merges `"03"` into
`sources.pci.deviceClassWhitelist` while preserving comments, key order and every
unrelated setting. An entry already present is a no-op, so the worker's config
watcher is not churned.

## The whitelist trap

NFD only reports `pci.device` features for PCI classes in its whitelist. The
stock default is `03`, which means *display* controllers, i.e. class `0300`/`0302`
are in but `0380` (other) is not, and non-`03` accelerator classes never appear.
Different vendors sit on different classes:

| Vendor | PCI vendor ID | Class | In default whitelist |
| --- | --- | --- | --- |
| NVIDIA | `10de` | `0300` (VGA) / `0302` (3D controller) | yes |
| AMD | `1002` | `0300`/`0302` | yes |
| T-Head PPU | `1ded` | `0302` | yes, but only after the whitelist is widened for the `0380` SKUs |
| Huawei Ascend | `19e5` | `1200` (processing accelerator) | **no** |
| MetaX | `9999` (verified on cluster-c) | `0380` (`9999:4000`, C550) | yes after the `03` whitelist |

If your nodes come up with no `accelerator.com/device` label, check the worker's
effective `deviceClassWhitelist` first, not the rule.

## When the worker config cannot be found

With `syncWorkerConfig: true`, `nodeFeature` reports
`AfterApplyFailed: no nfd-worker DaemonSet found ...` when no recognised worker
exists in the policy's namespace (or the default namespace). Fixes:

1. Set `spec.nodeFeature.nfdNamespace` to where the NFD worker actually runs
   (for the GPU Operator: `gpu-operator`).
2. Turn `syncWorkerConfig` off and merge `03` into `nfd-worker.conf` manually.
3. Set `spec.components.nodeFeature.state: ignored` if NFD is managed by another
   system and you only need the node label from a manual patch (below).

NFD's master `extraLabelNs` does not need `accelerator.com` for **rule labels**:
on the validated GPU Operator NFD, a `NodeFeatureRule` label in `accelerator.com`
was applied even with `extraLabelNs: [nvidia.com]`. If a different NFD version
drops the label, add `accelerator.com` to `extraLabelNs` in the master config.

## Manual fallback (small clusters, or to unblock a demo)

```bash
kubectl label node <node> accelerator.com/device=true --overwrite
```

Note this only starts the chain; `installed`, `ready`, `count`, `vendor` are all
written by the node agent afterwards. Nothing removes the `device` label when a
card fails, which is exactly why this is a fallback and not a design.
