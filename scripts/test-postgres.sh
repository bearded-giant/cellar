#!/usr/bin/env bash
set -euo pipefail

usage() {
	cat <<EOF
usage: $0 [-i image] [-r pattern]

Runs the Postgres integration tests against a throwaway server in Docker.

  -i image    Debian-based postgres image (default: postgres:17)
  -r pattern  go test -run pattern (default: Integration)
EOF
}

image="postgres:17"
pattern="Integration"
while getopts "i:r:h" opt; do
	case "$opt" in
	i) image="$OPTARG" ;;
	r) pattern="$OPTARG" ;;
	h) usage; exit 0 ;;
	*) usage >&2; exit 2 ;;
	esac
done

name="cellar-pg-it-$$"
init="$(mktemp -d)"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "${init:?}"' EXIT

# tls-only, so a connection that loses its sslmode fails instead of passing quietly
cat >"$init/hba.sh" <<'EOF'
cat > "$PGDATA/pg_hba.conf" <<HBA
local all all trust
hostssl all all all trust
hostnossl all all all reject
HBA
EOF
chmod 755 "$init"
chmod 644 "$init/hba.sh"

docker run -d --rm --name "$name" \
	-e POSTGRES_USER=cellar -e POSTGRES_DB=postgres -e POSTGRES_HOST_AUTH_METHOD=trust \
	-p 127.0.0.1::5432 -v "$init":/docker-entrypoint-initdb.d:ro \
	"$image" -c ssl=on \
	-c ssl_cert_file=/etc/ssl/certs/ssl-cert-snakeoil.pem \
	-c ssl_key_file=/etc/ssl/private/ssl-cert-snakeoil.key >/dev/null

ready=""
for _ in $(seq 1 120); do
	# tcp only answers once the init-time server has been replaced by the real one
	if docker exec "$name" pg_isready -q -h 127.0.0.1 -U cellar 2>/dev/null; then
		ready=1
		break
	fi
	sleep 0.5
done
if [ -z "$ready" ]; then
	echo "postgres did not come up" >&2
	docker logs "$name" >&2 || true
	exit 1
fi

port="$(docker port "$name" 5432/tcp | head -1 | sed 's/.*://')"
cd "$(dirname "$0")/.."
CELLAR_PG_URL="postgres://cellar@127.0.0.1:${port}/postgres?sslmode=require" \
	go test ./drivers ./helpers -run "$pattern" -count=1
