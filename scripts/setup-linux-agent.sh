#!/usr/bin/env bash
# Build this checkout locally and install one private, user-owned Linux agent.
# No sudo, global unit, key transfer, persistent tunnel or automatic upgrades.
set -euo pipefail
umask 077

usage() {
  cat <<'HELP'
Usage: bash scripts/setup-linux-agent.sh --check|--install --host HOST --user USER
         [--ssh-port 22] [--port 7788] [--identity FILE] [--known-hosts FILE]
         [--directory NEW_ABSOLUTE_PATH]

  --check    Check local tools, the SSH connection and host prerequisites.
  --install  Repeat those checks, build from this checkout, install and start
             a transient systemd user service bound to 127.0.0.1 on the host.

Verify the host key before connecting. Run as a regular user. The default
destination is $HOME/.coder-agent-PORT on the host. Existing paths are never
replaced. Running after logout depends on the user's systemd configuration.
HELP
}
fail() { printf 'Coder setup: %s\n' "$*" >&2; exit 1; }

host='' user='' mode='' identity='' known='' directory=''
port=7788 ssh_port=22
while [ "$#" -gt 0 ]; do
  case "$1" in
    -h|--help) usage; exit 0 ;;
    --install|--check)
      [ -z "$mode" ] || fail 'Choose one of --check or --install.'
      mode=$1; shift; continue ;;
    --host|--user|--port|--ssh-port|--identity|--known-hosts|--directory)
      [ "$#" -ge 2 ] && [ -n "$2" ] || fail "Missing value for $1." ;;
    *) fail "Unknown option $1." ;;
  esac
  case "$1" in
    --host) host=$2 ;;
    --user) user=$2 ;;
    --ssh-port) ssh_port=$2 ;;
    --port) port=$2 ;;
    --identity) identity=$2 ;;
    --known-hosts) known=$2 ;;
    --directory) directory=$2 ;;
  esac
  shift 2
done
[ -n "$mode" ] || { usage >&2; exit 2; }
export LC_ALL=C
[[ "$user" =~ ^[A-Za-z_][A-Za-z0-9_.-]{0,63}$ ]] || fail 'Invalid SSH user.'
[ "$user" != root ] || fail 'Use a regular account.'
[[ "$host" =~ ^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$ || "$host" =~ ^[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]+$ ]] || fail 'Use a host name or IP address.'
for number in "$port" "$ssh_port"; do
  [[ "$number" =~ ^[1-9][0-9]{0,4}$ ]] && (( number <= 65535 )) || fail 'Invalid port.'
