#!/usr/bin/env bash
# Deploys what deploy/k3s/kustomization.yaml says to the cluster kubectl
# points at, checks from outside that all three services run it, and puts the
# old version back if anything goes wrong. The Deploy workflow runs it
# (.github/workflows/deploy.yml); by hand it does the same.
#
#   deploy/k3s/deploy.sh [--all-changes]
#
#   --all-changes  apply changes to anything, not only to the NoGraph images'
#                  tags. Without it, a change to a manifest, the
#                  configuration or secrets.env is shown and nothing is
#                  applied.
#
# It upgrades a deployment that exists: the first one is by hand (README.md).
# It needs deploy/k3s/secrets.env, kubectl, docker, jq and curl, on Linux.
#
# A rollback restores the three services' Deployments and nothing else:
# migrations stay applied, and so does any other change --all-changes let in.

set -euo pipefail

usage() { sed -n '2,/^$/s/^# \{0,1\}//p' "$0"; }

all_changes=false
while [ $# -gt 0 ]; do
  case $1 in
    --all-changes) all_changes=true; shift ;;
    -h | --help) usage; exit 0 ;;
    *) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
dir=deploy/k3s
services=(auth forum chat)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

k() { kubectl --namespace nograph "$@"; }
step() { printf '\n==> %s\n' "$*"; }
fail() { echo "error: $*" >&2; exit 1; }
# Into the workflow run's summary page, when there is one.
summary() { if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then printf '%s\n' "$@" >> "$GITHUB_STEP_SUMMARY"; fi; }

# ---- What to deploy ---------------------------------------------------------

step "Images"
mapfile -t images < <(kubectl kustomize "$dir" |
  sed -nE 's/^ *(- )?image: (.*\/nograph-(auth|forum|chat)(-migrations)?:[^ ]+)$/\2/p' | sort -u)
[ "${#images[@]}" -eq 6 ] || fail "expected 6 NoGraph images in $dir, found ${#images[@]}"
# The services share one tag. The migrations share one too, usually the same:
# it stays behind at the newer one when the services go back a version.
tag=$(printf '%s\n' "${images[@]}" | grep -v -- '-migrations:' | sed 's/.*://' | sort -u)
migrations_tag=$(printf '%s\n' "${images[@]}" | grep -- '-migrations:' | sed 's/.*://' | sort -u)
[ "$(wc -l <<< "$tag")" -eq 1 ] || fail "auth, forum and chat have different tags: ${tag//$'\n'/, }"
[ "$(wc -l <<< "$migrations_tag")" -eq 1 ] || fail "the migrations images have different tags: ${migrations_tag//$'\n'/, }"
for image in "${images[@]}"; do
  docker manifest inspect "$image" > /dev/null || fail "$image is not in the registry: has its Images run finished?"
  echo "$image"
done

# ---- What it changes --------------------------------------------------------

