#!/usr/bin/env bash
set -euo pipefail

usage() {
	cat <<USAGE
usage: $0 [-i image] [-r pattern]

Runs the MySQL integration tests against a throwaway server in Docker.

  -i image    mysql or mariadb image (default: mysql:8)
  -r pattern  go test -run pattern (default: MySQLIntegration)
USAGE
}

image="mysql:8"
pattern="MySQLIntegration"
while getopts "i:r:h" opt; do
	case "$opt" in
	i) image="$OPTARG" ;;
	r) pattern="$OPTARG" ;;
	h) usage; exit 0 ;;
	*) usage >&2; exit 2 ;;
	esac
done

name="cellar-mysql-it-$$"
trap 'docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

# the binary log would refuse the test's function without SUPER or this flag
docker run -d --rm --name "$name" \
	-e MYSQL_ROOT_PASSWORD=cellar -e MARIADB_ROOT_PASSWORD=cellar \
	-p 127.0.0.1::3306 "$image" --log-bin-trust-function-creators=1 >/dev/null

port="$(docker port "$name" 3306/tcp | head -1 | sed 's/.*://')"
ready=""
for _ in $(seq 1 180); do
	# tcp, not the socket: the init-time server listens on the socket only and is then replaced
	if docker exec "$name" sh -c 'mysqladmin ping -h 127.0.0.1 -uroot -pcellar --silent >/dev/null 2>&1 || mariadb-admin ping -h 127.0.0.1 -uroot -pcellar --silent >/dev/null 2>&1'; then
		ready=1
		break
	fi
	sleep 0.5
done
if [ -z "$ready" ]; then
	echo "mysql did not come up" >&2
	docker logs "$name" >&2 || true
	exit 1
fi

cd "$(dirname "$0")/.."
CELLAR_MYSQL_URL="mysql://root:cellar@127.0.0.1:${port}/" \
	go test ./drivers -run "$pattern" -count=1
