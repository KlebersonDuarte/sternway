setup() {
  export STERNWAY_WORK="$BATS_TEST_TMPDIR/work" STERNWAY_STATE="$BATS_TEST_TMPDIR/state"
  export STERNWAY_MEMINFO="$BATS_TEST_TMPDIR/meminfo" CALLS="$BATS_TEST_TMPDIR/calls"
  export FAKE_STATUS="" FAKE_CLUSTERS="" FAKE_PORT_OWNER="" FAKE_PORT_ERROR="" FAKE_VOLUMES=""
  mkdir -p "$STERNWAY_WORK" "$STERNWAY_STATE" "$BATS_TEST_TMPDIR/bin"
  printf 'MemAvailable: 7000000 kB\n' >"$STERNWAY_MEMINFO"
  : >"$CALLS"
  write_fakes
  export PATH="$BATS_TEST_TMPDIR/bin:$PATH"
}

write_fakes() {
  cat >"$BATS_TEST_TMPDIR/bin/docker" <<'FAKE'
#!/usr/bin/env bash
echo "docker $*" >>"$CALLS"
case "$*" in
  inspect*) [ -n "$FAKE_STATUS" ] && echo "$FAKE_STATUS" || exit 1 ;;
  *label=io.x-k8s.kind.cluster*) [ -z "$FAKE_CLUSTERS" ] || printf '%s\n' $FAKE_CLUSTERS ;;
  *publish=*) [ -z "$FAKE_PORT_OWNER" ] || echo "$FAKE_PORT_OWNER" ;;
  run*) [ -z "$FAKE_PORT_ERROR" ] || { echo "$FAKE_PORT_ERROR" >&2; exit 125; } ;;
  exec*) [ "$FAKE_VOLUMES" != unreadable ] || exit 1; echo "$FAKE_VOLUMES" ;;
esac
FAKE
  for name in kind terraform kubectl; do
    printf '#!/usr/bin/env bash\necho "%s $*" >>"$CALLS"\nexit "${FAKE_%s_EXIT:-0}"\n' "$name" "${name^^}" >"$BATS_TEST_TMPDIR/bin/$name"
  done
  chmod +x "$BATS_TEST_TMPDIR/bin/"*
}

platform() { run "$BATS_TEST_DIRNAME/../toolbox/platform.sh" "$@"; }

nothing_was_changed() { ! grep -E '^(kind (create|delete)|terraform .* apply|docker (start|stop|rm))' "$CALLS"; }

with_state() { echo '{"resources":[{}]}' >"$STERNWAY_STATE/cluster.tfstate"; }

@test "without a command, shows the commands" {
  platform
  [ "$status" -eq 0 ]
  [[ "$output" == *"up "*"down "* ]]
}

@test "an unknown command is refused" {
  platform upp
  [ "$status" -eq 1 ]
  [[ "$output" == *"unknown command: upp"* ]]
}

@test "refuses to start beside another cluster" {
  FAKE_CLUSTERS="seatrush" platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"another kind cluster is running: seatrush."* ]]
  nothing_was_changed
}

@test "refuses to turn on beside another cluster" {
  with_state
  FAKE_STATUS=exited FAKE_CLUSTERS="seatrush" platform up
  [ "$status" -eq 1 ]
  nothing_was_changed
}

@test "refuses to start with little memory" {
  printf 'MemAvailable: 1048576 kB\n' >"$STERNWAY_MEMINFO"
  platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"1024 MB of memory"*"4096 MB"* ]]
  nothing_was_changed
}

@test "names the container that uses the port" {
  FAKE_PORT_OWNER=transferguard-console platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"port 4200 is used by the container transferguard-console"* ]]
  nothing_was_changed
}

@test "explains how to find another program on the port" {
  FAKE_PORT_ERROR="ports are not available: exposing port TCP 127.0.0.1:4200" platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"netstat -ano | findstr :4200"* ]]
  nothing_was_changed
}

@test "shows an unexpected Docker error instead of blaming the port" {
  FAKE_PORT_ERROR="no space left on device" platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"no space left on device"* ]]
  nothing_was_changed
}