step "Changes"
# Compares the two directories kubectl writes, the objects as they are and as
# they would be, without the copy of each object kubectl keeps inside it: a
# line as long as the object, and in a Secret the values, which kubectl hides
# everywhere else. Any options come first.
cat > "$work/differ" << 'EOF'
#!/bin/bash
sed -i '/^    kubectl\.kubernetes\.io\/last-applied-configuration: /,+1d' "${@: -2:1}"/* "${@: -1}"/*
exec diff -ruN "$@"
EOF
# The same, blind to the NoGraph images' tags and to the generation number
# that goes up with them.
cat > "$work/differ-other" << 'EOF'
#!/bin/bash
exec "${0%-other}" -I '^ *\(- \)\{0,1\}image: ghcr\.io/jaaaacccccckkkk/nograph-' -I '^  generation: [0-9]*$' "$@"
EOF
chmod +x "$work/differ" "$work/differ-other"

# kubectl exits 1 for a difference and more for an error.
status=0
KUBECTL_EXTERNAL_DIFF="$work/differ" kubectl diff -k "$dir" > "$work/diff.txt" || status=$?
[ "$status" -le 1 ] || fail "kubectl diff failed; nothing was changed"
cat "$work/diff.txt"
other=0
KUBECTL_EXTERNAL_DIFF="$work/differ-other" kubectl diff -k "$dir" > /dev/null || other=$?
[ "$other" -le 1 ] || fail "kubectl diff failed; nothing was changed"

if [ "$status" -eq 0 ]; then
  echo "none: the cluster already runs $tag"
  summary "Nothing to deploy: the cluster already runs \`$tag\`."
  exit 0
fi
summary "<details><summary>Changes</summary>" "" '```diff' "$(cat "$work/diff.txt")" '```' "" "</details>" ""
if [ "$other" -eq 1 ] && ! $all_changes; then
  summary "**Nothing was applied.** This changes more than the NoGraph images' tags. If all of it is meant, run again with *all changes* ticked."
  fail "this changes more than the NoGraph images' tags, so nothing was applied. If all of it is meant, run again with --all-changes."
fi

# ---- What to go back to -----------------------------------------------------

declare -A old_tag old_rs
for d in "${services[@]}"; do
  k get deployment "$d" -o json > "$work/$d.json" || fail "cannot read deployment/$d; nothing was changed"
  old_tag[$d]=$(jq -r --arg d "$d" '.spec.template.spec.containers[] | select(.name == $d).image | sub(".*:"; "")' "$work/$d.json")
  revision=$(jq -r '.metadata.annotations["deployment.kubernetes.io/revision"]' "$work/$d.json")
  old_rs[$d]=$(k get replicasets -l "app.kubernetes.io/name=$d" -o json |
    jq -r --arg r "$revision" '.items[] | select(.metadata.annotations["deployment.kubernetes.io/revision"] == $r).metadata.name')
done

# ---- Deploying --------------------------------------------------------------

rolled_out() { k rollout status "$1" --timeout=5m; }

# Waits up to two minutes for service $1 to report itself ready at version $2,
# asked the way a client asks it: over the internet, through Traefik.
answers() {
  local until=$((SECONDS + 120))
  while ! curl -fsS --max-time 10 "https://$1.nograph.cc/readyz" 2> /dev/null |
    jq -e --arg tag "$2" '.status == "ready" and .version == $tag' > /dev/null; do
    if [ "$SECONDS" -ge "$until" ]; then
      echo "https://$1.nograph.cc/readyz does not report ready at $2" >&2
      return 1
    fi
    sleep 3
  done
  echo "https://$1.nograph.cc/readyz: ready, $2"
}

# Chat before forum: README.md, "Chat before forum", says why.
release() {
  local d
  step "Everything but forum"
  kubectl apply -k "$dir" -l 'app.kubernetes.io/name!=forum' || return 1
  rolled_out deployment/chat || return 1
  step "Forum, and everything else again"
  kubectl apply -k "$dir" || return 1
  for d in statefulset/postgres statefulset/rabbitmq deployment/redis deployment/auth deployment/forum; do
    rolled_out "$d" || return 1
  done
  step "From outside"
  for d in "${services[@]}"; do
    answers "$d" "$tag" || return 1
  done
}

# ---- Going back -------------------------------------------------------------

# The services whose migrations failed, for the message at the end.
stuck=

diagnose() {
  local pod
  step "What went wrong"
  k get pods -o wide || true
  k get events --sort-by=.lastTimestamp | tail -n 15 || true
  for pod in $(k get pods -l 'app.kubernetes.io/name in (auth, forum, chat)' -o json | jq -r '.items[]
      | select(.metadata.deletionTimestamp == null)
      | select(any(.status.conditions[]?; .type == "Ready" and .status == "True") | not).metadata.name'); do
    echo "--- $pod"
    k logs "$pod" --all-containers --prefix --tail=30 || true
  done
  stuck=$(k get pods -l 'app.kubernetes.io/name in (auth, forum, chat)' -o json | jq -r '[.items[]
      | select(.metadata.deletionTimestamp == null)
      | select(any(.status.initContainerStatuses[]?;
          .name == "migrate" and ((.state.terminated // .lastState.terminated).exitCode // 0) != 0))
      | .metadata.labels["app.kubernetes.io/name"]] | unique | join(" and ")') || true
}

# Puts Deployment $1 back to the pods it ran before.
restore() {
  local d=$1 ready live_migrate
  k get deployment "$d" -o json > "$work/$d.live.json" || return 1
  if [ "$(jq -S .spec.template "$work/$d.json")" = "$(jq -S .spec.template "$work/$d.live.json")" ]; then
    echo "deployment/$d was not changed"
    return 0
  fi
  jq .spec.template "$work/$d.json" > "$work/template.json"
  # An old pod that still runs is simply kept. Once it is gone a new one has
  # to start, and it runs its migrations first: the old image would stop at
  # a schema newer than any migration it knows, so it takes the new image,
  # which has already run and finds nothing to do.
  ready=$(k get replicaset "${old_rs[$d]}" -o jsonpath='{.status.readyReplicas}' 2> /dev/null) || true
  if [ "${ready:-0}" -eq 0 ]; then
    live_migrate=$(jq -r '.spec.template.spec.initContainers[] | select(.name == "migrate").image' "$work/$d.live.json")
    jq --arg image "$live_migrate" '(.spec.initContainers[] | select(.name == "migrate").image) = $image' \
      "$work/template.json" > "$work/template.new.json" && mv "$work/template.new.json" "$work/template.json"
  fi
  jq '[{op: "replace", path: "/spec/template", value: .}]' "$work/template.json" > "$work/patch.json"
  k patch deployment "$d" --type=json --patch-file="$work/patch.json" && rolled_out "deployment/$d"
}

# Forum before chat, the other way round from a release.
roll_back() {
  local d failed=0
  step "Rolling back"
  for d in forum chat auth; do
    restore "$d" || failed=1
  done
  for d in "${services[@]}"; do
    answers "$d" "${old_tag[$d]}" || failed=1
  done
  return $failed
}

from=$(printf '%s\n' "${old_tag[@]}" | sort -u | paste -sd ' ')
if release; then
  step "Deployed $tag"
  summary "Deployed \`$tag\` (was \`$from\`)."
  exit 0
fi
diagnose
outcome="failed, and so did the rollback to $from: look at the cluster now"
if roll_back; then outcome="failed and was rolled back: the services run $from again"; fi
summary "**The deployment of \`$tag\` $outcome.**"
if [ -n "$stuck" ]; then
  warning="The migrations of $stuck failed. If the log says the database is dirty, no new pod of it can start, not even after a reboot, until that is repaired: deploy/k3s/README.md, \"A failed migration\"."
  echo "warning: $warning" >&2
  summary "" "$warning"
fi
fail "the deployment of $tag $outcome"
