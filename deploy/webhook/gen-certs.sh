#!/usr/bin/env sh
# Generate a webhook serving certificate and patch caBundle — for clusters without
# cert-manager.
#
# Usage:
#   ./deploy/webhook/gen-certs.sh                # writes ./tls.crt ./tls.key, prints the patch command
#   NAMESPACE=accelerator-system ./deploy/webhook/gen-certs.sh
#
# Why openssl and not cfssl/kubeadm helpers: openssl is present on every offline
# build host and needs no download. The SAN matters more than the key size — a
# cert without the Service DNS name produces
# "x509: certificate is valid for <other name>, not accelerator-webhook...",
# which looks like a TLS problem but is a naming problem.
set -eu

NAMESPACE=${NAMESPACE:-accelerator-system}
SERVICE=${SERVICE:-accelerator-webhook}
DAYS=${DAYS:-825}
OUT=${OUT:-.}

command -v openssl >/dev/null 2>&1 || { echo "openssl not found" >&2; exit 1; }

cat > "${OUT}/openssl.cnf" <<EOF
[req]
distinguished_name = dn
x509_extensions    = v3_req
prompt             = no
[dn]
CN = ${SERVICE}.${NAMESPACE}.svc
[v3_req]
basicConstraints = CA:FALSE
keyUsage         = digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName   = @alt
[alt]
DNS.1 = ${SERVICE}
DNS.2 = ${SERVICE}.${NAMESPACE}
DNS.3 = ${SERVICE}.${NAMESPACE}.svc
DNS.4 = ${SERVICE}.${NAMESPACE}.svc.cluster.local
EOF

openssl req -x509 -nodes -newkey rsa:2048 \
  -keyout "${OUT}/tls.key" -out "${OUT}/tls.crt" \
  -days "${DAYS}" -config "${OUT}/openssl.cnf"

echo "wrote ${OUT}/tls.key and ${OUT}/tls.crt"

# Secret first: the Deployment mounts it, so creating it after the rollout just
# leaves pods in ContainerCreating with a confusing "secret not found".
kubectl -n "${NAMESPACE}" create secret tls accelerator-webhook-cert \
  --cert="${OUT}/tls.crt" --key="${OUT}/tls.key" \
  --dry-run=client -o yaml | kubectl apply -f -

CA_B64=$(base64 < "${OUT}/tls.crt" | tr -d '\n')

cat <<EOF

Next: put this CA into the webhook configuration (or re-apply
deploy/webhook/webhook.yaml with caBundle replaced by it):

  CA_B64='${CA_B64}'
  kubectl get mutatingwebhookconfiguration accelerator-pod-rewrite -o json \\
    | jq --arg ca "\$CA_B64" '.webhooks[0].clientConfig.caBundle = \$ca' \\
    | kubectl apply -f -

Self-signed means this cert is its own CA; rotating it requires repeating the
patch above. If that is unacceptable, use deploy/webhook/cert-manager.yaml.
EOF