@test "never removes a running cluster with data and without state" {
  FAKE_STATUS=running FAKE_VOLUMES="pvc-1" platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"state was lost"* ]]
  nothing_was_changed
}

@test "never removes a cluster when its data cannot be read" {
  FAKE_STATUS=running FAKE_VOLUMES=unreadable platform up
  [ "$status" -eq 1 ]
  nothing_was_changed
}

@test "never removes a stopped cluster without state" {
  FAKE_STATUS=exited platform up
  [ "$status" -eq 1 ]
  [[ "$output" == *"state was lost"* ]]
  nothing_was_changed
}

@test "rebuilds a cluster interrupted before having data" {
  FAKE_STATUS=running FAKE_TERRAFORM_EXIT=1 platform up
  grep -q '^kind delete cluster --name sternway$' "$CALLS"
  grep -q '^terraform .*infra/cluster' "$CALLS"
}

@test "two commands do not change the platform together" {
  exec 8>"$STERNWAY_STATE/lock"
  flock -n 8
  platform down
  [ "$status" -eq 1 ]
  [[ "$output" == *"another command is changing the platform"* ]]
  nothing_was_changed
}

@test "the cluster does not turn on by itself with the computer" {
  with_state
  FAKE_STATUS=exited platform up
  grep -q '^docker update --restart=no sternway-control-plane$' "$CALLS"
}

@test "down with nothing created finishes without error" {
  platform down
  [ "$status" -eq 0 ]
}

@test "commands that need the cluster say how to start it" {
  for command in status sync stop verify "password git" "kubectl get pods"; do
    platform $command
    [ "$status" -eq 1 ]
    [[ "$output" == *"not running"* ]]
  done
}

with_functions() {
  run bash -c 'source "$1"; sleep() { :; }; eval "$2"' _ "$BATS_TEST_DIRNAME/../toolbox/platform.sh" "$1"
}

@test "an API that does not answer is not a ready platform" {
  with_functions '
    pending_applications() { echo asked >>"$CALLS"; [ "$(grep -c asked "$CALLS")" -gt 2 ]; }
    wait_for_applications'
  [ "$status" -eq 0 ]
  [ "$(grep -c asked "$CALLS")" -eq 3 ]
}

@test "a Git that does not answer stops the command with a reason" {
  with_functions '
    prepare_cluster() { :; }; forget_interrupted_installs() { :; }; terraform_apply() { :; }; open_gitea() { :; }
    ensure_operator() { :; }; ensure_repository() { :; }; ensure_robot() { :; }; load_sternway() { :; }; git() { return 128; }
    wait_for_applications() { echo waited; }
    up'
  [ "$status" -ne 0 ]
  [[ "$output" == *"the Git server of the cluster refused"* ]]
  [[ "$output" != *waited* ]]
}

@test "an address that answers with an error is not ready" {
  with_functions '
    curl() { echo asked >>"$CALLS"; [ "$(grep -c asked "$CALLS")" -gt 2 ]; }
    wait_for_addresses'
  [ "$status" -eq 0 ]
  [ "$(grep -c asked "$CALLS")" -eq 6 ]
}

with_git_server() {
  server="$BATS_TEST_TMPDIR/server"
  export HOME="$BATS_TEST_TMPDIR"
  git init -q --bare -b main "$server"
  git config --global "url.$server.insteadOf" http://127.0.0.1:3000/operator/platform.git
  mkdir -p "$STERNWAY_WORK/platform" "$STERNWAY_WORK/charts" "$STERNWAY_WORK/environments/local"
  mkdir -p "$STERNWAY_WORK/api" "$STERNWAY_WORK/cmd" "$STERNWAY_WORK/internal"
  touch "$STERNWAY_WORK/Dockerfile" "$STERNWAY_WORK/go.mod" "$STERNWAY_WORK/cmd/main.go"
  echo first >"$STERNWAY_WORK/platform/file"
  echo first >"$STERNWAY_WORK/charts/file"
  printf 'image: example.com/shop:1.0.0@sha256:%064d\nreplicas: 2\n' 1 >"$STERNWAY_WORK/environments/local/shop.yaml"
}

in_git() { git -C "$server" show "main:$1"; }

