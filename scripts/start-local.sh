#!/bin/sh
# Starts the whole product on this machine. The first run creates random secrets in
# docker/local.settings, which git ignores. Extra arguments go to "docker compose up".
set -eu
cd "$(dirname "$0")/../docker"
settings=local.settings
if [ ! -f "$settings" ]; then
  secret() { openssl rand -hex 24; }
  (
    umask 077
    {
      for name in DB_PASSWORD REDIS_PASSWORD S3_PASSWORD JWT_SECRET_KEY ENCRYPTION_KEY \
                  WORKER_SHARED_SECRET PERSON_HASH_KEY POLICYD_TOKEN; do
        echo "$name=$(secret)"
      done
      echo "ADMIN_EMAIL=admin@example.com"
      echo "ADMIN_PASSWORD=Aa1$(secret)"
    } > "$settings"
  )
  echo "Created docker/$settings. The password of the user \"admin\" is ADMIN_PASSWORD in that file."
fi
docker compose --env-file "$settings" up --build -d "$@"
echo "Console: http://localhost:${CONSOLE_PORT:-8088}"
