#!/usr/bin/env bash
# Builds the six images a deployment runs - auth, forum and chat, and each
# one's migrations - tagged with the last commit that changed services/, which
# is all they are built from. A commit that leaves services/ alone therefore
# needs no new images: the ones already tagged still hold the same code. Each
# service also reports that tag as its version on /, /healthz and /readyz, so
# what is running can be traced back to the code.
#
#   deploy/build-images.sh [options]
#
#   --platform P   linux/amd64 (the default) or linux/arm64: the server's
#                  architecture, not this machine's. Go cross-compiles, so
#                  either builds at the same speed.
#   --registry R   name the images R/nograph-auth:<tag> and so on, for example
#                  ghcr.io/<owner>. Without it they are nograph-auth:<tag>.
#   --push         push them to the registry: needs --registry, and a
#                  docker login to it.
#   --save DIR     also write them to one file in DIR, for a server that pulls
#                  from no registry. On the server:
#                    sudo k3s ctr images import <file>
#   --allow-dirty  build uncommitted changes, tagged <commit>-dirty.
#   --list         print the images it would build, and build nothing.
#
# The images built are listed at the end, one per line.

set -euo pipefail

usage() { sed -n '2,/^$/s/^# \{0,1\}//p' "$0"; }

platform=linux/amd64
registry=
push=false
save_dir=
allow_dirty=false
list=false
while [ $# -gt 0 ]; do
  case $1 in
    --platform) platform=${2:?--platform needs a value}; shift 2 ;;
    --registry) registry=${2:?--registry needs a value}; shift 2 ;;
    --push) push=true; shift ;;
    --save) save_dir=${2:?--save needs a directory}; shift 2 ;;
    --allow-dirty) allow_dirty=true; shift ;;
    --list) list=true; shift ;;
    -h | --help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

case $platform in
  linux/amd64 | linux/arm64) ;;
  *) echo "--platform is linux/amd64 or linux/arm64, not $platform" >&2; exit 2 ;;
esac
if $push && [ -z "$registry" ]; then
  echo "--push needs --registry: where to push to" >&2
  exit 2
fi

cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

# The images are built from services/ alone, so they are named after the last
# commit that changed it: the tree there is the same at that commit as at
# HEAD. Only an uncommitted change there makes the tag a lie. Ignored files
# stay out of it: .dockerignore keeps them out of the build as well.
# A shallow clone would name its oldest commit instead, so it is refused.
if [ "$(git rev-parse --is-shallow-repository)" = true ]; then
  echo "this clone is shallow: finding the last commit that changed services/ needs the whole history (git fetch --unshallow)" >&2
  exit 1
fi
revision=$(git log -1 --format=%H -- services)
commit=$(git rev-parse --short=12 "$revision")
tag=$commit
if [ -n "$(git status --porcelain -- services)" ]; then
  if ! $allow_dirty; then
    echo "services/ has uncommitted changes, so an image tagged $commit would not be that commit:" >&2
    git status --short -- services >&2
    echo "Commit them, or pass --allow-dirty to build them tagged $commit-dirty." >&2
    exit 1
  fi
  tag=$commit-dirty
fi

prefix=${registry:+${registry%/}/}
images=()
for svc in auth forum chat; do
  for kind in service migrations; do
    name=${prefix}nograph-$svc
    args=(
      --platform "$platform"
      --label "org.opencontainers.image.revision=$revision"
      # One plain image per build, with no attestation manifest beside it:
      # that is what k3s ctr images import takes without complaint.
      --provenance=false --sbom=false
      --load
    )
    if [ "$kind" = migrations ]; then
      name=$name-migrations
      args+=(--target migrations)
    else
      args+=(--build-arg "VERSION=$tag")
    fi
    if $list; then
      images+=("$name:$tag")
      continue
    fi
    echo "==> $name:$tag ($platform)" >&2
    docker buildx build "${args[@]}" --tag "$name:$tag" "services/$svc"
    images+=("$name:$tag")
  done
done

if $list; then
  printf '%s\n' "${images[@]}"
  exit 0
fi

if $push; then
  for image in "${images[@]}"; do
    docker push "$image"
  done
fi

if [ -n "$save_dir" ]; then
  mkdir -p "$save_dir"
  file=$save_dir/nograph-$tag-${platform#linux/}.tar
  docker save --platform "$platform" --output "$file" "${images[@]}"
  echo "==> saved to $file; on the server: sudo k3s ctr images import $(basename "$file")" >&2
fi

printf '%s\n' "${images[@]}"
