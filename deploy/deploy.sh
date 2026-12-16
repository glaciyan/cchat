#!/usr/bin/env bash
# Updates the cchat server, and puts the client programs there for install.sh to fetch.
#
#   deploy/deploy.sh SSH-HOST
#
# The host needs python3 and a running server, set up with deploy/cchat.service.
#
# It builds what is checked out, which must be the same as origin/main. The new server is
# first tried on a copy of the database. If the real one then doesn't answer, the
# previous version comes back.
set -euo pipefail
cd "$(dirname "$0")/.."
host=${1:?usage: deploy/deploy.sh SSH-HOST}

git fetch -q origin main
if [ -n "$(git status --porcelain)" ] || [ "$(git rev-parse HEAD)" != "$(git rev-parse origin/main)" ]; then
	echo "Check out origin/main without local changes first." >&2
	exit 1
fi
commit=$(git rev-parse --short HEAD)
case $(ssh -n "$host" uname -sm) in
"Linux x86_64") server=(GOARCH=amd64) ;;
"Linux aarch64") server=(GOARCH=arm64) ;;
"Linux armv7l") server=(GOARCH=arm GOARM=7) ;;
*) echo "Can't reach $host, or don't know how to build for it." >&2; exit 1 ;;
esac
go vet ./... && go test ./...

build() { env CGO_ENABLED=0 GOOS=linux "${@:2}" go build -trimpath -ldflags '-s -w' -o "$out/$1" .; }
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
build cchat-server "${server[@]}"
build cchat-linux-amd64 GOARCH=amd64
build cchat-linux-arm64 GOARCH=arm64
cp deploy/install.sh "$out/"
echo "$commit" > "$out/COMMIT"
(cd "$out" && sha256sum cchat-* install.sh COMMIT > SHA256SUMS)

echo "Copying $commit to $host"
ssh "$host" 'umask 077; rm -rf ~/.local/share/cchat/dist.new; mkdir -p ~/.local/share/cchat/dist.new'
scp -q "$out"/* "$host:.local/share/cchat/dist.new/"
ssh "$host" 'bash -s' <<'REMOTE'
set -euo pipefail
umask 077
data=~/.local/share/cchat bin=~/.local/bin/cchat
cd "$data/dist.new"
sha256sum --quiet -c SHA256SUMS
if [ ! -f ~/.config/systemd/user/cchat.service ]; then
	echo "There is no cchat.service here yet, see deploy/cchat.service." >&2
	exit 1
fi

# Without a token every answer is 401, which is enough to know that it serves requests.
answers() {
	python3 - "$1" <<'PY'
import sys, time, urllib.error, urllib.request
for _ in range(20):
    try:
        urllib.request.urlopen(urllib.request.Request("http://" + sys.argv[1] + "/v1/list", b"{}"), timeout=3)
    except urllib.error.HTTPError as e:
        sys.exit(e.code != 401)
    except OSError:
        time.sleep(0.5)
sys.exit(1)
PY
}

backup=$data/backup-$(date +%Y%m%d-%H%M%S).db
python3 - "$data/cchat.db" "$backup" <<'PY'
import sqlite3, sys
new = sqlite3.connect(sys.argv[2])
sqlite3.connect(sys.argv[1]).backup(new)
assert new.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
PY
echo "Database saved as $backup"

trial=$(mktemp -d) pid=
trap '[ -z "$pid" ] || kill "$pid" 2>/dev/null || true; rm -rf "$trial"' EXIT
cp "$backup" "$trial/db"
echo trial > "$trial/token"
chmod 700 cchat-server
./cchat-server serve --addr 127.0.0.1:17420 --db "$trial/db" --token-file "$trial/token" 2> "$trial/log" &
pid=$!
if ! answers 127.0.0.1:17420 || ! kill -0 "$pid"; then
	echo "The new server fails on a copy of the database. Nothing was changed." >&2
	cat "$trial/log" >&2
	exit 1
fi
kill "$pid"; wait "$pid" || true; pid=

addr=$(sed -n 's/^ExecStart=.*--addr \([^ ]*\).*/\1/p' ~/.config/systemd/user/cchat.service)
cp -p "$bin" "$bin.previous"
cp cchat-server "$bin.new" && mv "$bin.new" "$bin" # it is running, so don't write into it
if ! systemctl --user restart cchat || ! answers "$addr"; then
	echo "The new server does not answer, going back to the previous one." >&2
	mv "$bin.previous" "$bin"
	systemctl --user restart cchat
	exit 1
fi
rm -rf "$data/dist" && mv "$data/dist.new" "$data/dist"
ls -1t "$data"/backup-2*-[0-9]*.db | grep -E '/backup-[0-9]{8}-[0-9]{6}\.db$' | tail -n +6 | xargs -r rm -- # keep five
echo "The server runs $(cat "$data/dist/COMMIT")."
REMOTE
echo "Now on each machine: ssh $host cat .local/share/cchat/dist/install.sh | bash -s $host"
