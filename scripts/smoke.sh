#!/bin/sh
set -eu

check_response() {
    method=$1
    route=$2
    expected=$3
    response=$(curl --noproxy '*' -sS --max-time 4 -X "$method" -o /dev/null \
        -w '%{http_code} %{content_type}' "http://$addr/$route")
    printf '%s %s /%s HTTP %s\n' "$service" "$method" "$route" "$response"
    [ "$response" = "$expected application/json" ]
}

for service in shop mock; do
    addr=$(docker compose port "$service" 8080)
    case "$addr" in
        127.0.0.1:*) ;;
        *) echo "Проверьте публикацию порта $service" >&2; exit 1 ;;
    esac
    check_response GET healthz 200
    check_response GET readyz 200
    check_response GET unknown 404
    check_response POST readyz 405
done
