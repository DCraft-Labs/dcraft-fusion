#!/usr/bin/env bash
# Makes the secret that the product needs, in your cluster. Run it once, before the installation.
#
#   ./secret.sh <namespace> <release name>
#
# It asks for the address of your PostgreSQL database and makes every other value itself. Nothing is shown.
# An existing secret is never changed: a new ENCRYPTION_KEY would make saved passwords unreadable.
set -euo pipefail

namespace=${1:-} release=${2:-} name=${SECRET_NAME:-dcraft-secrets}
if ! [[ $namespace =~ ^[a-z0-9-]+$ && $release =~ ^[a-z0-9-]+$ && $name =~ ^[a-z0-9-]+$ ]]; then
  echo "Usage: ./secret.sh <namespace> <release name>" >&2
  exit 2
fi
if ! kubectl get namespace "$namespace" >/dev/null; then
  echo "Make the namespace first: kubectl create namespace $namespace" >&2
  exit 1
fi
if [ -n "$(kubectl get secret "$name" -n "$namespace" --ignore-not-found -o name)" ]; then
  echo "The secret $name is there already. It was not changed." >&2
  exit 1
fi

if [ -z "${DATABASE_URL:-}" ]; then
  read -rsp "Address of the database (postgresql://user:password@host:5432/database): " DATABASE_URL
  echo >&2
fi
if ! [[ $DATABASE_URL =~ ^postgresql://[^[:space:]]+$ ]]; then
  echo "The address must start with postgresql:// and have no spaces." >&2
  exit 1
fi

random() { openssl rand -hex 24; }
redis=$(random)
# Through standard input, so that no value is in the list of running programs.
kubectl create secret generic "$name" -n "$namespace" --from-env-file=/dev/stdin <<END
DATABASE_URL=$DATABASE_URL
REDIS_PASSWORD=$redis
REDIS_URL=redis://:$redis@$release-redis-master.$namespace.svc.cluster.local:6379/0
JWT_SECRET_KEY=$(random)
ENCRYPTION_KEY=$(random)
WORKER_SHARED_SECRET=$(random)
PERSON_HASH_KEY=$(random)
POLICYD_TOKEN=$(random)
ADMIN_PASSWORD=$(random)
END
cat >&2 <<END
Keep a copy of ENCRYPTION_KEY and PERSON_HASH_KEY in a safe place. The administrator's password:
  kubectl get secret $name -n $namespace -o jsonpath='{.data.ADMIN_PASSWORD}' | base64 -d
END
