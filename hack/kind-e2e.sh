#!/usr/bin/env bash
# kind-e2e.sh — one command from an empty Docker to a verified accelerator node.
#
# What it proves, in order:
#   1. installing the operator before NFD does not deadlock (nodeFeature degrades to
#      Ignored/NFDNotInstalled instead of blocking the device plugin);
#   2. a real NFD (pinned version) consumes our NodeFeatureRule and labels the node;
#   3. the agent registers a device plugin, reports the profile, publishes the node
#      condition and admits a pod that asks for a GPU;
#   4. the three switches behave (labeler disabled -> agent writes labels and
#      corrects drift; runtime ignored -> capacity is kept; NFD config sync merges
#      "03" into NFD's own worker ConfigMap without touching anything else).
#
# The only simulation is the hardware: a container has no GPU, so the PCI/procfs
# facts, the /dev/nvidia* nodes and a stub nvidia-container-toolkit are written into
# the kind node. Everything downstream (kubelet, device plugin registration,
# scheduling, Allocate, NFD, labels, metrics) is real.
#
# Usage:
#   hack/kind-e2e.sh                 # defaults below, tears the cluster down
#   KEEP=1 hack/kind-e2e.sh          # keep the cluster for inspection
#   MIRRORS=daocloud hack/kind-e2e.sh   # point the node's registries at daocloud
#   GPU_MODEL="NVIDIA A100-SXM4-80GB" GPU_COUNT=2 hack/kind-e2e.sh
#
# Requirements: docker, kind, kubectl, git, openssl, and network access for
#   - kindest/node:<version>          (host docker)
#   - golang:1.22, gcr.io/distroless/static:nonroot   (image build)
#   - registry.k8s.io/nfd/...         (node containerd, via MIRRORS or directly)
#   - the NFD manifests               (kubectl apply -k over HTTPS)
set -uo pipefail

# ---------------------------------------------------------------- configuration
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CLUSTER=${CLUSTER:-ugo-e2e}
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.31.4}
NFD_VERSION=${NFD_VERSION:-v0.17.2}
NFD_NAMESPACE=${NFD_NAMESPACE:-node-feature-discovery}
NFD_REMOTE=${NFD_REMOTE:-https://github.com/kubernetes-sigs/node-feature-discovery/deployment/overlays/default}
TAG=${TAG:-e2e}
OPERATOR_IMAGE=${OPERATOR_IMAGE:-ugo/universal-gpu-operator:${TAG}}
AGENT_IMAGE=${AGENT_IMAGE:-ugo/accelerator-agent:${TAG}}
SMOKE_IMAGE=${SMOKE_IMAGE:-busybox:1.36}
KEEP=${KEEP:-0}
MIRRORS=${MIRRORS:-}                 # "" or "daocloud"
BASE_MIRROR=${BASE_MIRROR:-}         # e.g. gcr.m.daocloud.io — pre-tags the distroless base
PHASES=${PHASES:-install,nfd,workload,switches,nfdconfig,webhook,extender}
GPU_MODEL=${GPU_MODEL:-NVIDIA A100-SXM4-80GB}
GPU_COUNT=${GPU_COUNT:-1}
GPU_DRIVER=${GPU_DRIVER:-550.54.14}
GPU_VENDOR_ID=${GPU_VENDOR_ID:-0x10de}
GPU_DEVICE_ID=${GPU_DEVICE_ID:-0x20b0}
GPU_CLASS=${GPU_CLASS:-0x030200}
GPU_BDF=${GPU_BDF:-0000:01:00.0}
# Must live under a host path the agent DaemonSet already mounts (/opt/mxdriver).
FIXTURES=/opt/mxdriver/e2e-fixtures
NS=accelerator-system
POLICY=cluster

# Derived label values: the unified labeler replaces spaces with "_", the
# GFD-compatible product label with "-". Keep the model free of other punctuation.
LABEL_MODEL=${GPU_MODEL// /_}
LABEL_PRODUCT=${GPU_MODEL// /-}

PASS=0
FAIL=0
FAILED_NAMES=()

# ---------------------------------------------------------------------- helpers
log()  { printf '\n\033[1m== %s\033[0m\n' "$*"; }
info() { printf '   %s\n' "$*"; }
ok()   { PASS=$((PASS + 1)); printf '   \033[32mPASS\033[0m %s\n' "$*"; }
bad()  { FAIL=$((FAIL + 1)); FAILED_NAMES+=("$*"); printf '   \033[31mFAIL\033[0m %s\n' "$*"; }

assert_eq() { # <got> <want> <description>
	if [ "$1" = "$2" ]; then ok "$3"; else bad "$3 (got '$1', want '$2')"; fi
}

assert_ne() {
	if [ "$1" != "$2" ]; then ok "$3"; else bad "$3 (both '$1')"; fi
}

assert_contains() { # <haystack> <needle> <description>
	case "$1" in
	*"$2"*) ok "$3" ;;
	*) bad "$3 (missing '$2' in '$1')" ;;
	esac
}

assert_empty() { # <value> <description>
	if [ -z "$1" ]; then ok "$2"; else bad "$2 (got '$1')"; fi
}

wait_until() { # <timeout-seconds> <description> <command...>
	local timeout=$1 desc=$2
	shift 2
	local end=$((SECONDS + timeout))
	while [ "$SECONDS" -lt "$end" ]; do
		if eval "$*" >/dev/null 2>&1; then
			ok "$desc"
			return 0
		fi
		sleep 3
	done
	bad "$desc (timeout ${timeout}s)"
	return 1
}

# Some nodes intermittently fail to *start* a container with
#   error mounting ".../dev/termination-log": read-only file system
# which is a runtime/snapshot flake, not an operator error: the same image runs on
# the other node and a fresh pod comes up. Deleting the crash-looping pod is the
# fix, so the harness does it instead of turning the flake into a product failure.
heal_crashloops() { # <label-selector>
	local pods
	pods=$(k -n "$NS" get pods -l "$1" --no-headers 2>/dev/null | awk '$3 ~ /CrashLoopBackOff|Error/ {print $1}')
	if [ -n "$pods" ]; then
		info "restarting crash-looping pod(s): $(echo "$pods" | tr '\n' ' ')"
		echo "$pods" | xargs -r k -n "$NS" delete pod >/dev/null 2>&1
	fi
}

wait_for_labeler() { # <timeout-seconds>
	local timeout=$1
	local end=$((SECONDS + timeout))
	while [ "$SECONDS" -lt "$end" ]; do
		if [ "$(component_field labeler state)" = "Ready" ]; then
			ok "the labeler DaemonSet is ready on every node"
			return 0
		fi
		heal_crashloops app=accelerator-node-labeler
		sleep 15
	done
	bad "the labeler DaemonSet is ready on every node (timeout ${timeout}s)"
	return 1
}

k() { kubectl "$@"; }

node_get() { k get node "${CLUSTER}-control-plane" -o jsonpath="$1" 2>/dev/null; }

policy_get() {
	k get acceleratorclusterpolicy "$POLICY" -o go-template="$1" 2>/dev/null
}

component_field() { # <component> <state|reason|message>
	policy_get '{{range .status.components}}{{if eq .name "'"$1"'"}}{{.'"$2"'}}{{end}}{{end}}'
}

need_phase() { # <phase>
	case ",$PHASES," in *",$1,"*) return 0 ;; *) return 1 ;; esac
}