done
(( port >= 1024 )) || fail 'Choose an unprivileged Coder port (1024-65535).'
if [ -n "$directory" ]; then
  [[ "$directory" =~ ^/[A-Za-z0-9._/-]+$ && "$directory/" != */../* && "$directory/" != */./* ]] || fail 'Use a new absolute directory without spaces or dot segments.'
fi

root=$(cd "$(dirname "$0")/.." && pwd -P)
cd "$root"
[ -f go.mod ] && [ -d cmd/coder ] || fail 'Start from a Coder source checkout.'
for tool in go ssh; do command -v "$tool" >/dev/null || fail "Install $tool locally first."; done
go version
if command -v shasum >/dev/null; then
  checksum=(shasum -a 256)
elif command -v sha256sum >/dev/null; then
  checksum=(sha256sum)
else
  fail 'Install shasum or sha256sum locally first.'
fi
ssh_args=(-F /dev/null -a -x -T -o StrictHostKeyChecking=yes -o ConnectTimeout=12
  -o ClearAllForwardings=yes -o PermitLocalCommand=no -p "$ssh_port" -l "$user")
if [ -n "$identity" ]; then
  [ -r "$identity" ] || fail 'Cannot read the selected identity.'
  ssh_args+=(-o IdentitiesOnly=yes -i "$identity")
fi
if [ -n "$known" ]; then
  [[ "$known" =~ ^/[A-Za-z0-9._/-]+$ && -f "$known" ]] || fail 'Choose a verified known_hosts file with an absolute path.'
  ssh_args+=(-o "UserKnownHostsFile=$known")
fi
on_host() { ssh "${ssh_args[@]}" "$host" "$1"; }

# Only checked digits and a restricted path enter the remote shell. Repeat
# the checks in the receiving SSH session before creating the destination.
preflight_script() {
  cat <<'HOST'
set -eu
umask 077
[ -n "$dir" ] || dir="$HOME/.coder-agent-$port"
unit="coder-agent-$port"
problem() { printf 'Host: %s\n' "$*" >&2; exit 1; }
[ "$(id -u)" != 0 ] || problem 'Use a regular account.'
case "$(uname -sm)" in
  'Linux x86_64') arch=amd64 ;;
  'Linux aarch64'|'Linux arm64') arch=arm64 ;;
  *) problem 'Use x86-64 or ARM64 Linux, or follow the manual guide.' ;;
esac
for tool in git bwrap systemctl systemd-run sha256sum ss curl; do
  command -v "$tool" >/dev/null || problem "Missing $tool. Check the manual setup guide."
done
systemctl --user show --property=Version --value >/dev/null || problem 'A systemd user manager is required.'
[ ! -e "$dir" ] && [ ! -L "$dir" ] || problem "Destination already exists: $dir. Inspect the existing service or choose a new location."
[ -d "${dir%/*}" ] && [ -w "${dir%/*}" ] || problem 'The destination parent must exist and be writable.'
sockets=$(ss -H -lnt "sport = :$port") || problem 'Unable to check the service port.'
[ -z "$sockets" ] || problem "Port $port is in use. Connect to the existing service or choose another port."
if systemctl --user is-active --quiet "$unit.service"; then problem "Unit $unit is already running."; fi
HOST
}
preflight="port=$port; dir='$directory'
$(preflight_script)"
printf 'Checking %s@%s on SSH port %s...\n' "$user" "$host" "$ssh_port"
arch=$(on_host "$preflight
printf '%s' \"\$arch\"" </dev/null)
case "$arch" in arm64|amd64) ;; *) fail 'Unexpected host response. Check SSH login output.' ;; esac
printf 'Host tools available for linux/%s. No model call or sandbox execution was tested.\n' "$arch"
[ "$mode" = --install ] || exit 0
build=$(mktemp -d "${TMPDIR:-/tmp}/coder-agent-build.XXXXXXXX")
trap 'rm -f "$build/coder"; rmdir "$build"' EXIT
printf 'Building Coder from %s...\n' "$root"
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags='-s -w' -o "$build/coder" ./cmd/coder
sha=$("${checksum[@]}" "$build/coder")
sha=${sha%% *}
[[ "$sha" =~ ^[a-f0-9]{64}$ ]] || fail 'Unable to verify the build.'

# The only bytes sent on standard input are the executable. The receiver uses
# mkdir as the exclusive claim. Interrupted uploads leave no half-ready agent.
receive_script() {
  cat <<'HOST'
[ "$arch" = "$expected_arch" ] || problem 'Host architecture changed.'
mkdir "$dir" || problem 'Could not create an exclusive destination.'
trap 'rm -f "$dir/coder.upload"; rmdir "$dir" 2>/dev/null || :' EXIT
cat > "$dir/coder.upload"
actual=$(sha256sum < "$dir/coder.upload")
[ "${actual%% *}" = "$expected_sha" ] || problem 'Incomplete upload. No service started.'
chmod 700 "$dir/coder.upload"
mv "$dir/coder.upload" "$dir/coder"
trap - EXIT
# A stopped user unit can be started manually without uploading again.
cat > "$dir/start" <<'START'
#!/bin/sh
set -eu
umask 077
cd "$(dirname "$0")"
dir=$(pwd -P)
port=$(cat port)
case "$port" in *[!0-9]*|'') exit 1 ;; esac
exec systemd-run --user --collect --unit="coder-agent-$port" --property=Type=exec \
  --property=UMask=0077 --working-directory="$dir" --setenv="CODER_HOME=$dir/state" \
  --setenv="THREADS3_CONFIG_DIR=$dir/config" "$dir/coder" serve \
  --addr "127.0.0.1:$port" --workers 1 --approve-mode ask --issue-poll-interval 0
START
printf '%s\n' "$port" > "$dir/port"
chmod 700 "$dir/start"
printf 'Verified SHA-256 %s\nInstalled in %s\n' "$expected_sha" "$dir"
printf 'Start after a stop: %s/start\nCheck: systemctl --user status %s\nStop: systemctl --user stop %s\n' "$dir" "$unit" "$unit"
"$dir/start" || problem 'Installed. Startup failed. Inspect the user service before retrying.'
tries=0
while [ "$tries" -lt 30 ]; do
  if [ -s "$dir/state/threads3/sessions/service/operator-token" ] &&
     curl --noproxy '*' --silent --fail --max-time 2 --output /dev/null "http://127.0.0.1:$port/coder/console/" &&
     systemctl --user is-active --quiet "$unit"; then
    printf 'Console ready on host loopback port %s.\n' "$port"
    printf 'Create a one-time code in your SSH session: CODER_HOME="%s/state" "%s/coder" pair-device --port %s\n' "$dir" "$dir" "$port"
    printf 'Keep SSH connected until you have checked service lifetime and model access on this host.\n'
    exit 0
  fi
  tries=$((tries + 1))
  sleep 1
done
problem "Installed, but startup is unconfirmed. Check systemctl --user status $unit."
HOST
}
receive=$(receive_script)
on_host "$preflight
expected_arch=$arch
expected_sha=$sha
$receive" < "$build/coder"
