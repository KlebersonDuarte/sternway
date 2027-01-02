# shellcheck shell=bash
# shellcheck disable=SC2154

readonly environment=environments/local

last_check() {
  k -n appointments get releasechecks -o json |
    jq -r ".items | sort_by(.spec.startedAt) | last | $1 // \"none\""
}

verdict_is() { [ "$(last_check '"\(.spec.version) \(.status.verdict) \(.status.reason)"')" = "$*" ]; }

was_decided() { [[ "$(last_check '"\(.spec.version) \(.status.finishedAt // "open")"')" == "$1 "20* ]]; }

waits_for_git() { [ "$(last_check '"\(.spec.version) \(.status.verdict) \(.status.rollback.problem != null)"')" = "$1 Rejected true" ]; }

check_of_image() {
  k -n appointments get releasechecks -o json |
    jq -r --arg image "$1" --arg since "$proof_started" "[.items[] | select(.spec.image == \$image and .spec.startedAt >= \$since)] | sort_by(.spec.startedAt) | last | $2 // \"none\""
}

image_went_back() { [ "$(check_of_image "$1" '"\(.status.verdict) \(.status.reason)"')" = "RolledBack $2" ]; }

explain() { printf '    %s\n' "$(last_check .status.message)"; }

make_version() {
  local problem=$1 name="localhost/appointments-api:$1" digest
  docker build --quiet --provenance=false --tag "$name" --build-arg "GOOD=$good" --build-arg "PROBLEM=$problem" "$work/tests/versions" >/dev/null
  docker save "$name" | docker exec -i "$node" ctr -n k8s.io images import - >/dev/null
  docker image rm "$name" >/dev/null
  digest=$(docker exec "$node" ctr -n k8s.io images ls "name==$name" | awk 'NR == 2 { print $3 }')
  docker exec "$node" ctr -n k8s.io images tag --force "$name" "${name%:*}@$digest" >/dev/null
  printf '%s@%s' "$name" "$digest"
}

git_head() { gitea_curl "$gitea_api/repos/$repository/branches/main" | jq -r .commit.id; }

image_in_git() { gitea_curl "$gitea_api/repos/$repository/raw/$environment/appointments.yaml?ref=main" | sed -n 's/^image: //p'; }

running_image() { k -n appointments get deployment appointments -o jsonpath='{.spec.template.spec.containers[0].image}'; }

only_runs() {
  [ "$(k -n appointments get pods -l app.kubernetes.io/name=appointments -o json |
    jq -r '[.items[] | "\(.spec.containers[0].image) \(.status.containerStatuses[0].ready)"] | unique | join(";")')" = "$1 true" ]
}

everything_agrees() {
  [ "$(image_in_git)" = "$1" ] && [ "$(running_image)" = "$1" ] && only_runs "$1" &&
    [ "$(k -n argocd get application appointments -o jsonpath='{.status.sync.status} {.status.sync.revision}')" = "Synced $(git_head)" ]
}

publish_version() { change_image_in_git appointments "$@" >/dev/null; }

set_in_git() { change_in_git "$environment/$1.yaml" "$2" "test: change $1" >/dev/null; }

test_limits() { set_in_git appointments "/^  limits: /d; /^release:/a \\  limits: {$1}"; }

ask_without_stopping() {
  while :; do
    curl -s -o /dev/null -m 10 -w '%{http_code}\n' -H 'Host: appointments.localhost' "http://$node:30080/professionals" || true
    sleep 0.2
  done >"$answers"
}

start_requests() {
  ask_without_stopping 9>&- &
  requests=$!
}

stop_requests() {
  [ -z "${requests:-}" ] || kill "$requests" 2>/dev/null || true
  requests=""
}

no_request_failed() {
  local total failed
  stop_requests
  total=$(wc -l <"$answers")
  failed=$(grep -cv '^200$' "$answers" || true)
  [ "$total" -ge 100 ] && [ "$failed" -eq 0 ] || fail "$failed of $total requests failed while the copies of the bad version were not ready."
  printf 'ok  The old copies answered: %s requests, none failed\n' "$total"
}

gitea_answers() { curl -fsS --max-time 5 -o /dev/null http://127.0.0.1:3000/api/healthz 2>/dev/null; }

undo_test_changes() {
  stop_requests
  k -n sternway delete pod sternway-second --ignore-not-found --wait=false >/dev/null || true
  docker exec "$node" pkill -CONT -x postgres || true
  k -n gitea scale statefulset gitea --replicas=1 >/dev/null || true
  gitea_answers || { close_gitea; open_gitea; }
  (let_robot_write) || true
  (set_in_git appointments-database '/^replicas: /d') || true
  (set_in_git appointments-traffic '/^replicas: /d') || true
  (set_in_git observation '/^prometheus: /d') || true
  (set_in_git appointments '/^  limits: /d') || true
  (publish_version "$good") || true
  close_gitea
}

prepare_release_tests() {
  proof_started=$(docker exec "$node" date -u +%FT%TZ)
  take_lock
  open_gitea
  answers=$(mktemp)
  good=$(running_image)
  good_version=$(running_version)
  [[ "$good" != localhost/* ]] || fail "a version of the tests is running. Publish a real one first."
  check 420 "Version $good_version is approved" verdict_is "$good_version" Passed Healthy
  explain
  trap undo_test_changes EXIT
}

return_is_one_line() {
  local copy commit=$1
  copy=$(mktemp -d)
  git clone -q "http://127.0.0.1:3000/$repository.git" "$copy"
  [ "$(git -C "$copy" show --format= --numstat "$commit")" = "$(printf '1\t1\t%s' "$environment/appointments.yaml")" ] &&
    [ "$(git -C "$copy" show -s --format=%an "$commit")" = "$robot" ] &&
    git -C "$copy" show -s --format=%B "$commit" | grep -q '^Release-Check: appointments/'
}

goes_back() {
  local image=$1 reason=$2 limit=$3 description=$4
  check "$limit" "$description" image_went_back "$image" "$reason"
  printf '    %s\n' "$(check_of_image "$image" .status.message)"
  check 90 "Git, Argo CD and the cluster have $good_version" everything_agrees "$good"
  return_is_one_line "$(check_of_image "$image" .status.rollback.commit)" || fail "the commit of the return changed more than the image."
}

verify_returns() {
  local good good_version missing broken crash slow lost stuck requests="" answers
  prepare_release_tests

  say "Preparing the bad versions"
  broken=$(make_version broken)
  crash=$(make_version crash)
  slow=$(make_version slow)
  lost=$(make_version lost)
  stuck=$(make_version stuck)
  missing="${good%%:*}:missing@sha256:$(printf '%064d' 0)"
  test_limits "readySeconds: 90"

  publish_version "$missing"
  check 60 "A new version opens a check" verdict_is missing Observing WaitingForCopies
  publish_version "$broken"
  goes_back "$broken" TooManyErrors 180 "A version with errors goes back"
  [ "$(check_of_image "$missing" .status.verdict)" = Superseded ] || fail "the version that was replaced did not end as Superseded."
  printf 'ok  The version replaced before its verdict is Superseded\n'

  publish_version "$slow"
  goes_back "$slow" TooSlow 240 "A slow version goes back"

  start_requests
  publish_version "$missing"
  goes_back "$missing" ImageNotDownloaded 240 "An image that does not exist goes back"
  publish_version "$lost"
  goes_back "$lost" CopiesRestart 240 "A version with the wrong database address goes back"
  publish_version "$stuck"
  goes_back "$stuck" CopiesNotReady 240 "A version that is never ready goes back"
  no_request_failed

  publish_version "$crash"
  check 60 "A version that falls arrives in the cluster" verdict_is crash Observing WaitingForCopies
  close_gitea
  k -n gitea scale statefulset gitea --replicas=0 >/dev/null
  check 240 "Without Git, the verdict is recorded and the return waits" waits_for_git crash
  k -n gitea scale statefulset gitea --replicas=1 >/dev/null
  open_gitea
  trap undo_test_changes EXIT
  goes_back "$crash" CopiesRestart 180 "When Git is back, the version that falls goes back"

  check 420 "The version that returned is approved again" verdict_is "$good_version" Passed Healthy
  [ "$(last_check .spec.returnOf)" = "$(check_of_image "$crash" .metadata.name)" ] || fail "the check does not say that this version came from a return."
  undo_test_changes
  trap - EXIT
  say "All bad versions went back"
}

let_robot_write() {
  gitea_curl -X PUT -H 'Content-Type: application/json' -d '{"permission":"write"}' "$gitea_api/repos/$repository/collaborators/$robot" >/dev/null
}

stop_robot() { gitea_curl -X DELETE "$gitea_api/repos/$repository/collaborators/$robot" >/dev/null; }

nothing_was_undone() {
  [ "$(git_head)" = "$1" ] || fail "something was undone in Git."
  printf 'ok  Nothing was undone in Git\n'
}

check_again() { recheck appointments >/dev/null; }

forget_check() { k -n appointments delete releasecheck "$(last_check .metadata.name)" >/dev/null; }

has_copies() { [ "$(k -n "$1" get pods -l "app.kubernetes.io/name=$2" -o json | jq '[.items[] | select(.status.phase == "Running")] | length')" -eq "$3" ]; }

stays_held() {
  local version=$1 reason=$2 description=$3 head=$4
  check 360 "$description" verdict_is "$version" Held "$reason"
  explain
  nothing_was_undone "$head"
}

verify_holds() {
  local good good_version steady broken unreachable head started requests="" answers
  prepare_release_tests

  say "Preparing the versions"
  steady=$(make_version steady)
  broken=$(make_version broken)
  unreachable="localhost/appointments-api:unreachable@sha256:$(printf '%064d' 0)"
  test_limits "observeSeconds: 60, evidenceSeconds: 90, readySeconds: 120"

  set_in_git appointments-database '$ a replicas: 0'
  check 90 "The database stops" has_copies appointments appointments-database 0
  publish_version "$steady"
  head=$(git_head)
  stays_held steady DependencyUnavailable "Without the database, a person decides" "$head"
  set_in_git appointments-database '/^replicas: /d'
  check 120 "The database returns" has_copies appointments appointments-database 1
  check_again
  check 300 "Checked again, the same version is approved" verdict_is steady Passed Healthy

  set_in_git observation '$ a prometheus: {replicas: 0}'
  check 90 "Prometheus stops" has_copies observation prometheus 0
  publish_version "$good"
  head=$(git_head)
  stays_held "$good_version" NoEvidence "Without numbers, a person decides" "$head"
  set_in_git observation '/^prometheus: /d'
  check 120 "Prometheus returns" has_copies observation prometheus 1

  set_in_git appointments-traffic '$ a replicas: 0'
  check 90 "The requests stop" has_copies observation appointments-traffic 0
  publish_version "$steady"
  head=$(git_head)
  stays_held steady NotEnoughRequests "Without requests, a person decides" "$head"
  set_in_git appointments-traffic '/^replicas: /d'
  check 120 "The requests return" has_copies observation appointments-traffic 1

  publish_version "$unreachable"
  head=$(git_head)
  stays_held unreachable ImagePending "When the registry does not answer, a person decides" "$head"

  publish_version "$good"
  head=$(git_head)
  check 180 "A good version is being measured" verdict_is "$good_version" Observing Measuring
  started=$(last_check .status.progress.windowStart)
  start_second_controller
  k -n sternway delete pod -l app.kubernetes.io/name=sternway >/dev/null
  check 90 "Another controller continues the check" was_read_after "$(last_check .status.progress.lastReading)"
  [ "$(last_check .status.progress.windowStart)" = "$started" ] || fail "the check started again with the controller."
  check 300 "The check that changed controllers is approved" verdict_is "$good_version" Passed Healthy

  forget_check
  check 180 "The same version is being measured again" verdict_is "$good_version" Observing Measuring
  started=$(last_check .status.progress.windowStart)
  docker exec "$node" pkill -STOP -x postgres
  sleep 45
  docker exec "$node" pkill -CONT -x postgres || true
  check 300 "A database that hangs does not stop the check" was_decided "$good_version"
  printf '    %s: %s\n' "$(last_check .status.verdict)" "$(last_check .status.message)"
  [[ "$(last_check .status.verdict)" == Passed || "$(last_check .status.reason)" == DependencyUnavailable ]] ||
    fail "the version was blamed for a database that hangs."
  [[ "$(last_check .status.reason)" == DependencyUnavailable || "$(last_check .status.progress.windowStart)" != "$started" ]] ||
    fail "the time without the database was counted."
  nothing_was_undone "$head"
  k -n sternway delete pod sternway-second --wait=false >/dev/null

  stop_robot
  publish_version "$broken"
  head=$(git_head)
  stays_held broken ReturnRefused "Without permission in Git, a person decides" "$head"
  let_robot_write
  check_again
  check 240 "With permission again, it goes back" image_went_back "$broken" TooManyErrors
  check 180 "The bad version leaves the cluster" does_not_run "$broken"

  publish_version "$broken" true
  head=$(git_head)
  stays_held broken ChangesDatabase "A version that changed the database stays" "$head"

  undo_test_changes
  trap - EXIT
  say "Nothing was undone without proof"
}

was_read_after() { [[ "$(last_check .status.progress.lastReading)" > "$1" ]]; }

does_not_run() { [ "$(running_image)" != "$1" ] && only_runs "$(running_image)"; }

start_second_controller() {
  k -n sternway get deployment sternway -o json |
    jq '{apiVersion: "v1", kind: "Pod", metadata: {name: "sternway-second", namespace: "sternway"}, spec: .spec.template.spec}' |
    k apply -f - >/dev/null
  k -n sternway wait --for=condition=Ready pod/sternway-second --timeout=120s >/dev/null
}
