#!/usr/bin/env bash
set -euo pipefail
umask 077

[[ "$(id -u)" == 0 ]] || { echo '请用 sudo bash install.sh 运行' >&2; exit 1; }
mode=${1:-docker}
case "$mode" in
  docker|systemd) ;;
  *) echo '用法: install.sh [docker|systemd] [vX.Y.Z]' >&2; exit 1 ;;
esac
for program in curl python3 sha256sum systemctl; do
  command -v "$program" >/dev/null || { echo "缺少 $program" >&2; exit 1; }
done

fetch() {
  curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 --max-time 120 "$@"
}
repo=InternetBugs/colab-console
version=${2:-}
if [[ -z "$version" ]]; then
  version=$(fetch "https://api.github.com/repos/$repo/releases/latest" |
    python3 -I -c 'import json, sys; print(json.load(sys.stdin)["tag_name"])')
fi
[[ "$version" =~ ^v(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$ ]] ||
  { echo '只接受 vX.Y.Z 正式版本' >&2; exit 1; }

work=$(mktemp -d /tmp/colab-console.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
base="https://github.com/$repo/releases/download/$version"
fetch "$base/SHA256SUMS" -o "$work/SHA256SUMS"
fetch "$base/manager.py" -o "$work/manager.py"
(
  cd "$work"
  grep -E '^[0-9a-f]{64}  manager\.py$' SHA256SUMS | sha256sum --check --strict -
)
python3 -I "$work/manager.py" install "$mode" "$version"