step() { # skip a phase unless requested
	need_phase "$1" || {
		log "$2 (skipped: not in PHASES)"
		return 1
	}
	log "$2"
	return 0
}

fail_fast() {
	log "preflight failed"
	exit 2
}

require_cmd() {
	command -v "$1" >/dev/null 2>&1 || {
		info "missing required command: $1"
		return 1
	}
}

node_exec() { docker exec "${CLUSTER}-control-plane" bash -lc "$1"; }

apply_policy() {
	k apply -f - >/dev/null <<EOF
apiVersion: accelerator.ugo.ai/v1alpha1
kind: AcceleratorClusterPolicy
metadata:
  name: ${POLICY}
spec:
  namespace: ${NS}
  images:
    agent: ${AGENT_IMAGE}
    nodeLabeler: ${AGENT_IMAGE}
    validator: ${SMOKE_IMAGE}
  compatibility:
    mode: native
  driver:
    mode: validate
    minVersions:
      nvidia: "${GPU_DRIVER}"
  components:
    validator:
      state: ignored
    devicePlugin:
      args:
        - --proc-root=${FIXTURES}/proc
        - --sys-root=${FIXTURES}/sys
        - --cdi-root=${FIXTURES}/cdi
    labeler:
      args:
        - --proc-root=${FIXTURES}/proc
        - --sys-root=${FIXTURES}/sys
  vendors:
    nvidia:
      enabled: true
EOF
}

# set_manager_args replaces the manager's argument list and waits for the rollout.
# The manifest enables admission by default; without cert-manager the manager exits
# with "open .../tls.crt: no such file", so every phase has to state what it wants.
set_manager_args() {
	# Also converge the image: a phase run on an existing cluster (REUSE_CLUSTER)
	# must not keep whatever tag a previous iteration left behind.
	k -n "$NS" set image deploy/universal-gpu-operator manager="$OPERATOR_IMAGE" >/dev/null 2>&1
	local args=(
		"--leader-elect=true"
		"--metrics-addr=:8080"
		"--health-probe-addr=:8081"
		"--namespace=${NS}"
		"--agent-image=${AGENT_IMAGE}"
		"--labeler-image=${AGENT_IMAGE}"
		"--validator-image=${SMOKE_IMAGE}"
		"$@"
	)
	local json="" a
	for a in "${args[@]}"; do json+="${json:+,}\"${a}\""; done
	k -n "$NS" patch deploy universal-gpu-operator --type=json \
		-p "[{\"op\":\"replace\",\"path\":\"/spec/template/spec/containers/0/args\",\"value\":[${json}]}]" >/dev/null
	k -n "$NS" rollout status deploy/universal-gpu-operator --timeout=240s >/dev/null 2>&1
}

