#!/usr/bin/env bash
# Runs the backend tests on a Linux machine over SSH, without Go on that
# machine: cross-compile the test binaries here, copy them to a scratch
# folder there, run them with the given rapid seed, clean up.
#
# Usage: SEED=<n> [T490_HOST=t490-agent] scripts/test-remote.sh
set -euo pipefail

HOST=${T490_HOST:-t490-agent}
SEED=${SEED:?set SEED}
ROOT=$(cd "$(dirname "$0")/.." && pwd)
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
REMOTE=/tmp/aw-test-$STAMP
SSH=(ssh -o BatchMode=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 "$HOST")

BUILD=$(mktemp -d)
trap 'rm -rf "$BUILD"' EXIT

echo "rapid seed: $SEED"
echo "== building linux/amd64 test binaries"
cd "$ROOT/backend"
export GOOS=linux GOARCH=amd64 CGO_ENABLED=0
go build -o "$BUILD/agent-workspace" ./cmd/agent-workspace
go build -o "$BUILD/stubagent" ./internal/testutil/stubagent
mod=$(go list -m)
go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}} {{.Dir}} {{join .TestImports ","}},{{join .XTestImports ","}}{{end}}' ./... |
while read -r imp dir imports; do
	[ -n "$imp" ] || continue
	rel=${imp#"$mod"/}
	mkdir -p "$BUILD/pkg/$rel"
	go test -c -o "$BUILD/pkg/$rel/pkg.test" "$imp"
	if [ -d "$dir/testdata" ]; then
		cp -R "$dir/testdata" "$BUILD/pkg/$rel/"
		# Old failure files are not copied: the run on the T490 uses the given
		# seed only. Replay a saved failure file locally with -rapid.failfile.
		rm -rf "$BUILD/pkg/$rel/testdata/rapid"
	fi
	case ",$imports," in *,pgregory.net/rapid,*) touch "$BUILD/pkg/$rel/.rapid" ;; esac
done

echo "== copying to $HOST:$REMOTE"
# COPYFILE_DISABLE and --no-xattrs keep macOS metadata out of the archive.
COPYFILE_DISABLE=1 tar --no-xattrs -C "$BUILD" -czf - . | "${SSH[@]}" "mkdir -p '$REMOTE' && tar -xzf - -C '$REMOTE'"

echo "== running on $HOST"
set +e
"${SSH[@]}" "SEED='$SEED' REMOTE='$REMOTE' bash -s" <<'REMOTE_SCRIPT'
cd "$REMOTE" || exit 2
fail=0
for t in $(find pkg -name pkg.test | sort); do
	d=$(dirname "$t"); rel=${d#pkg/}
	flags=()
	[ -f "$d/.rapid" ] && flags=(-rapid.seed="$SEED")
	start=$(date +%s)
	if (cd "$d" && AW_STUB_BIN="$REMOTE/stubagent" AW_TEST_BIN="$REMOTE/agent-workspace" \
		./pkg.test -test.count=1 -test.timeout=5m "${flags[@]}" >out.txt 2>&1); then
		echo "ok   $rel ($(( $(date +%s) - start ))s)"
	else
		echo "FAIL $rel"; tail -n 40 "$d/out.txt" | sed 's/^/    /'; fail=1
	fi
done
exit $fail
REMOTE_SCRIPT
status=$?
set -e

if [ $status -ne 0 ]; then
	echo "== copying rapid failure files back"
	"${SSH[@]}" "cd '$REMOTE/pkg' && find . -path '*/testdata/rapid' -type d | tar -czf - -T -" |
		tar -C "$ROOT/backend" -xzf - 2>/dev/null || true
fi

echo "== cleaning up"
# "[/]tmp/..." matches the test processes but not this command line itself.
pat="[/]${REMOTE#/}/"
left=$("${SSH[@]}" "pkill -f '$pat'; sleep 1; pgrep -fl '$pat'; rm -rf '$REMOTE'" || true)
[ -n "$left" ] && echo "processes still running after kill: $left"
echo "rapid seed: $SEED (replay with: make test-t490 SEED=$SEED)"
exit $status
