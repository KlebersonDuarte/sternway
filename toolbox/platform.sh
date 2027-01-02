#!/usr/bin/env bash
set -euo pipefail

readonly cluster=sternway
readonly node="$cluster-control-plane"
readonly context="kind-$cluster"
readonly work="${STERNWAY_WORK:-/work}"
readonly state="${STERNWAY_STATE:-/state}"
readonly meminfo="${STERNWAY_MEMINFO:-/proc/meminfo}"
readonly kubeconfig="$state/kubeconfig"
readonly ports=(4200 4201)
readonly minimum_memory_mb=4096
readonly minimum_disk_mb=10240
readonly gitea_api=http://127.0.0.1:3000/api/v1
readonly repository=operator/platform
readonly robot=sternway

say() { printf '==> %s\n' "$*"; }

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

k() { kubectl --kubeconfig "$kubeconfig" --context "$context" "$@"; }

usage() {
  cat <<'USAGE'
Usage: docker compose run --rm platform <command>

  up                 create or turn on the platform
  down               remove the cluster, its data and its state
  stop               turn the cluster off and keep the data
  status             applications, addresses and memory
  publish <application> <image> [--irreversible]
                     change the version of an application in Git. With
                     --irreversible, this version is never undone alone
  recheck <application>
                     check again a version that was held
  sync               send platform/ and charts/ to the Git server of the cluster
  verify             check the platform in the real cluster
  verify returns     publish bad versions and check that each one goes back
  verify holds       take away the database, the numbers and the permission,
                     and check that nothing is undone
  password git       show the password of the user "operator"
  password argocd    show the password of the user "admin"
  kubectl <args>     run kubectl in this cluster only
USAGE
}

take_lock() {
  exec 9>"$state/lock"
  flock -n 9 || fail "another command is changing the platform. Wait for it to finish."
}

node_status() { docker inspect -f '{{.State.Status}}' "$node" 2>/dev/null || true; }

cluster_is_in_state() {
  [ -f "$state/cluster.tfstate" ] && jq -e '.resources | length > 0' "$state/cluster.tfstate" >/dev/null 2>&1
}

cluster_has_no_data() {
  local volumes
  volumes=$(docker exec "$node" sh -c 'ls -A /var/local-path-provisioner 2>/dev/null || true') || return 1
  [ -z "$volumes" ]
}

require_no_other_cluster() {
  local others
  others=$(docker ps --filter label=io.x-k8s.kind.cluster --format '{{.Label "io.x-k8s.kind.cluster"}}' | grep -vx "$cluster" | sort -u | tr '\n' ' ' || true)
  [ -z "$others" ] || fail "another kind cluster is running: ${others% }. This computer runs one at a time. Nothing was changed."
}

require_resources() {
  local memory disk
  memory=$(awk '/^MemAvailable:/ { print int($2 / 1024) }' "$meminfo")
  disk=$(df -Pm "$state" | awk 'NR == 2 { print $4 }')
  [ "$memory" -ge "$minimum_memory_mb" ] || fail "Docker has $memory MB of memory available and the platform needs $minimum_memory_mb MB."
  [ "$disk" -ge "$minimum_disk_mb" ] || fail "Docker has $disk MB of disk available and the platform needs $minimum_disk_mb MB."
}

require_free_ports() {
  local port owner output
  for port in "${ports[@]}"; do
    owner=$(docker ps --filter "publish=$port" --format '{{.Names}}' | head -n 1)
    [ -z "$owner" ] || fail "port $port is used by the container $owner."
    if ! output=$(docker run --rm --publish "127.0.0.1:$port:80" --entrypoint /bin/true sternway-toolbox 2>&1); then
      case "$output" in
        *"not available"* | *"already allocated"* | *"address already in use"*)
          fail "port $port is used by another program. On Windows, find it with: netstat -ano | findstr :$port" ;;
        *) fail "Docker could not test port $port: $output" ;;
      esac
    fi
  done
}

wait_for_api() {
  kind get kubeconfig --internal --name "$cluster" >"$kubeconfig"
  chmod 600 "$kubeconfig"
  for _ in $(seq 60); do
    k get --raw /readyz >/dev/null 2>&1 && return
    sleep 2
  done
  fail "the Kubernetes API did not answer in 2 minutes."
}

