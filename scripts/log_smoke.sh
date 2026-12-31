#!/bin/sh
set -eu

usage() {
    echo "usage: $0 ANVIL_BINARY | --read-only API_URL SITE_URL DIRECTORY_URL SIDECAR_URL" >&2
    exit 2
}
marker="anvil-log-smoke-$(date +%s)-$$"
request() {
    url=$1
    shift
    case "$url" in *\?*) sep='&' ;; *) sep='?' ;; esac
    curl -q -sS --globoff --noproxy '*' --max-time 8 -o /dev/null -w '%{http_code}' \
        --proto '=http,https' --referer "https://client.invalid/$marker" "$@" -- "${url}${sep}probe=$marker"
}
if [ "${1-}" = --read-only ]; then
    [ "$#" -eq 5 ] || usage
    shift
    for url do
        case "$url" in
            *\#*) usage ;;
            http://*|https://*) ;;
            *) usage ;;
        esac
        authority=${url#*://}
        case "${authority%%[/?]*}" in ''|*@*) usage ;; esac
    done
    echo "Read-only log marker $marker"
    for label in API site directory sidecar; do
        status=$(request "$1")
        printf '%s HTTP %s\n' "$label" "$status"
        shift
    done
    exit
fi
[ "$#" -eq 1 ] && [ -x "$1" ] || usage
case "$1" in */*) binary=$1 ;; *) binary=./$1 ;; esac
: "${TMPDIR:?set TMPDIR to a scratch filesystem outside /tmp}"
# Preserve trailing newlines until the path check.
scratch_root=$(CDPATH='' cd -P -- "$TMPDIR" && printf '%s.' "$PWD")
scratch_root=${scratch_root%.}
case "$scratch_root" in /tmp|/tmp/*) usage ;; esac
case "$scratch_root" in
    *"'"*|*\\*|*[[:cntrl:]]*)
        echo 'Log smoke requires a scratch path without single quotes, backslashes or control characters' >&2
        exit 2 ;;
esac
umask 077
scratch=$(mktemp -d "${scratch_root%/}/anvil-log-smoke.XXXXXX")
daemon= upstream=
cleanup() {
    for pid in $daemon $upstream; do kill "$pid" 2>/dev/null || :; done
    for pid in $daemon $upstream; do wait "$pid" 2>/dev/null || :; done
    rm -rf -- "$scratch"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
ports=$(python3 -c 'import socket; s=[socket.socket() for _ in range(4)]; [x.bind(("127.0.0.1",0)) for x in s]; print(*(x.getsockname()[1] for x in s))')
read -r api tls redirect fake <<PORTS
$ports
PORTS
mkdir -p "$scratch/data/acme"
openssl req -new -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
    -subj /CN=api.invalid -addext 'subjectAltName=DNS:api.invalid,DNS:site.invalid' \
    -keyout "$scratch/key" -out "$scratch/cert" 2>"$scratch/openssl.log"
cat "$scratch/key" "$scratch/cert" >"$scratch/data/acme/api.invalid"
printf 'domain site.invalid\n' >"$scratch/sites.conf"
printf '[{"name":"smoke","auth":"none","health_interval_secs":1,"upstream":"http://127.0.0.1:%s"}]\n' "$fake" >"$scratch/data/sidecars.json"
python3 - "$fake" "$marker" >"$scratch/upstream.log" 2>&1 <<'PY' &
from http.server import BaseHTTPRequestHandler, HTTPServer
import sys

class Upstream(BaseHTTPRequestHandler):
    def do_GET(self):
        health = self.path == "/health"
        self.send_response(204 if health else 402 if sys.argv[2] in self.path else 400)
        self.end_headers()
        if not health:
            self.wfile.write(sys.argv[2].encode())

HTTPServer(("127.0.0.1", int(sys.argv[1])), Upstream).serve_forever()
PY
upstream=$!
cat >"$scratch/anvil.toml" <<TOML
node = { name = "log-smoke", data_dir = '$scratch/data', listen = "", api_listen = "127.0.0.1:$api" }
mesh = { closed = true }
net = { proxy_mode = "all", proxy = "socks5h://127.0.0.1:1" }
bsv = { nodes = ["127.0.0.1:1"], default_seeds = false, header_fallback_disabled = true }
arc = { enabled = false }
overlay = { enabled = false }

[gateway]
enabled = true
api_host = "api.invalid"
sites_file = '$scratch/sites.conf'
https_listen = "127.0.0.1:$tls"
http_listen = "127.0.0.1:$redirect"
acme_directory = "http://127.0.0.1:$fake/acme"
TOML
env -i PATH="$PATH" TMPDIR="$scratch" "$binary" -config "$scratch/anvil.toml" >"$scratch/stdout" 2>"$scratch/daemon.log" &
daemon=$!
probe() {
    label=$1 want=$2
    shift 2
    status=$(request "$@")
    printf '%s HTTP %s\n' "$label" "$status"
    [ "$status" = "$want" ]
}
api_url="http://127.0.0.1:$api"
tls_url="https://api.invalid:$tls"
set -- --resolve "api.invalid:$tls:127.0.0.1" --cacert "$scratch/cert"
probe API 200 "$api_url/status" --retry 5 --retry-connrefused --retry-max-time 15
probe site 404 "$tls_url/content/$marker" -H "Host: site.invalid" "$@"
curl -qfsS --noproxy '*' --max-time 8 "$api_url/stats" |
    python3 -c 'import json, sys; assert json.load(sys.stdin)["gateway"]["gateway_requests"] == 1'
probe directory 400 "$tls_url/content/$marker/$marker?seq=$marker" "$@"
probe sidecar 502 "$api_url/svc/smoke/$marker"
grep -Fq -- "GET /$marker?probe=$marker " "$scratch/upstream.log"
kill "$daemon"
wait "$daemon"
daemon=
if grep -Fq -- "$marker" "$scratch/stdout" "$scratch/daemon.log"; then
    echo 'Log smoke failed: request or upstream marker in daemon output' >&2
    exit 1
else
    [ "$?" -eq 1 ]
fi
echo 'Log smoke passed: no markers in stdout or daemon log (stderr)'
