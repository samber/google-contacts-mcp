#!/usr/bin/env bash
# Copies internal/mcpauth from this repository (the canonical copy) into another module.
# Usage: scripts/sync-mcpauth.sh <target-module-root> <target-import-prefix>
#   e.g. scripts/sync-mcpauth.sh ../trakt-mcp github.com/samber/trakt-mcp/internal/mcpauth
# Replaces <target-module-root>/internal/mcpauth wholesale, rewrites the import prefix and
# records this repository's HEAD in the copy's SOURCE.
set -euo pipefail

if [ "$#" -ne 2 ]; then
	echo "usage: $0 <target-module-root> <target-import-prefix>" >&2
	exit 2
fi

target_root=$1
target_prefix=$2
repo=$(cd "$(dirname "$0")/.." && pwd)
src=$repo/internal/mcpauth
dst=$target_root/internal/mcpauth
src_prefix=$(cd "$repo" && go list -m)/internal/mcpauth

if [ ! -f "$target_root/go.mod" ]; then
	echo "error: $target_root is not a Go module root" >&2
	exit 1
fi
if [ -n "$(git -C "$repo" status --porcelain -- internal/mcpauth)" ]; then
	echo "error: internal/mcpauth has uncommitted changes: commit them first" >&2
	exit 1
fi
(cd "$repo" && go run ./scripts/mcpauthsource -check -prefix "$src_prefix") ||
	{ echo "error: SOURCE is stale: run 'make mcpauth-source', commit, then sync" >&2; exit 1; }

commit=$(git -C "$repo" rev-parse HEAD)
tree=$(sed -n 's/^tree //p' "$src/SOURCE")

rm -rf "$dst"
mkdir -p "$(dirname "$dst")"
cp -R "$src" "$dst"

# perl keeps the in-place rewrite identical on GNU and BSD systems; the prefix is matched literally.
count=0
while IFS= read -r -d '' f; do
	if grep -qF -- "$src_prefix" "$f"; then
		SRC_PREFIX=$src_prefix DST_PREFIX=$target_prefix perl -pi -e 's/\Q$ENV{SRC_PREFIX}\E/$ENV{DST_PREFIX}/g' "$f"
		count=$((count + 1))
	fi
done < <(find "$dst" -type f ! -name SOURCE -print0)

printf 'commit %s\ntree %s\n' "$commit" "$tree" >"$dst/SOURCE"

echo "synced $src -> $dst"
echo "  commit $commit"
echo "  tree   $tree"
echo "  import prefix rewritten in $count file(s): $src_prefix -> $target_prefix"
echo "reminder: the target may need 'go get' for new dependencies, then 'go mod tidy'."