publish() {
  with_functions 'require_running() { :; }; open_gitea() { :; }; publish '"$*"
}

@test "an update changes the platform and never the published version" {
  with_git_server
  with_functions 'push_platform initial'
  [ "$status" -eq 0 ]
  publish shop "example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  [ "$status" -eq 0 ]

  echo second >"$STERNWAY_WORK/platform/file"
  echo 'image: other' >"$STERNWAY_WORK/environments/local/new.yaml"
  echo 'replicas: 3' >>"$STERNWAY_WORK/environments/local/shop.yaml"
  with_functions 'push_platform update'

  [ "$status" -eq 0 ]
  [ "$(in_git platform/file)" = second ]
  [[ "$(in_git environments/local/shop.yaml)" == "image: example.com/shop:1.1.0@"*"replicas: 3" ]]
  [ "$(in_git environments/local/new.yaml)" = "image: other" ]
}

@test "a change in the code changes the image of sternway in Git" {
  with_git_server
  with_functions 'push_platform initial'
  before=$(in_git platform/images.yaml)
  [[ "$before" =~ ^image:\ sternway:[a-f0-9]{12}$ ]]
  echo 'package main' >"$STERNWAY_WORK/cmd/main.go"
  with_functions 'push_platform update'
  [ "$(in_git platform/images.yaml)" != "$before" ]
}

@test "the image of sternway is built only when the cluster does not have it" {
  mkdir -p "$STERNWAY_WORK/api" "$STERNWAY_WORK/cmd" "$STERNWAY_WORK/internal"
  touch "$STERNWAY_WORK/Dockerfile" "$STERNWAY_WORK/go.mod"
  with_functions 'docker() { echo "docker $*" >>"$CALLS"; }; load_sternway'
  [ "$status" -eq 0 ]
  [ "$(grep -c "docker build" "$CALLS")" -eq 0 ]
  with_functions 'docker() { echo "docker $*" >>"$CALLS"; [ "$1" != exec ]; }; kind() { return 1; }; load_sternway'
  [ "$status" -eq 1 ]
  grep -q "docker build" "$CALLS"
  [[ "$output" == *"did not enter the cluster"* ]]
}

@test "an update without changes makes no commit" {
  with_git_server
  with_functions 'push_platform initial; push_platform again'
  [ "$status" -eq 0 ]
  [ "$(git -C "$server" rev-list --count main)" -eq 1 ]
}

@test "publishing says what changed in the commit" {
  with_git_server
  with_functions 'push_platform initial'
  publish shop "example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  [ "$(git -C "$server" log -1 --format=%s main)" = "deploy: shop example.com/shop:1.1.0" ]
}

@test "publishing refuses an image without digest and an unknown application" {
  with_git_server
  with_functions 'push_platform initial'
  publish shop example.com/shop:1.1.0
  [ "$status" -eq 1 ]
  publish missing "example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  [ "$status" -eq 1 ]
  [[ "$output" == *"missing does not have an image"* ]]
  [ "$(git -C "$server" rev-list --count main)" -eq 1 ]
}

@test "only a held version is checked again" {
  checks='{"items":[
    {"metadata":{"namespace":"shops","name":"shop-1"},"spec":{"deployment":"shop","startedAt":"2027-01-01T10:00:00Z"},"status":{"verdict":"Held"}},
    {"metadata":{"namespace":"shops","name":"shop-2"},"spec":{"deployment":"shop","startedAt":"2027-01-01T11:00:00Z"},"status":{"verdict":"VERDICT"}}]}'
  functions='require_running() { :; }; k() { echo "k $*" >>"$CALLS"; [ "$1" != get ] || echo "$FAKE_CHECKS"; }'
  FAKE_CHECKS=${checks/VERDICT/Held} with_functions "$functions; recheck shop"
  [ "$status" -eq 0 ]
  grep -q "k -n shops annotate releasecheck shop-2 sternway.internal/recheck=20" "$CALLS"
  : >"$CALLS"
  for verdict in Passed Observing; do
    FAKE_CHECKS=${checks/VERDICT/$verdict} with_functions "$functions; recheck shop"
    [ "$status" -eq 1 ]
  done
  FAKE_CHECKS=$checks with_functions "$functions; recheck other"
  [ "$status" -eq 1 ]
  ! grep -qE "delete|annotate" "$CALLS"
}

