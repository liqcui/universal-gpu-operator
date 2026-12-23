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
kubectl get ds -A | grep nfd-worker
```

## What the operator writes

Into the install namespace:

| Object | Purpose |
| --- | --- |
| ConfigMap `accelerator-nfd-worker-conf` | `nfd-worker.conf` with `deviceClassWhitelist: ["03"]` and `deviceLabelFields: [vendor, device]` |
| NodeFeatureRule `accelerator-detection` | One rule per vendor, each setting `accelerator.com/device=true` and `accelerator.com/vendor=<id>` |

The rule is **per vendor on purpose**. One combined rule produces the message
"the accelerator rule did not match"; six rules produce "the metax rule did not
match", which is the actual question being asked.

## The whitelist trap

NFD only reports `pci.device` features for PCI classes in its whitelist, and the
default is `03` — which means *display* controllers, i.e. class `0300`/`0302` are
in but `0380` (other) is not, and non-`03` accelerator classes never appear.
Different vendors sit on different classes:

| Vendor | PCI vendor ID | Class | In default whitelist |
| --- | --- | --- | --- |
| NVIDIA | `10de` | `0302` (3D controller) | yes |
| AMD | `1002` | `0300`/`0302` | yes |
| T-Head PPU | `1ded` | `0302` | yes, but only after the whitelist is widened for the `0380` SKUs |
| Huawei Ascend | `19e5` | `1200` (processing accelerator) | **no** |
| MetaX | `9999` (verified on cluster-c) | `0380` (`9999:4000`, C550) | yes after the `03` whitelist |

The operator writes `deviceClassWhitelist: ["03"]` because it only owns the
config; widening past `03` requires the NFD worker to trust the feature source.
If your Ascend nodes come up with no `accelerator.com/device` label, that is this
line, not the rule.

## When the ConfigMap is ignored

The stock `nfd-worker` reads `/etc/kubernetes/node-feature-discovery/nfd-worker.conf`.
If NFD was installed by another operator with a different config path, our
ConfigMap is inert and `nodeFeature` stays `NotReady / NoLabelledNode` forever —
which is at least an honest failure. Two ways out:

1. Set `spec.components.nodeFeature.state: ignored` and merge
   `pci.deviceClassWhitelist` into whatever NFD actually reads.
2. Keep the component enabled and mount `accelerator-nfd-worker-conf` into that
   NFD at its expected path.

## Manual fallback (small clusters, or to unblock a demo)

```bash
kubectl label node <node> accelerator.com/device=true --overwrite
```

Note this only starts the chain; `installed`, `ready`, `count`, `vendor` are all
written by the node agent afterwards. Nothing removes the `device` label when a
card fails, which is exactly why this is a fallback and not a design.