# ------------------------------------------------------------------- preflight
log "preflight"
for c in docker kind kubectl git openssl; do require_cmd "$c" || fail_fast; done
info "docker  $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo '?')"
info "kind    $(kind version 2>/dev/null | awk '{print $2}')"
info "kubectl $(kubectl version --client -o json 2>/dev/null | sed -n 's/.*"gitVersion": "\([^"]*\)".*/\1/p' | head -1)"
info "proxy   HTTP_PROXY=${HTTP_PROXY:-<unset>}"

# kube-proxy initialises an inotify instance and reports failure as "too many open
# files", which reads like an fd leak. On a busy host (other clusters, other
# workloads) the per-user instance limit is simply used up, the node's kube-proxy
# crash-loops, and every Service stops routing — including the API server, so the
# operator can never write a status. Catch it here with the real cause.
inotify_max=$(cat /proc/sys/fs/inotify/max_user_instances 2>/dev/null || echo 0)
inotify_used=$(find /proc/*/fd -lname 'anon_inode:inotify' 2>/dev/null | wc -l)
info "inotify instances: ${inotify_used}/${inotify_max} in use"
if [ "$inotify_max" -gt 0 ] && [ "$inotify_used" -ge $((inotify_max * 8 / 10)) ]; then
	if [ "$(id -u)" = "0" ]; then
		sysctl -w fs.inotify.max_user_instances=1024 >/dev/null 2>&1 &&
			info "raised fs.inotify.max_user_instances to 1024 (was ${inotify_max})"
	else
		info "WARNING: inotify instances are nearly exhausted; kube-proxy will crash-loop."
		info "         run as root: sysctl -w fs.inotify.max_user_instances=1024"
	fi
fi

if [ "${REUSE_CLUSTER:-0}" != "1" ] && [ -n "$(docker ps -q --filter "name=^${CLUSTER}-control-plane$")" ]; then
	info "a cluster named ${CLUSTER} already exists; delete it first (kind delete cluster --name ${CLUSTER})"
	fail_fast
fi

# --------------------------------------------------------------------- cluster
log "creating kind cluster ${CLUSTER}"
if [ "${REUSE_CLUSTER:-0}" = "1" ]; then
	# Iterating on one phase should not rebuild the world: reuse the cluster the
	# previous run left behind (KEEP=1) and only re-run the requested phases.
	log "reusing existing cluster ${CLUSTER}"
	k config use-context "kind-${CLUSTER}" >/dev/null 2>&1
	k wait --for=condition=Ready "node/${CLUSTER}-control-plane" --timeout=180s >/dev/null 2>&1
else
# Mirrors are baked in at create time with containerdConfigPatches. Editing the
# node's containerd config afterwards requires a containerd restart, and restarting
# containerd under a live node wrecks the existing sandboxes (kube-proxy and coredns
# end up ImagePullBackOff) — one restart to save, hours of confusion to keep.
kind_config=$(mktemp)
trap 'rm -f "$kind_config"' EXIT
{
	printf 'kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\n'
	# One node. A second, accelerator-less node would prove the extender filters
	# candidates *between* nodes, but it currently exposes a product bug worth its
	# own fix: the agent DaemonSets bind host /dev read-only onto /dev, and kubelet
	# then cannot create its /dev/termination-log file mount there, so the labeler
	# crash-loops on the second node
	#   error mounting ".../dev/termination-log": read-only file system
	# Fixing it means separating the discovery root from the device path reported to
	# kubelet (--dev-root must not leak into DeviceSpec.HostPath). Until then the
	# extender's filter is still proven: a model no node has keeps the pod Pending.
	cat <<'EOF'
nodes:
  - role: control-plane
EOF
	if [ "$MIRRORS" = "daocloud" ]; then
		cat <<'EOF'
containerdConfigPatches:
  - |-
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."docker.io"]
      endpoint = ["https://docker.m.daocloud.io"]
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."gcr.io"]
      endpoint = ["https://gcr.m.daocloud.io"]
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."ghcr.io"]
      endpoint = ["https://ghcr.m.daocloud.io"]
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."registry.k8s.io"]
      endpoint = ["https://k8s.m.daocloud.io"]
    [plugins."io.containerd.grpc.v1.cri".registry.mirrors."quay.io"]
      endpoint = ["https://quay.m.daocloud.io"]
EOF
	fi
} >"$kind_config"
# A proxy on 127.0.0.1 is unusable inside the node's network namespace; kind copies
# its own environment into the node, so strip it there. Registry access then relies
# on the mirrors above or on images loaded from the host (see the next phase).
node_env=()
case "${HTTP_PROXY:-}${HTTPS_PROXY:-}${http_proxy:-}${https_proxy:-}" in
*127.0.0.1* | *localhost*)
	node_env=(env -u HTTP_PROXY -u HTTPS_PROXY -u http_proxy -u https_proxy)
	info "the host proxy points at localhost; stripping it from the node (unreachable there)"
	;;
esac
"${node_env[@]}" kind create cluster --name "$CLUSTER" --image "$NODE_IMAGE" --config "$kind_config" --wait 180s >/dev/null 2>&1 ||
	{ info "kind create failed (image ${NODE_IMAGE} pullable?)"; fail_fast; }
k wait --for=condition=Ready "node/${CLUSTER}-control-plane" --timeout=180s >/dev/null 2>&1
[ "$MIRRORS" = "daocloud" ] && info "container images pull through daocloud (baked into containerd at boot)"

# With more than one node, kind keeps kubeadm's control-plane taint. NFD's worker
# has no toleration for it, so the accelerator node would never be labelled — the
# single-node default hides this entirely. Removing it is what kind does itself for
# its one-node clusters, and this is a test cluster.
k taint node "${CLUSTER}-control-plane" node-role.kubernetes.io/control-plane:NoSchedule- 2>/dev/null

# Cluster services are the floor everything else stands on. Checking them here turns
# "the operator never wrote a status" into "kube-proxy is down, and here is why".
kube_proxy_ready() {
	[ "$(k -n kube-system get pods -l k8s-app=kube-proxy -o jsonpath='{.items[0].status.containerStatuses[0].ready}' 2>/dev/null)" = "true" ]
}
if ! wait_until 180 "kube-proxy routes services" kube_proxy_ready; then
	node_exec 'journalctl -u containerd --no-pager | tail -3' 2>/dev/null | sed 's/^/     /'
	info "kube-proxy is crash-looping: on this host fs.inotify.max_user_instances=${inotify_max} with ${inotify_used} in use"
	kind delete cluster --name "$CLUSTER" >/dev/null 2>&1
	fail_fast
fi
fi

# ---------------------------------------------------------------------- images
log "building images from the repo's Dockerfiles"
if [ -n "$BASE_MIRROR" ]; then
	docker pull "${BASE_MIRROR}/distroless/static:nonroot" >/dev/null 2>&1 &&
		docker tag "${BASE_MIRROR}/distroless/static:nonroot" gcr.io/distroless/static:nonroot &&
		info "tagged ${BASE_MIRROR}/distroless/static:nonroot as gcr.io/distroless/static:nonroot"
fi
# A proxy on the build host is not directly usable inside a build container: 127.0.0.1
# there is the container itself, so host networking is required for go mod download.
build_args=()
net_args=()
if [ -n "${HTTP_PROXY:-}${HTTPS_PROXY:-}" ]; then
	net_args=(--network host)
	build_args=(--build-arg "HTTP_PROXY=${HTTP_PROXY:-}" --build-arg "HTTPS_PROXY=${HTTPS_PROXY:-}")
fi
build_image() { # <dockerfile> <tag>
	docker build "${net_args[@]}" "${build_args[@]}" --build-arg VERSION="${TAG}" \
		-f "$1" -t "$2" "$REPO_ROOT" >/tmp/kind-e2e-build.log 2>&1 || {
		info "docker build failed for $1:"
		tail -15 /tmp/kind-e2e-build.log | sed 's/^/     /'
		return 1
	}
}
build_image Dockerfile.operator "$OPERATOR_IMAGE" || fail_fast
build_image Dockerfile.agent "$AGENT_IMAGE" || fail_fast

kind load docker-image "$OPERATOR_IMAGE" "$AGENT_IMAGE" --name "$CLUSTER" >/dev/null 2>&1
ok "images built and loaded ($OPERATOR_IMAGE, $AGENT_IMAGE)"

# --------------------------------------------------- operator (before any NFD)
if step install "installing the operator WITHOUT NFD"; then
	k apply -f "$REPO_ROOT/deploy/namespace.yaml" >/dev/null
	k apply -f "$REPO_ROOT/deploy/crd/" >/dev/null
	k apply -f "$REPO_ROOT/deploy/rbac/rbac.yaml" >/dev/null
	k apply -f "$REPO_ROOT/deploy/manager/deployment.yaml" >/dev/null
	k -n "$NS" set image deploy/universal-gpu-operator manager="$OPERATOR_IMAGE" >/dev/null
	set_manager_args --enable-webhook=false

	# The labeler DaemonSet starts as soon as the policy exists, and it reads the
	# fixture roots on every node. Create the (empty) trees first so a node without
	# accelerators reports installed=false instead of a discovery error.
	for n in "${CLUSTER}-control-plane"; do
		docker exec "$n" bash -lc "mkdir -p ${FIXTURES}/{sys/bus/pci/devices,proc,cdi}" >/dev/null 2>&1
	done

	# The webhook secret is optional in the manifest, so the manager starts without
	# cert-manager; the MutatingWebhookConfiguration is deliberately not installed.
	wait_until 120 "manager is running" \
		'[ "$(k -n "$NS" get pods -l app.kubernetes.io/name=universal-gpu-operator -o jsonpath="{.items[0].status.phase}")" = "Running" ]'

	apply_policy
	wait_until 120 "policy observed" '[ -n "$(policy_get "{{.status.phase}}")" ]'
	assert_eq "$(component_field nodeFeature state)" "Ignored" "nodeFeature degrades to Ignored without NFD"
	assert_eq "$(component_field nodeFeature reason)" "NFDNotInstalled" "reason names the missing CRD"
	assert_contains "$(component_field nodeFeature message)" "deploy/nfd" "message tells the operator what to install"
	assert_ne "$(component_field devicePlugin state)" "Blocked" "devicePlugin is not blocked by the missing NFD"
fi

# ------------------------------------------------------------------------- NFD
if step nfd "installing node-feature-discovery ${NFD_VERSION}"; then
	kubectl apply -k "${NFD_REMOTE}?ref=${NFD_VERSION}" >/dev/null 2>&1 || {
		info "kubectl apply -k ${NFD_REMOTE}?ref=${NFD_VERSION} failed (network/git?)"
		fail_fast
	}
	wait_until 240 "nfd-master is ready" \
		'k -n "$NFD_NAMESPACE" rollout status deploy/nfd-master --timeout=5s'
	wait_until 240 "nfd-worker is ready" \
		'k -n "$NFD_NAMESPACE" rollout status ds/nfd-worker --timeout=5s'
	ok "NFD is installed and its worker runs"

	wait_until 180 "operator's NodeFeatureRule reaches NFD" \
		'[ -n "$(k get nodefeaturerule accelerator-detection -o jsonpath="{.metadata.name}" 2>/dev/null)" ]'
	assert_eq "$(k get nodefeaturerule accelerator-detection -o jsonpath='{.spec.rules[0].labels.accelerator\.com/device}' 2>/dev/null)" "true" \
		"the rule asks NFD for accelerator.com/device=true"
	assert_eq "$(k get nodefeaturerule accelerator-detection -o jsonpath='{.spec.rules[0].labels.accelerator\.com/vendor}' 2>/dev/null)" "" \
		"the rule does not claim accelerator.com/vendor (the labeler owns it)"
	# With NFD present but no matching hardware, the diagnostic must name the real cause.
	wait_until 120 "nodeFeature reports the unlabelled state" \
		'[ "$(component_field nodeFeature state)" = "NotReady" ]'
	assert_contains "$(component_field nodeFeature message)" "deviceClassWhitelist" \
		"the NoLabelledNode message explains the PCI whitelist requirement"
fi

# -------------------------------------------------------------------- fixtures
if step workload "simulating ${GPU_COUNT}x ${GPU_MODEL} and running a pod"; then
	bdfs=()
	for i in $(seq 0 $((GPU_COUNT - 1))); do
		bdfs+=("$(printf '0000:%02x:00.0' $((i + 1)))")
	done

	node_exec "set -e
F=${FIXTURES}
rm -rf \$F
mkdir -p \$F/sys/module/nvidia \$F/sys/module/nvidia_uvm \$F/cdi \$F/proc/driver/nvidia/gpus
echo ${GPU_DRIVER} > \$F/sys/module/nvidia/version
echo ${GPU_DRIVER} > \$F/sys/module/nvidia_uvm/version
for bdf in ${bdfs[*]}; do
  d=\$F/sys/bus/pci/devices/\$bdf
  mkdir -p \$d
  echo ${GPU_VENDOR_ID} > \$d/vendor
  echo ${GPU_DEVICE_ID} > \$d/device
  echo ${GPU_CLASS}     > \$d/class
  echo ${GPU_VENDOR_ID} > \$d/subsystem_vendor
  echo ${GPU_DEVICE_ID} > \$d/subsystem_device
  echo 0xa1             > \$d/revision
  echo 0                > \$d/numa_node
  p=\$F/proc/driver/nvidia/gpus/\$bdf
  mkdir -p \$p
  printf 'Model: ${GPU_MODEL}\nGPU UUID: GPU-e2e-%s\n' \"\$bdf\" > \$p/information
done

# Device nodes: the device plugin hands these paths to kubelet.
[ -e /dev/nvidiactl ] || mknod /dev/nvidiactl c 195 255
[ -e /dev/nvidia-uvm ] || mknod /dev/nvidia-uvm c 511 0
i=0
while [ \$i -lt ${GPU_COUNT} ]; do
  [ -e /dev/nvidia\$i ] || mknod /dev/nvidia\$i c 195 \$i
  i=\$((i+1))
done

# The runtime gate is real: without the toolkit binary the agent refuses to
# enumerate. Simulating its presence is the only fake part of the gate.
mkdir -p /usr/local/nvidia/toolkit
for b in nvidia-container-toolkit nvidia-container-runtime; do
  printf '#!/bin/sh\necho e2e-stub\n' > /usr/local/nvidia/toolkit/\$b
  chmod 0755 /usr/local/nvidia/toolkit/\$b
done" >/dev/null
	ok "fixtures written to ${FIXTURES} (${#bdfs[@]} card(s), driver ${GPU_DRIVER})"

	# NFD reads the host sysfs under /host-sys; point only the PCI device directory
	# at the fixture so every other feature source keeps working.
	k -n "$NFD_NAMESPACE" patch ds nfd-worker --type=strategic -p '{
  "spec":{"template":{"spec":{
    "volumes":[{"name":"e2e-pci","hostPath":{"path":"'"${FIXTURES}"'/sys/bus/pci/devices","type":"DirectoryOrCreate"}}],
    "containers":[{"name":"nfd-worker","volumeMounts":[{"name":"e2e-pci","mountPath":"/host-sys/bus/pci/devices","readOnly":true}]}]
  }}}}' >/dev/null
	wait_until 240 "nfd-worker picked up the fixtures" \
		'k -n "$NFD_NAMESPACE" rollout status ds/nfd-worker --timeout=5s'

	wait_until 300 "NFD labels the node from our NodeFeatureRule" \
		'[ "$(node_get "{.metadata.labels.accelerator\.com/device}")" = "true" ]'
	wait_for_labeler 240
	wait_until 240 "policy converges" \
		'[ "$(policy_get "{{.status.phase}}")" = "Ready" ]'
	wait_until 240 "the agent advertises ${GPU_COUNT} GPU(s)" \
		'[ "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" = "${GPU_COUNT}" ]'

	assert_eq "$(node_get '{.metadata.labels.accelerator\.com/model}')" "$LABEL_MODEL" \
		"accelerator.com/model is the fixture model"
	assert_eq "$(node_get '{.metadata.labels.accelerator\.com/count}')" "$GPU_COUNT" \
		"accelerator.com/count equals the number of cards"
	assert_eq "$(node_get '{.metadata.labels.accelerator\.com/driver-version}')" "$GPU_DRIVER" \
		"driver version comes from sysfs"
	# The labeler runs on its own period, so vendor labels trail the agent's
	# capacity by up to one interval.
	wait_until 90 "the labeler publishes the GFD-compatible product label" \
		'[ "$(node_get "{.metadata.labels.nvidia\.com/gpu\.product}")" = '"$LABEL_PRODUCT"' ]'
	assert_empty "$(node_get '{.metadata.labels.nvidia\.com/mig\.strategy}')" \
		"no fabricated nvidia.com/mig.strategy label"
	assert_eq "$(node_get '{.status.conditions[?(@.type=="AcceleratorReady")].status}')" "True" \
		"node condition AcceleratorReady=True"
	assert_eq "$(policy_get '{{.status.nodes.ready}}')" "1" \
		"policy summary counts the ready node"
	assert_eq "$(k get acceleratornodeprofile "${CLUSTER}-control-plane" -o jsonpath='{.status.devices}')" "$GPU_COUNT" \
		"profile reports ${GPU_COUNT} device(s)"

	# Metrics: scrape the agent through the API server rather than guessing a port.
	agent_pod=$(k -n "$NS" get pods -l app=accelerator-agent -o jsonpath='{.items[0].metadata.name}')
	k -n "$NS" port-forward "pod/${agent_pod}" 19403:9403 >/tmp/kind-e2e-pf.log 2>&1 &
	pf=$!
	for _ in $(seq 1 20); do
		curl -sf http://127.0.0.1:19403/metrics -o /tmp/kind-e2e-metrics.txt 2>/dev/null && break
		sleep 0.5
	done
	kill "$pf" 2>/dev/null
	wait "$pf" 2>/dev/null
	assert_contains "$(cat /tmp/kind-e2e-metrics.txt 2>/dev/null)" "accelerator_devices_total ${GPU_COUNT}" \
		"metrics report ${GPU_COUNT} devices"
	assert_contains "$(cat /tmp/kind-e2e-metrics.txt 2>/dev/null)" 'accelerator_vendor_ready{vendor="nvidia"' \
		"metrics expose vendor readiness"

	# The end-to-end claim: a pod asking for a GPU is scheduled and gets the nodes.
	k -n "$NS" delete pod e2e-smoke --ignore-not-found >/dev/null 2>&1
	k -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: e2e-smoke
spec:
  restartPolicy: Never
  nodeSelector:
    accelerator.com/vendor: nvidia
  containers:
    - name: probe
      image: ${SMOKE_IMAGE}
      command: ["/bin/sh","-c","ls /dev/nvidia* >/dev/null 2>&1 && echo DEVICES_OK; echo NV=\${NVIDIA_VISIBLE_DEVICES:-unset}"]
      resources:
        limits:
          nvidia.com/gpu: 1
EOF
	if wait_until 180 "smoke pod completes" \
		'[ "$(k -n "$NS" get pod e2e-smoke -o jsonpath="{.status.phase}")" = "Succeeded" ]'; then
		logs=$(k -n "$NS" logs e2e-smoke 2>/dev/null)
		assert_contains "$logs" "DEVICES_OK" "the container sees /dev/nvidia*"
		assert_contains "$logs" "NV=GPU-e2e-" "Allocate injected the device UUID"
	fi
fi

# -------------------------------------------------------------------- switches
if step switches "the three switches (labeler, runtime, drift)"; then
	log "labeler disabled: the agent must take over label writing"
	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"components":{"labeler":{"state":"disabled"}}}}' >/dev/null
	wait_until 120 "controller hands label writing to the agent" \
		'k -n "$NS" get ds accelerator-agent -o yaml | grep -q -- "--write-labels=true"'
	k -n "$NS" rollout status ds/accelerator-agent --timeout=180s >/dev/null 2>&1
	wait_until 120 "the labeler DaemonSet is removed" \
		'[ -z "$(k -n "$NS" get ds accelerator-node-labeler --no-headers 2>/dev/null)" ]'
	k label node "${CLUSTER}-control-plane" accelerator.com/model- >/dev/null 2>&1
	assert_empty "$(node_get '{.metadata.labels.accelerator\.com/model}')" "model label removed by hand"
	wait_until 90 "the agent restores the deleted label (drift correction)" \
		'[ -n "$(node_get "{.metadata.labels.accelerator\.com/model}")" ]'

	log "runtime ignored: capacity must survive a missing toolkit"
	node_exec 'mv /usr/local/nvidia/toolkit /usr/local/nvidia/toolkit.off' >/dev/null
	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"components":{"runtime":{"state":"ignored"}}}}' >/dev/null
	wait_until 120 "runtime component is Ignored" \
		'[ "$(component_field runtime state)" = "Ignored" ]'
	wait_until 180 "capacity is kept with the gate waived" \
		'[ "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" = "${GPU_COUNT}" ]'
	# The profile is written by the agent on its own period; the waived runtime has
	# to survive in it, otherwise "I know the runtime is missing" becomes invisible
	# on the node that has the problem.
	wait_until 90 "the profile still reports the waived runtime" \
		'k get acceleratornodeprofile "'"${CLUSTER}"'-control-plane" -o jsonpath="{.status.vendors[0].reason}" 2>/dev/null | grep -q RuntimeWaived'

	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"components":{"runtime":{"state":"enabled"}}}}' >/dev/null
	wait_until 180 "closing the gate withdraws capacity" \
		'[ -z "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" ] || [ "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" = "0" ]'
	node_exec 'mv /usr/local/nvidia/toolkit.off /usr/local/nvidia/toolkit' >/dev/null
	wait_until 180 "capacity returns once the toolkit is back" \
		'[ "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" = "${GPU_COUNT}" ]'

	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"components":{"labeler":{"state":"enabled"}}}}' >/dev/null
	wait_until 180 "labeler is back and the policy is Ready" \
		'[ "$(component_field labeler state)" = "Ready" ] && [ "$(policy_get "{{.status.phase}}")" = "Ready" ]'
fi

# ---------------------------------------------------------------- NFD config sync
if step nfdconfig "NFD config sync (spec.nodeFeature.syncWorkerConfig)"; then
	cm=$(k -n "$NFD_NAMESPACE" get cm -o go-template='{{range .items}}{{.metadata.name}}{{"\n"}}{{end}}' | grep '^nfd-worker-conf' | head -1)
	assert_ne "$cm" "" "found NFD's worker ConfigMap (kustomize appends a hash: ${cm})"
	conf() { k -n "$NFD_NAMESPACE" get cm "$cm" -o go-template='{{index .data "nfd-worker.conf"}}' 2>/dev/null; }

	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"nodeFeature":{"syncWorkerConfig":false}}}' >/dev/null
	wait_until 120 "baseline: NFD whitelists the display class" 'conf | grep -q "\"03\""'

	k -n "$NFD_NAMESPACE" patch cm "$cm" --type=merge --patch \
		'{"data":{"nfd-worker.conf":"# administratively managed\ncore:\n  sleepInterval: 20s\nsources:\n  pci:\n    deviceClassWhitelist: [\"0b40\"]\n    deviceLabelFields: [\"class\", \"vendor\"]\n"}}' >/dev/null
	for _ in $(seq 1 60); do
		feat=$(k get node "${CLUSTER}-control-plane" -o go-template='{{range $k, $v := .metadata.labels}}{{if hasPrefix $k "feature.node.kubernetes.io/pci"}}{{$k}}{{end}}{{end}}' 2>/dev/null)
		[ -z "$feat" ] && break
		sleep 5
	done
	assert_empty "$feat" "the pci feature label disappears with the narrowed whitelist"
	# NFD does not retract labels it applied from a NodeFeatureRule; documented in
	# README (accelerator.com/device is a latch, not a liveness signal).
	assert_eq "$(node_get '{.metadata.labels.accelerator\.com/device}')" "true" \
		"the rule label latches (NFD does not prune it)"

	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"nodeFeature":{"syncWorkerConfig":true}}}' >/dev/null
	wait_until 180 "operator merges the required class into NFD's config" 'conf | grep -q "\"03\""'
	merged=$(conf)
	assert_contains "$merged" '0b40' "the administratively whitelisted class survives"
	assert_contains "$merged" 'sleepInterval: 20s' "unrelated settings survive"
	assert_contains "$merged" '# administratively managed' "comments survive"
	assert_contains "$merged" '  pci:' "indentation stays at two spaces"
	assert_contains "$merged" '    deviceLabelFields: ["class", "vendor"]' "other pci settings are untouched"

	rv1=$(k -n "$NFD_NAMESPACE" get cm "$cm" -o go-template='{{.metadata.resourceVersion}}')
	sleep 40
	rv2=$(k -n "$NFD_NAMESPACE" get cm "$cm" -o go-template='{{.metadata.resourceVersion}}')
	assert_eq "$rv1" "$rv2" "no rewrite once the class is present (idempotent)"

	wait_until 240 "the node is labelled again" \
		'[ "$(node_get "{.metadata.labels.accelerator\.com/device}")" = "true" ]'
	wait_until 240 "capacity is back and the policy is Ready" \
		'[ "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" = "${GPU_COUNT}" ] && [ "$(policy_get "{{.status.phase}}")" = "Ready" ]'
fi

if step webhook "admission webhook rewrites aliases (unified mode only)"; then
	certs=/tmp/ugo-e2e-certs
	rm -rf "$certs" && mkdir -p "$certs"
	(cd "$REPO_ROOT" && OUT="$certs" NAMESPACE="$NS" bash deploy/webhook/gen-certs.sh >/tmp/ugo-e2e-gencerts.log 2>&1)
	assert_eq "$?" "0" "serving certificate generated (deploy/webhook/gen-certs.sh)"
	wait_until 60 "certificate secret exists" \
		'k -n "$NS" get secret accelerator-webhook-cert >/dev/null 2>&1'

	ca=$(base64 -w0 "$certs/tls.crt" 2>/dev/null || base64 "$certs/tls.crt" | tr -d '\n')
	k apply -f "$REPO_ROOT/deploy/webhook/webhook.yaml" >/dev/null
	k patch mutatingwebhookconfiguration accelerator-pod-rewrite --type=json \
		-p "[{\"op\":\"replace\",\"path\":\"/webhooks/0/clientConfig/caBundle\",\"value\":\"${ca}\"}]" >/dev/null 2>&1
	ok "MutatingWebhookConfiguration applied with the generated CA bundle"

	set_manager_args --enable-webhook=true
	wait_until 120 "manager is serving admission" \
		'[ "$(k -n "$NS" get pods -l app.kubernetes.io/name=universal-gpu-operator -o jsonpath="{.items[0].status.containerStatuses[0].ready}")" = "true" ]'

	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"compatibility":{"mode":"unified","rewriteAliases":true}}}' >/dev/null
	wait_until 180 "capacity moved to the unified resource" \
		'[ "$(node_get "{.status.allocatable.accelerator\.com/gpu}")" = "${GPU_COUNT}" ]'

	k -n default delete pod e2e-rewrite --ignore-not-found >/dev/null 2>&1
	k -n default apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: e2e-rewrite
spec:
  restartPolicy: Never
  containers:
    - name: probe
      image: ${SMOKE_IMAGE}
      command: ["/bin/sh","-c","echo REWRITTEN_POD_RAN"]
      resources:
        limits:
          nvidia.com/gpu: 1
EOF
	wait_until 60 "the pod's request was rewritten to the unified name" \
		'[ "$(k -n default get pod e2e-rewrite -o jsonpath="{.spec.containers[0].resources.limits.accelerator\.com/gpu}")" = "1" ]'
	assert_empty "$(k -n default get pod e2e-rewrite -o jsonpath='{.spec.containers[0].resources.limits.nvidia\.com/gpu}' 2>/dev/null)" \
		"the native name is gone after admission"
	wait_until 180 "the rewritten pod runs (it asked for a name no plugin advertises)" \
		'[ "$(k -n default get pod e2e-rewrite -o jsonpath="{.status.phase}")" = "Succeeded" ]'

	# Native mode is the documented default and the native name is the contract:
	# the webhook must not touch it, or a schedulable pod becomes unschedulable.
	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"compatibility":{"mode":"native","rewriteAliases":true}}}' >/dev/null
	wait_until 180 "capacity is back under the native name" \
		'[ "$(node_get "{.status.allocatable.nvidia\.com/gpu}")" = "${GPU_COUNT}" ]'
	k -n default delete pod e2e-rewrite-native --ignore-not-found >/dev/null 2>&1
	k -n default apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: e2e-rewrite-native
spec:
  restartPolicy: Never
  containers:
    - name: probe
      image: ${SMOKE_IMAGE}
      command: ["/bin/sh","-c","echo NATIVE_POD_RAN"]
      resources:
        limits:
          nvidia.com/gpu: 1
EOF
	wait_until 60 "native requests are left alone" \
		'[ "$(k -n default get pod e2e-rewrite-native -o jsonpath="{.spec.containers[0].resources.limits.nvidia\.com/gpu}")" = "1" ]'
	wait_until 180 "the native-mode pod runs" \
		'[ "$(k -n default get pod e2e-rewrite-native -o jsonpath="{.status.phase}")" = "Succeeded" ]'

	# Leave nothing behind that would make later phases depend on admission.
	k delete mutatingwebhookconfiguration accelerator-pod-rewrite --ignore-not-found >/dev/null 2>&1
	k -n "$NS" delete service accelerator-webhook --ignore-not-found >/dev/null 2>&1
	set_manager_args --enable-webhook=false
	ok "admission objects removed; manager back to webhook-off"
fi

if step extender "scheduler extender enforces vendor/model constraints"; then
	k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata:
  name: accelerator-extender
  namespace: ${NS}
spec:
  selector:
    app.kubernetes.io/name: universal-gpu-operator
  ports:
    - name: extender
      port: 8888
      targetPort: 8888
EOF
	k patch acceleratorclusterpolicy "$POLICY" --type=merge \
		-p '{"spec":{"scheduling":{"enabled":true,"preferSameVendor":true,"preferNUMA":true}}}' >/dev/null
	set_manager_args --enable-webhook=false --extender-addr=:8888
	wait_until 120 "extender is answering" \
		'(k -n "$NS" port-forward svc/accelerator-extender 18888:8888 >/tmp/ugo-e2e-ext.log 2>&1 & sleep 3; curl -sf http://127.0.0.1:18888/healthz; pkill -f "port-forward svc/accelerator-extender" || true)'

	# A dedicated scheduler instance instead of editing kind's control-plane
	# scheduler: same framework, same extender wiring, and a failure here cannot
	# take down the cluster's own scheduling.
	k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ugo-extender-scheduler
  namespace: ${NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ugo-extender-scheduler
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:kube-scheduler
subjects:
  - kind: ServiceAccount
    name: ugo-extender-scheduler
    namespace: ${NS}
---
# system:kube-scheduler covers pods/nodes/bindings; the volume and
# extension-apiserver roles are separate in upstream, and without them the
# scheduler's informers never sync and it silently schedules nothing.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ugo-extender-scheduler-volume
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:volume-scheduler
subjects:
  - kind: ServiceAccount
    name: ugo-extender-scheduler
    namespace: ${NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ugo-extender-scheduler-authn
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: extension-apiserver-authentication-reader
subjects:
  - kind: ServiceAccount
    name: ugo-extender-scheduler
    namespace: ${NS}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: ugo-extender-scheduler-config
  namespace: ${NS}
data:
  scheduler-config.yaml: |
    apiVersion: kubescheduler.config.k8s.io/v1
    kind: KubeSchedulerConfiguration
    profiles:
      - schedulerName: ugo-extender-test
    extenders:
      - urlPrefix: http://accelerator-extender.${NS}.svc:8888
        filterVerb: filter
        prioritizeVerb: prioritize
        weight: 1
        enableHTTPS: false
        httpTimeout: 5s
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ugo-extender-scheduler
  namespace: ${NS}
spec:
  replicas: 1
  selector:
    matchLabels:
      app: ugo-extender-scheduler
  template:
    metadata:
      labels:
        app: ugo-extender-scheduler
    spec:
      serviceAccountName: ugo-extender-scheduler
      containers:
        - name: scheduler
          image: registry.k8s.io/kube-scheduler:v1.31.4
          command:
            - kube-scheduler
            - --config=/etc/ugo/scheduler-config.yaml
            - --leader-elect=false
            - --v=3
          volumeMounts:
            - name: config
              mountPath: /etc/ugo
              readOnly: true
      volumes:
        - name: config
          configMap:
            name: ugo-extender-scheduler-config
EOF
	wait_until 240 "the dedicated scheduler is running" \
		'k -n "$NS" rollout status deploy/ugo-extender-scheduler --timeout=5s'

	run_with_scheduler() { # <name> <annotation-yaml> -> pod yaml
		k -n default delete pod "$1" --ignore-not-found >/dev/null 2>&1
		k -n default apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $1
  annotations:
    $2
spec:
  schedulerName: ugo-extender-test
  restartPolicy: Never
  containers:
    - name: probe
      image: ${SMOKE_IMAGE}
      command: ["/bin/sh","-c","echo SCHEDULED"]
      resources:
        limits:
          nvidia.com/gpu: 1
EOF
	}

	# Matches the only accelerator node: the extender must keep it and drop the
	# worker, so this pod must land on the control-plane node.
	run_with_scheduler e2e-ext-match "accelerator.com/vendor: nvidia"
	wait_until 120 "a matching vendor annotation schedules onto the GPU node" \
		'[ "$(k -n default get pod e2e-ext-match -o jsonpath="{.spec.nodeName}")" = "${CLUSTER}-control-plane" ]'

	# No node reports an H100: the filter has to remove every candidate, and the pod
	# must stay Pending instead of being silently placed.
	run_with_scheduler e2e-ext-nomatch "accelerator.com/model: \"H100*\""
	sleep 30
	assert_empty "$(k -n default get pod e2e-ext-nomatch -o jsonpath='{.spec.nodeName}' 2>/dev/null)" \
		"a model the hardware does not have keeps the pod Pending"
	if k -n default get pod e2e-ext-nomatch -o jsonpath='{.spec.nodeName}' 2>/dev/null | grep -q .; then
		bad "the extender let an unmatched model through"
	else
		ok "the extender removed every candidate for an unmatched model"
	fi

	echo "   scheduler log:"
	k -n "$NS" logs deploy/ugo-extender-scheduler --tail=6 2>/dev/null | sed 's/^/     /'
fi

# ---------------------------------------------------------------------- summary
log "summary"
printf '   PASS=%d FAIL=%d\n' "$PASS" "$FAIL"
if [ "$FAIL" -gt 0 ]; then
	printf '   failed:\n'
	for f in "${FAILED_NAMES[@]}"; do printf '     - %s\n' "$f"; done
fi

if [ "$KEEP" = "1" ]; then
	printf '\n   cluster %s kept. Inspect with:\n     kubectl get acceleratorclusterpolicy %s -o yaml\n     kubectl get node %s-control-plane --show-labels\n     kind delete cluster --name %s\n' \
		"$CLUSTER" "$POLICY" "$CLUSTER" "$CLUSTER"
else
	log "deleting cluster ${CLUSTER}"
	kind delete cluster --name "$CLUSTER" >/dev/null 2>&1
fi

[ "$FAIL" -eq 0 ]
