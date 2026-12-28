#!/bin/sh
# Downloads one Pane Cluster program, checks it against the SHA-256 that the
# release wrote here, and runs it:
#   install.sh hub            on the Pi
#   install.sh join CODE      on another computer
# The braces make the shell read the whole file before it runs any of it.
{
set -eu

fail() {
	echo "install: $*" >&2
	exit 1
}

main() {
	case "${1:-}" in
	hub) program=pane-cluster-hub && shift && set -- setup "$@" ;;
	join) program=pane-cluster ;;
	*) fail "use 'hub' on the Pi, or the 'join CODE' line that the hub printed" ;;
	esac
	case "$(uname -s)" in
	Linux) ;;
	Darwin) fail "there is no macOS build" ;;
	*) fail "this script is for Linux; on Windows use the PowerShell line" ;;
	esac
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) fail "there is no build for $(uname -m)" ;;
	esac
	case "${program}_$arch" in
	pane-cluster_amd64) sum=@SHA_PANE_CLUSTER_LINUX_AMD64@ ;;
	pane-cluster_arm64) sum=@SHA_PANE_CLUSTER_LINUX_ARM64@ ;;
	pane-cluster-hub_amd64) sum=@SHA_PANE_CLUSTER_HUB_LINUX_AMD64@ ;;
	pane-cluster-hub_arm64) sum=@SHA_PANE_CLUSTER_HUB_LINUX_ARM64@ ;;
	esac

	dir=$(mktemp -d)
	trap 'rm -rf "$dir"' EXIT
	curl -fsSL -o "$dir/$program" "https://github.com/lspaya05/nomad-mcp/releases/download/@VERSION@/${program}_linux_$arch" ||
		fail "the download failed"
	echo "$sum  $dir/$program" | sha256sum -c - >/dev/null 2>&1 ||
		fail "the download does not match its SHA-256, so it was not run"
	chmod 755 "$dir" "$dir/$program"
	"$dir/$program" "$@"
}

main "$@"
}
