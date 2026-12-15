# Scheduler extender (optional)

The extender answers two questions the default scheduler cannot:

1. **NUMA fit** — does a 4-card request fit inside one NUMA group on this node?
   The `accelerator.com/topology` annotation has the grouping; the default
   scheduler has no idea it exists.
2. **Vendor homogeneity** — a multi-pod job should not be split across a PPU node
   and an NVIDIA node, because the containers then need two different user-space
   stacks and usually a rebuild.

Everything else (capacity, taints, affinity) is already handled natively. The
extender deliberately does not re-implement scheduling: it reads
`accelerator.com/count` / `accelerator.com/ready` labels and returns a score.

It also enforces the two hardware constraints a unified resource cannot express —
**and in native mode it reads capacity under the vendor's resource name**, not only
under `accelerator.com/gpu`:

| Pod request | Effect |
|---|---|
| `annotations: accelerator.com/vendor: nvidia` | hard filter: nodes of another vendor are dropped with a reason |
| `annotations: accelerator.com/model: "A100*"` | hard filter: comma = OR, trailing `*` = prefix match; a node that reports no model is **not** treated as compatible |
| neither annotation | scoring only (locality + homogeneity), as before |

Why an HTTP extender instead of a scheduler plugin: an extender is a plain HTTP
service with **no coupling to the scheduler framework's Go API**, which changes
between minor releases. The cost is one extra RPC per scheduling cycle for pods
that request accelerators. An out-of-tree plugin would need to be compiled against
each Kubernetes version and shipped as a replacement scheduler.

## Enable it

1. Turn it on in the policy:

```yaml
spec:
  scheduling:
    enabled: true
    preferNUMA: true
    preferSameVendor: true
```

`enabled` only turns the *scoring* on or off; the HTTP listener is the manager's
`--extender-addr` flag. Two switches on purpose: editing kube-scheduler's config is
a control-plane change that this operator will not perform implicitly, so "the
server exists" and "the policy prefers NUMA" are separate decisions.

2. Uncomment `--extender-addr=:8888` in `deploy/manager/deployment.yaml`, and
   create the Service the scheduler will call (the manager Deployment already
   declares the `extender` container port):

```bash
kubectl -n accelerator-system create service clusterip accelerator-extender \
  --tcp=8888:8888 --dry-run=client -o yaml \
  | kubectl label --local -f - app.kubernetes.io/part-of=universal-gpu-operator -o yaml \
  | kubectl apply -f -
# then pin the selector to the manager pods:
kubectl -n accelerator-system patch svc accelerator-extender \
  -p '{"spec":{"selector":{"app.kubernetes.io/name":"universal-gpu-operator"}}}'
```

3. Point the scheduler at it. This is a **cluster-wide, control-plane edit** —
   which is why the operator never does it itself.

```yaml
apiVersion: kubescheduler.config.k8s.io/v1
kind: KubeSchedulerConfiguration
profiles:
  - schedulerName: default-scheduler
    plugins:
      extender:
        - urlPrefix: "http://accelerator-extender.accelerator-system.svc:8888"
          # /filter re-checks capacity against the label when allocatable has not
          # caught up yet, and answers in the same shape the scheduler asked in.
          filterVerb: "/filter"
          prioritizeVerb: "/prioritize"
          weight: 10
          # Only called for pods the extender recognises; the handler returns an
          # empty map for others, which the scheduler treats as "no opinion".
          enableHTTPS: false
```

With `kubeadm`, edit `/etc/kubernetes/scheduler.conf`'s companion config
(`/etc/kubernetes/scheduler-config.yaml`) and add
`--config=/etc/kubernetes/scheduler-config.yaml` to the scheduler static pod,
then restart it by deleting the pod.

## Scoring

`ScoreNode` is a pure function (see `internal/scheduler/extender.go`), max 10:

| Points | Condition |
| --- | --- |
| 0–4 | Baseline, proportional to free cards, capped at 4 |
| +3 | Requested cards fit in one NUMA group |
| +2 | Node vendor matches the pod's `accelerator.com/vendor` annotation |
| +1 | Node labelled `accelerator.com/dedicated=true` |

The bands are ordered so that locality beats homogeneity and homogeneity beats a
hint. A node with zero free cards still scores, because `/prioritize` is not
`/filter`: returning 0 for it would be indistinguishable from "no opinion" and the
scheduler would ignore the distinction.

## Failure behaviour

If the extender is unreachable, the scheduler logs
`failed to run Score plugin` and treats the node as score 0 — scheduling still
works, it just loses the locality preference. That is the intended failure mode:
the extender is an optimisation, never a gate.