write_by_hand_and_update() {
  BY_HAND=$1 with_functions '
    copy=$(mktemp -d)
    copy_repository "$copy"
    printf "%s\n" "$BY_HAND" >"$copy/environments/local/shop.yaml"
    git -C "$copy" add -A
    commit_and_push "$copy" "test: by hand"
    push_platform update'
}

@test "a mark written by hand in Git is understood and stays" {
  with_git_server
  second="example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  with_functions 'push_platform initial'
  for mark in "irreversible: true  # new column" $'irreversible: true\r' "irreversible:  true" "irreversible: True" '"irreversible": true' "irreversible: yes"; do
    write_by_hand_and_update "image: $second"$'\n'"$mark"
    [ "$status" -eq 0 ]
    [[ "$(in_git environments/local/shop.yaml)" == "image: $second"$'\n'"irreversible: true"$'\n'"replicas: 2" ]]
  done
}

@test "an image written by hand in Git is understood, or nothing changes" {
  with_git_server
  second="example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  with_functions 'push_platform initial'
  for content in "image: \"$second\"" "image: '$second'" "image:   $second" "image: $second"$'\r' "image: $second # new"$'\n'"irreversible: false"; do
    write_by_hand_and_update "$content"
    [ "$status" -eq 0 ]
    [[ "$(in_git environments/local/shop.yaml)" == "image: $second"$'\n'"replicas: 2" ]]
  done
  for content in "image:"$'\n'"  $second" "\"image\": $second"$'\n'"irreversible: true" "image : $second"$'\n'"irreversible: true"; do
    write_by_hand_and_update "$content"
    [ "$status" -eq 1 ]
    [[ "$output" == *"was not understood"* ]]
    [[ "$(in_git environments/local/shop.yaml)" == "$content" ]]
  done
}

@test "the mark of a version that changed the database follows the version" {
  with_git_server
  with_functions 'push_platform initial'
  second="example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  publish shop "$second" --irreversible
  [ "$status" -eq 0 ]
  [[ "$(in_git environments/local/shop.yaml)" == "image: $second"$'\n'"irreversible: true"$'\n'"replicas: 2" ]]

  echo 'host: shop.localhost' >>"$STERNWAY_WORK/environments/local/shop.yaml"
  with_functions 'push_platform update'
  [[ "$(in_git environments/local/shop.yaml)" == "image: $second"$'\n'"irreversible: true"$'\n'*"host: shop.localhost" ]]

  publish shop "example.com/shop:1.2.0@sha256:$(printf '%064d' 3)"
  ! in_git environments/local/shop.yaml | grep -q irreversible
  publish shop "$second" --irreversivel
  [ "$status" -eq 1 ]
}

someone_is_faster() {
  mkdir -p "$BATS_TEST_TMPDIR/hooks"
  cat >"$BATS_TEST_TMPDIR/hooks/pre-push" <<HOOK
#!/usr/bin/env bash
unset GIT_DIR
[ ! -f "$BATS_TEST_TMPDIR/done" ] || exit 0
touch "$BATS_TEST_TMPDIR/done"
git clone -q "$server" "$BATS_TEST_TMPDIR/other"
cd "$BATS_TEST_TMPDIR/other"
$1
git -c user.name=other -c user.email=other@example.com commit -qam other
git push -q --no-verify origin HEAD:main
HOOK
  chmod +x "$BATS_TEST_TMPDIR/hooks/pre-push"
  git config --global core.hooksPath "$BATS_TEST_TMPDIR/hooks"
}

@test "publishing at the same moment as another change keeps both" {
  with_git_server
  with_functions 'push_platform initial'
  someone_is_faster "echo 'port: 1' >>environments/local/shop.yaml"
  publish shop "example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  [ "$status" -eq 0 ]
  [[ "$(in_git environments/local/shop.yaml)" == "image: example.com/shop:1.1.0@"*"port: 1" ]]
}