terraform_apply() {
  local layer=$1
  shift
  export TF_DATA_DIR="$state/terraform-$layer" TF_IN_AUTOMATION=1
  terraform -chdir="$work/infra/$layer" init -input=false -lockfile=readonly -backend-config="path=$state/$layer.tfstate" >/dev/null
  terraform -chdir="$work/infra/$layer" apply -input=false -auto-approve "$@"
}

forget_state() { rm -f "$state"/*.tfstate "$state"/*.tfstate.* "$state"/kubeconfig*; }

create_cluster() {
  require_no_other_cluster
  require_resources
  require_free_ports
  forget_state
  say "Creating the cluster"
  terraform_apply cluster
}

prepare_cluster() {
  case "$(node_status)" in
    running)
      if ! cluster_is_in_state; then
        cluster_has_no_data || fail "the cluster exists, but its Terraform state was lost. It may have data, so nothing was changed. To start over, run: down"
        say "Removing a cluster that was not finished"
        kind delete cluster --name "$cluster"
        create_cluster
      fi
      ;;
    "") create_cluster ;;
    *)
      cluster_is_in_state || fail "the cluster is off and its Terraform state was lost. It may have data, so nothing was changed. To start over, run: down"
      require_no_other_cluster
      require_resources
      say "Turning on the cluster"
      docker start "$node" >/dev/null
      ;;
  esac
  docker update --restart=no "$node" >/dev/null
  wait_for_api
}

forget_interrupted_installs() {
  k delete secrets -A -l 'owner=helm,status in (pending-install,pending-upgrade,pending-rollback)' >/dev/null
}

gitea_curl() { curl -fsS --config "$state/gitea.curl" "$@"; }

open_gitea() {
  local password
  k -n gitea rollout status statefulset/gitea --timeout=600s >/dev/null
  password=$(k -n gitea get secret gitea-operator -o jsonpath='{.data.password}' | base64 -d)
  (umask 077 && printf 'user = "operator:%s"\n' "$password" >"$state/gitea.curl")
  export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.extraHeader
  GIT_CONFIG_VALUE_0="Authorization: Basic $(printf 'operator:%s' "$password" | base64 -w0)"
  export GIT_CONFIG_VALUE_0
  k -n gitea port-forward service/gitea 3000:3000 >/dev/null 2>&1 9>&- &
  tunnel=$!
  trap close_gitea EXIT
  curl -fsS --retry 30 --retry-delay 1 --retry-all-errors -o /dev/null http://127.0.0.1:3000/api/healthz 2>/dev/null ||
    fail "Gitea did not answer."
}

close_gitea() {
  rm -f "$state/gitea.curl"
  [ -z "${tunnel:-}" ] || kill "$tunnel" 2>/dev/null || true
}

ensure_operator() {
  k -n gitea exec gitea-0 -- gitea admin user list | awk '{ print $2 }' | grep -qx operator && return
  # shellcheck disable=SC2016
  k -n gitea exec gitea-0 -- sh -c \
    'gitea admin user create --admin --username operator --password "$OPERATOR_PASSWORD" --email operator@sternway.invalid --must-change-password=false' >/dev/null
}

ensure_repository() {
  gitea_curl "$gitea_api/repos/$repository" >/dev/null 2>&1 && return
  gitea_curl -X POST -H 'Content-Type: application/json' -d '{"name":"platform"}' "$gitea_api/user/repos" >/dev/null
}

robot_curl() {
  local token=$1
  shift
  printf 'header = "Authorization: token %s"\n' "$token" | curl -fsS --config - "$@"
}

robot_can_write() {
  local token
  token=$(k -n sternway get secret sternway-git -o jsonpath='{.data.token}' 2>/dev/null | base64 -d) || return 1
  [ -n "$token" ] && robot_curl "$token" "$gitea_api/repos/$repository" 2>/dev/null | jq -e .permissions.push >/dev/null
}

protect_branch() {
  local rule='{"rule_name":"main","enable_push":true,"enable_push_whitelist":true,"push_whitelist_usernames":["operator"],"enable_merge_whitelist":true,"merge_whitelist_usernames":["operator"],"unprotected_file_patterns":"environments/**"}'
  local rules="$gitea_api/repos/$repository/branch_protections"
  gitea_curl -X PATCH -H 'Content-Type: application/json' -d "$rule" "$rules/main" >/dev/null 2>&1 ||
    gitea_curl -X POST -H 'Content-Type: application/json' -d "$rule" "$rules" >/dev/null
}

create_robot() {
  jq -n --arg name "$robot" --arg password "$(head -c 32 /dev/urandom | base64)" \
    '{username: $name, email: "\($name)@sternway.invalid", password: $password, must_change_password: false, restricted: true}' |
    gitea_curl -X POST -H 'Content-Type: application/json' -d @- "$gitea_api/admin/users" >/dev/null
}

ensure_robot() {
  local tokens="$gitea_api/users/$robot/tokens"
  protect_branch
  gitea_curl "$gitea_api/users/$robot" >/dev/null 2>&1 || create_robot
  gitea_curl -X PUT -H 'Content-Type: application/json' -d '{"permission":"write"}' "$gitea_api/repos/$repository/collaborators/$robot" >/dev/null
  robot_can_write && return
  k get namespace sternway >/dev/null 2>&1 || k create namespace sternway >/dev/null
  k -n sternway delete secret sternway-git --ignore-not-found >/dev/null
  gitea_curl -X DELETE "$tokens/controller" >/dev/null 2>&1 || true
  gitea_curl -X POST -H 'Content-Type: application/json' -d '{"name":"controller","scopes":["write:repository"]}' "$tokens" |
    jq -jre .sha1 | k -n sternway create secret generic sternway-git --from-file=token=/dev/stdin >/dev/null
}

copy_repository() {
  git clone -q "http://127.0.0.1:3000/$repository.git" "$1" 2>/dev/null || fail "the Git server of the cluster refused the copy of $repository."
}

commit_and_push() {
  git -C "$1" -c user.name=operator -c user.email=operator@sternway.invalid commit -qm "$2" &&
    git -C "$1" push -q origin HEAD:main 2>/dev/null
}

try_again() {
  push_attempts=$((${push_attempts:-0} + 1))
  [ "$push_attempts" -lt 5 ] || fail "Git refused the change $push_attempts times."
  sleep 1
  "$@"
}

sternway_image() {
  (cd "$work" && find Dockerfile go.* api cmd internal -type f -exec sha256sum {} + | LC_ALL=C sort -k 2) |
    sha256sum | printf 'sternway:%s\n' "$(cut -c 1-12)"
}

load_sternway() {
  local image
  image=$(sternway_image)
  docker exec "$node" crictl inspecti -q "docker.io/library/$image" >/dev/null 2>&1 && return
  say "Building $image"
  docker build --quiet --provenance=false --tag "$image" "$work" >/dev/null
  kind load docker-image "$image" --name "$cluster" >/dev/null 2>&1 || fail "the image $image did not enter the cluster."
  docker image rm "$image" >/dev/null
}

readonly irreversible_key="^[\"']?irreversible[\"']?[[:space:]]*:"

image_in_file() { sed -nE "s/^image:[[:space:]]*[\"']?([^[:space:]\"'#]+).*$/\1/p" "$1"; }

mark_in_file() {
  local mark
  grep -qE "$irreversible_key" "$1" || return 0
  mark=$(sed -nE "s/${irreversible_key}[[:space:]]*([^[:space:]#]*).*$/\1/p" "$1" | tail -n 1)
  [ "${mark,,}" = false ] || echo true
}

set_image() {
  local file=$1 image=$2 irreversible=$3
  sed -i -E -e "/$irreversible_key/d" -e "s|^image:.*|image: $image|" "$file"
  [ "$irreversible" != true ] || sed -i '/^image:/a irreversible: true' "$file"
}

update_environments() {
  local copy=$1 file published irreversible
  while read -r file; do
    published="" irreversible=""
    if grep -qE "^[\"']?image[\"']?[[:space:]]*:" "$copy/$file" 2>/dev/null; then
      published=$(image_in_file "$copy/$file")
      irreversible=$(mark_in_file "$copy/$file")
      [ -n "$published" ] || fail "the image in $file was not understood in Git, so nothing was changed."
    fi
    install -Dm644 "$work/$file" "$copy/$file"
    [ -z "$published" ] || set_image "$copy/$file" "$published" "$irreversible"
  done < <(cd "$work" && find environments -type f)
}

push_platform() {
  local message=$1 copy
  copy=$(mktemp -d)
  copy_repository "$copy"
  rm -rf "$copy/platform" "$copy/charts"
  cp -r "$work/platform" "$work/charts" "$copy/"
  printf 'image: %s\n' "$(sternway_image)" >"$copy/platform/images.yaml"
  update_environments "$copy"
  git -C "$copy" add -A
  if git -C "$copy" diff --cached --quiet; then
    say "Git already has this content"
    return
  fi
  commit_and_push "$copy" "$message" || { try_again push_platform "$message"; return; }
  k -n argocd annotate application root argocd.argoproj.io/refresh=normal --overwrite >/dev/null
}

pending_applications() {
  local declared
  declared=$(find "$work/platform/applications" -name '*.yaml' | wc -l)
  k -n argocd get applications -o json | jq -r --argjson expected "$((declared + 1))" '
    (.items[] | select(.status.sync.status != "Synced" or .status.health.status != "Healthy")
      | "\(.metadata.name) (\(.status.sync.status // "Unknown"), \(.status.health.status // "Unknown")) \([.status.conditions[]?.message] | join(" ") | .[-300:])"),
    (if (.items | length) < $expected then "\(.items | length) of \($expected) applications exist" else empty end)'
}

wait_for_applications() {
  local pending deadline=$((SECONDS + 900))
  say "Waiting for Argo CD to install the platform"
  until pending=$(pending_applications 2>/dev/null) && [ -z "$pending" ]; do
    [ "$SECONDS" -lt "$deadline" ] || fail "not ready after 15 minutes:"$'\n'"${pending:-the Kubernetes API does not answer}"
    sleep 5
  done
}

address_answers() { curl -fsS -o /dev/null -H "Host: $1" "http://$node:30080$2" 2>/dev/null; }

all_addresses_answer() {
  address_answers argocd.localhost /healthz &&
    address_answers git.localhost /api/healthz &&
    address_answers appointments.localhost /readyz &&
    address_answers grafana.localhost /api/health
}

wait_for_addresses() {
  local deadline=$((SECONDS + 300))
  until all_addresses_answer; do
    [ "$SECONDS" -lt "$deadline" ] || fail "Argo CD says that everything is ready, but the addresses do not answer."
    sleep 2
  done
}

up() {
  take_lock
  prepare_cluster
  forget_interrupted_installs
  say "Installing Argo CD and Gitea"
  terraform_apply bootstrap -var "kubeconfig=$kubeconfig"
  open_gitea
  ensure_operator
  ensure_repository
  ensure_robot
  load_sternway
  say "Sending the platform to Git"
  push_platform "chore: update the platform"
  wait_for_applications
  wait_for_addresses
  status
}

down() {
  take_lock
  kind delete cluster --name "$cluster"
  forget_state
  say "Removed"
}

stop() {
  take_lock
  [ "$(node_status)" = running ] || fail "the platform is not running."
  docker stop "$node" >/dev/null
  say "Turned off. The data was kept."
}

require_running() {
  [ "$(node_status)" = running ] && [ -f "$kubeconfig" ] || fail "the platform is not running. Start it with: up"
}

status() {
  require_running
  k -n argocd get applications -o custom-columns='APPLICATION:.metadata.name,GIT:.status.sync.status,HEALTH:.status.health.status'
  printf '\nLast verdicts\n'
  k get releasechecks -A --sort-by=.spec.startedAt | awk 'NR == 1 { print; next } { lines[NR] = $0 } END { for (i = (NR > 6 ? NR - 4 : 2); i <= NR; i++) print lines[i] }'
  printf '\nMemory: %s\n\n' "$(docker stats --no-stream --format '{{.MemUsage}}' "$node")"
  printf 'API      http://appointments.localhost:4200/docs\n'
  printf 'Panel    http://grafana.localhost:4200/d/versions?kiosk\n'
  printf 'Argo CD  http://argocd.localhost:4200  user admin\n'
  printf 'Git      http://git.localhost:4200     user operator\n'
}

sync() {
  require_running
  take_lock
  open_gitea
  load_sternway
  push_platform "${1:-chore: update the platform}"
}

require_exact_image() {
  [[ "$1" =~ ^[a-z0-9./_-]+:[A-Za-z0-9]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?@sha256:[a-f0-9]{64}$ ]] ||
    fail "use: publish <application> <address:version@sha256:digest> [--irreversible]"
}

change_in_git() {
  local file=$1 change=$2 message=$3 copy
  copy=$(mktemp -d)
  copy_repository "$copy"
  sed -i "$change" "$copy/$file"
  git -C "$copy" add -A
  if git -C "$copy" diff --cached --quiet; then
    say "Git already has this content"
    return
  fi
  commit_and_push "$copy" "$message" || try_again change_in_git "$@"
}

change_image_in_git() {
  local application=$1 image=$2 irreversible=${3:-false} copy file
  copy=$(mktemp -d)
  copy_repository "$copy"
  file="$copy/environments/local/$application.yaml"
  grep -q '^image:' "$file" 2>/dev/null || fail "the application $application does not have an image in environments/local."
  set_image "$file" "$image" "$irreversible"
  git -C "$copy" add -A
  if git -C "$copy" diff --cached --quiet; then
    say "This version is already in Git"
    return
  fi
  commit_and_push "$copy" "deploy: $application ${image%@*}" || { try_again change_image_in_git "$@"; return; }
  say "Published in Git: $application ${image%@*}"
}

publish() {
  local irreversible=false
  require_exact_image "${2:-}"
  case "${3:-}" in
    "") ;;
    --irreversible) irreversible=true ;;
    *) fail "unknown option: $3" ;;
  esac
  require_running
  take_lock
  open_gitea
  change_image_in_git "$1" "$2" "$irreversible"
}

recheck() {
  local application=${1:-} check
  require_running
  check=$(k get releasechecks -A -o json | jq -r --arg application "$application" '
    [.items[] | select(.spec.deployment == $application)] | sort_by(.spec.startedAt) | last // empty
      | select(.status.verdict == "Held") | "\(.metadata.namespace) \(.metadata.name)"')
  [ -n "$check" ] || fail "the last check of '$application' is not held, so there is nothing to check again."
  k -n "${check% *}" annotate releasecheck "${check#* }" "sternway.internal/recheck=$(date -u +%FT%TZ)" --overwrite >/dev/null
  say "The version of $application will be checked again in at most one minute"
}

password() {
  require_running
  case "${1:-}" in
    git) k -n gitea get secret gitea-operator -o jsonpath='{.data.password}' | base64 -d ;;
    argocd) k -n argocd get secret argocd-initial-admin-secret -o jsonpath='{.data.password}' | base64 -d ;;
    *) fail "choose one: password git, or password argocd" ;;
  esac
  printf '\n'
}

main() {
  local command=${1:-help}
  shift || true
  case "$command" in
    up | down | stop | status) "$command" ;;
    sync | publish | recheck | password) "$command" "$@" ;;
    kubectl)
      require_running
      k "$@"
      ;;
    verify)
      require_running
      # shellcheck source=toolbox/verify.sh
      source "$work/toolbox/verify.sh"
      # shellcheck source=toolbox/releases.sh
      source "$work/toolbox/releases.sh"
      case "${1:-}" in
        "") verify ;;
        returns) verify_returns ;;
        holds) verify_holds ;;
        *) fail "choose: verify, verify returns, or verify holds" ;;
      esac
      ;;
    help | -h | --help) usage ;;
    *)
      usage >&2
      fail "unknown command: $command"
      ;;
  esac
}

[ "${BASH_SOURCE[0]}" != "$0" ] || main "$@"
