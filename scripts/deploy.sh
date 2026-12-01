#!/usr/bin/env bash
# Build the Linux/amd64 plugin, install it on the CPA server from .env,
# restart CPA and check that the new library loaded.
set -euo pipefail
cd "$(dirname "$0")/.."
set -a; . ./.env; set +a

id=cpa-codex-candy-eval
service=${CPA_REMOTE_SERVICE:-cli-proxy-api}
version=$(sed -n 's/^[[:space:]]*pluginVersion[[:space:]]*= "\(.*\)"/\1/p' internal/plugin/plugin.go)
target=$id-v$version.so
backups=${CPA_REMOTE_PLUGIN_DIR%/plugins/*}/plugin-backups
stamp=$(date -u +%Y%m%d-%H%M%S)

artifact=${CPA_PLUGIN_ARTIFACT:-dist/$id.so}
if [ -z "${CPA_PLUGIN_ARTIFACT:-}" ]; then
  echo "==> Building $target"
  mkdir -p dist
  GOOS=linux GOARCH=amd64 CGO_ENABLED=1 CC='zig cc -target x86_64-linux-gnu.2.17' \
    go build -trimpath -ldflags='-s -w' -tags cshared -buildmode=c-shared -o "$artifact" "./cmd/$id"
fi
file "$artifact" | grep -q 'ELF 64-bit.*x86-64' || { echo 'Expected a Linux/amd64 ELF shared library.' >&2; exit 1; }
sum=$(sha256sum "$artifact" | cut -d' ' -f1)
echo "sha256 $sum"
ssh_options=()
if [ -n "${CPA_SSH_CONFIG:-}" ]; then ssh_options+=(-F "$CPA_SSH_CONFIG"); fi
scp_options=("${ssh_options[@]}")
if [ -n "${CPA_SSH_PORT:-}" ]; then
  ssh_options+=(-p "$CPA_SSH_PORT")
  scp_options+=(-P "$CPA_SSH_PORT")
fi

echo "==> Installing on the CPA server"
scp "${scp_options[@]}" -q "$artifact" "$CPA_SSH_HOST:$CPA_REMOTE_PLUGIN_DIR/.$id.upload"
ssh "${ssh_options[@]}" "$CPA_SSH_HOST" bash -s -- "$CPA_REMOTE_PLUGIN_DIR" "$backups" "$id" "$target" "$sum" "$stamp" "$CPA_REMOTE_COMPOSE_FILE" "$service" "${CPA_REMOTE_RECREATE:-0}" <<'EOF'
set -euo pipefail
dir=$1 backups=$2 id=$3 target=$4 sum=$5 stamp=$6 compose=$7 service=$8 recreate=$9
echo "$sum  $dir/.$id.upload" | sha256sum -c --quiet -
# Pin updates remain an explicit pre-deployment step, before replacing a library.
mkdir -p "$backups"
for file in "$dir/$id"-v*.so; do
  [ -e "$file" ] || continue
  mv "$file" "$backups/${file##*/}.$stamp"
  echo "backup plugin-backups/${file##*/}.$stamp"
done
mv "$dir/.$id.upload" "$dir/$target"
if [ "$recreate" = 1 ]; then
  docker compose -f "$compose" up -d --no-deps "$service"
else
  docker compose -f "$compose" restart "$service"
fi
docker compose -f "$compose" ps "$service"
EOF

echo "==> Checking plugin status"
curl -fsS --retry 20 --retry-delay 2 --retry-all-errors -H "Authorization: Bearer $CPA_MANAGEMENT_PASSWORD" "$CPA_BASE_URL/v0/management/plugins" |
  "${CPA_PYTHON:-python3}" -c 'import json,sys; matches=[p for p in json.load(sys.stdin).get("plugins",[]) if p.get("id")==sys.argv[1] and p.get("registered") and p.get("effective_enabled") and p.get("path", "").endswith("/"+sys.argv[2])]; print(json.dumps([{k:p.get(k) for k in ("path","registered","effective_enabled")} for p in matches])); sys.exit(0 if matches else 1)' "$id" "$target" ||
  { echo "$target did not load; check the store.version pin or restore the backup above." >&2; exit 1; }
