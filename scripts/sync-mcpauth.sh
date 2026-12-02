#!/usr/bin/env bash
# Copies internal/mcpauth from this repository (the canonical copy) into another module.
# Usage: scripts/sync-mcpauth.sh <target-module-root> <target-import-prefix>
#   e.g. scripts/sync-mcpauth.sh ../trakt-mcp github.com/samber/trakt-mcp/internal/mcpauth
# Workflow: edit internal/mcpauth, run 'make mcpauth-source', run the gates, commit the edit
# together with SOURCE, then run this script once per target.
# Replaces <target-module-root>/internal/mcpauth wholesale (hidden files are not copied),
# rewrites the import prefix and records this repository's HEAD in the copy's SOURCE.
# Refuses a target that is this repository, a target whose go.mod module path does not match
# the prefix, uncommitted changes in internal/mcpauth and a stale SOURCE.
set -euo pipefail

if [ "$#" -ne 2 ]; then
	echo "usage: $0 <target-module-root> <target-import-prefix>" >&2
	exit 2
fi

target_root=$1
target_prefix=$2
repo=$(cd "$(dirname "$0")/.." && pwd -P)
src=$repo/internal/mcpauth
src_prefix=$(cd "$repo" && go list -m)/internal/mcpauth

if [ ! -f "$target_root/go.mod" ]; then
	echo "error: $target_root is not a Go module root" >&2
	exit 1
fi
target_root=$(cd "$target_root" && pwd -P)
dst=$target_root/internal/mcpauth
case "$target_root" in
"$repo" | "$repo"/*)
	echo "error: target $target_root is this repository or lies inside it" >&2
	exit 1
	;;
esac
case "$target_prefix" in
*/internal/mcpauth) ;;
*)
	echo "error: target import prefix must end in /internal/mcpauth, got $target_prefix" >&2
	exit 1
	;;
esac
target_module=$(awk '$1 == "module" { gsub(/"/, "", $2); print $2; exit }' "$target_root/go.mod")
if [ "$target_module" != "${target_prefix%/internal/mcpauth}" ]; then
	echo "error: $target_root/go.mod declares module '$target_module', which does not match prefix $target_prefix" >&2
	exit 1
fi

# Hidden entries (.DS_Store) are ignored here as in TreeHash.
if [ -n "$(git -C "$repo" status --porcelain -- internal/mcpauth | grep -v '/\.' || true)" ]; then
	echo "error: internal/mcpauth has uncommitted changes: commit them first" >&2
	exit 1
fi

# The checker is built apart from the check so that a compile error is not reported as a stale SOURCE.
tool_dir=$(mktemp -d)
trap 'rm -rf "$tool_dir"' EXIT
if ! (cd "$repo" && go build -o "$tool_dir/mcpauthsource" ./scripts/mcpauthsource); then
	echo "error: cannot build scripts/mcpauthsource (see the compiler output above)" >&2
	exit 1
fi
if ! (cd "$repo" && "$tool_dir/mcpauthsource" -check -prefix "$src_prefix"); then
	echo "error: SOURCE is stale: run 'make mcpauth-source', run the gates, commit, then sync" >&2
	exit 1
fi

commit=$(git -C "$repo" rev-parse HEAD)
tree=$(sed -n 's/^tree //p' "$src/SOURCE")

rm -rf "$dst"
mkdir -p "$(dirname "$dst")"
cp -R "$src" "$dst"
# Hidden entries are local artefacts (.DS_Store, editor folders); TreeHash ignores them too.
find "$dst" -mindepth 1 -name '.*' -prune -exec rm -rf {} +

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
