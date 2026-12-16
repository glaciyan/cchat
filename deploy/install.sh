#!/usr/bin/env bash
# Installs or updates cchat on this machine: the program, its helper and the Claude plugin.
# The program comes from the server, where deploy.sh put it, so no Go is needed here.
#
#   ssh HOST cat .local/share/cchat/dist/install.sh | bash -s HOST
set -euo pipefail

main() { # a function, so that bash has read everything before ssh can touch stdin
	local host=${1:?the SSH host is missing: bash -s HOST} bin=~/.local/bin/cchat file tmp
	case $(uname -sm) in
	"Linux x86_64") file=cchat-linux-amd64 ;;
	"Linux aarch64") file=cchat-linux-arm64 ;;
	*) echo "There is no cchat program for $(uname -sm)." >&2; exit 1 ;;
	esac

	tmp=$(mktemp -d)
	# shellcheck disable=SC2064 # tmp is local, so it has to be filled in now
	trap "rm -rf '$tmp'" EXIT
	local from=$host:.local/share/cchat/dist
	scp -q "$from/$file" "$from/COMMIT" "$from/SHA256SUMS" "$tmp/" </dev/null
	(cd "$tmp" && sha256sum --quiet --ignore-missing -c SHA256SUMS)
	chmod 755 "$tmp/$file"

	mkdir -p "${bin%/*}"
	if cmp -s "$tmp/$file" "$bin"; then
		echo "cchat $(cat "$tmp/COMMIT") is installed already."
	else
		[ ! -f "$bin" ] || cp -p "$bin" "$bin.previous"
		cp "$tmp/$file" "$bin.new" && mv "$bin.new" "$bin" # the helper is running it, so don't write into it
		"$bin" helper stop 2>/dev/null || true             # the next use starts the new one
		echo "Installed cchat $(cat "$tmp/COMMIT") as $bin"
	fi

	if command -v claude >/dev/null; then
		local dir
		for dir in ~/.claude ~/.claude[0-9]*; do
			[ ! -d "$dir" ] || plugin "$dir" </dev/null
		done
	else
		echo "Claude Code is not on PATH, so the plugin was left out."
	fi

	[ "$(command -v cchat)" = "$bin" ] || echo "NOTE: put ${bin%/*} on PATH, before any other cchat."
	local config=${XDG_CONFIG_HOME:-$HOME/.config}/cchat/config.json
	[ -f "$config" ] || echo "NOTE: $config is missing, and cchat is off without it. The README says what goes in."
}

# plugin installs or updates the plugin in one Claude config directory.
plugin() {
	local claude=(env "CLAUDE_CONFIG_DIR=$1" claude)
	# Naming the default directory makes Claude create a second .claude.json inside it.
	[ "$1" != ~/.claude ] || claude=(env -u CLAUDE_CONFIG_DIR claude)
	if grep -qs '"cchat@cchat"' "$1/plugins/installed_plugins.json"; then
		"${claude[@]}" plugin marketplace update cchat >/dev/null
		"${claude[@]}" plugin update cchat@cchat | tail -1
	else
		"${claude[@]}" plugin marketplace add glaciyan/cchat >/dev/null
		"${claude[@]}" plugin install cchat@cchat | tail -1
	fi
}

main "$@"