@test "an update at the same moment as a return keeps the version that returned" {
  with_git_server
  with_functions 'push_platform initial'
  publish shop "example.com/shop:1.1.0@sha256:$(printf '%064d' 2)"
  someone_is_faster "sed -i 's|^image: .*|image: example.com/shop:1.0.0@sha256:$(printf '%064d' 1)|' environments/local/shop.yaml"
  sed -i 's/^replicas: .*/replicas: 3/' "$STERNWAY_WORK/environments/local/shop.yaml"
  with_functions 'push_platform update'
  [ "$status" -eq 0 ]
  [[ "$(in_git environments/local/shop.yaml)" == "image: example.com/shop:1.0.0@"*"replicas: 3" ]]
}

@test "a Git that refuses every change stops with a reason" {
  with_git_server
  with_functions 'push_platform initial'
  printf '#!/bin/sh\nexit 1\n' >"$server/hooks/pre-receive"
  chmod +x "$server/hooks/pre-receive"
  with_functions 'sleep() { :; }; change_image_in_git shop "example.com/shop:1.1.0@sha256:'"$(printf '%064d' 2)"'"'
  [ "$status" -eq 1 ]
  [[ "$output" == *"Git refused the change"* ]]
}

robot_functions='
  gitea_curl() { echo "gitea $*" >>"$CALLS"; case "$*" in *@-*) cat >/dev/null ;; *DELETE*) return 1 ;; *"/users/sternway") [ -n "$FAKE_ROBOT" ] ;; *tokens*) echo "{\"sha1\":\"fresh\"}" ;; esac; }
  robot_curl() { echo "robot $1" >>"$CALLS"; [ "$1" = good ] && echo "{\"permissions\":{\"push\":true}}"; }
  k() { echo "k $*" >>"$CALLS"; case "$*" in *"get secret"*) [ -n "$FAKE_TOKEN" ] && printf %s "$FAKE_TOKEN" | base64 ;; *"create secret"*) echo "token $(cat)" >>"$CALLS" ;; esac; }'

@test "the robot is created once and keeps a token that works" {
  FAKE_ROBOT="" FAKE_TOKEN="" with_functions "$robot_functions; ensure_robot"
  [ "$status" -eq 0 ]
  grep -q "admin/users" "$CALLS"
  grep -qx "token fresh" "$CALLS"
  grep "branch_protections" "$CALLS" | grep -q '"enable_merge_whitelist":true,"merge_whitelist_usernames":\["operator"\]'
  [[ "$output" != *fresh* ]]
  : >"$CALLS"
  FAKE_ROBOT=yes FAKE_TOKEN=good with_functions "$robot_functions; ensure_robot"
  [ "$status" -eq 0 ]
  ! grep -qE "admin/users|create secret|tokens" "$CALLS"
}

@test "an interrupted robot receives another token" {
  for token in "" old; do
    : >"$CALLS"
    FAKE_ROBOT=yes FAKE_TOKEN=$token with_functions "$robot_functions; ensure_robot"
    [ "$status" -eq 0 ]
    ! grep -q "admin/users" "$CALLS"
    grep -qx "token fresh" "$CALLS"
  done
}

@test "the changes of the release tests can be undone" {
  with_git_server
  printf 'image: example.com/shop:1.0.0@sha256:%064d\nrelease:\n  dependsOn: [x]\n' 1 >"$STERNWAY_WORK/environments/local/appointments.yaml"
  with_functions 'push_platform initial'
  before=$(in_git environments/local/appointments.yaml)
  with_functions 'source "${1%/*}/releases.sh"; test_limits "readySeconds: 90"; test_limits "readySeconds: 60"; set_in_git appointments "$ a replicas: 0"'
  [ "$status" -eq 0 ]
  [[ "$(in_git environments/local/appointments.yaml)" == *$'\n'"release:"$'\n'"  limits: {readySeconds: 60}"$'\n'"  dependsOn: [x]"$'\n'"replicas: 0" ]]
  with_functions 'source "${1%/*}/releases.sh"; set_in_git appointments "/^replicas: /d"; set_in_git appointments "/^  limits: /d"'
  [ "$(in_git environments/local/appointments.yaml)" = "$before" ]
}
