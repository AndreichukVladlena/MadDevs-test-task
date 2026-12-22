#!/bin/sh
set -eu

for service in shop mock; do
    addr=$(docker compose port "$service" 8080)
    case "$addr" in
        127.0.0.1:*) ;;
        *) echo "Проверьте публикацию порта $service" >&2; exit 1 ;;
    esac
    for path in healthz readyz; do
        status=$(curl --noproxy '*' -sS --max-time 4 -o /dev/null -w '%{http_code}' "http://$addr/$path")
        printf '%s /%s HTTP %s\n' "$service" "$path" "$status"
        [ "$status" = 200 ]
    done
done
