# shellcheck shell=bash
# shellcheck disable=SC2154

seconds_until() {
  local limit=$1 start=$SECONDS
  shift
  until "$@"; do
    [ $((SECONDS - start)) -lt "$limit" ] || return 1
    sleep 1
  done
  printf '%s' $((SECONDS - start))
}

check() {
  local limit=$1 description=$2 elapsed
  shift 2
  elapsed=$(seconds_until "$limit" "$@") || fail "$description: not true after $limit seconds"
  printf 'ok  %-58s %3s s\n' "$description" "$elapsed"
}

traefik_replicas_are() { [ "$(k -n traefik get deployment traefik -o jsonpath='{.spec.replicas}')" = "$1" ]; }

set_traefik_replicas_in_git() {
  local replicas=$1 copy
  copy=$(mktemp -d)
  git clone -q "http://127.0.0.1:3000/$repository.git" "$copy"
  sed -i "s/^          replicas: .*/          replicas: $replicas/" "$copy/platform/applications/traefik.yaml"
  git -C "$copy" -c user.name=operator -c user.email=operator@sternway.invalid commit -qam "test: use $replicas copies of Traefik"
  git -C "$copy" push -q origin HEAD:main || { sleep 1; set_traefik_replicas_in_git "$replicas"; }
}

secret_is_absent_from_state() {
  local password
  password=$(k -n "$1" get secret "$2" -o jsonpath='{.data.password}')
  ! grep -qF -e "$password" -e "$(base64 -d <<<"$password")" "$state"/*.tfstate
}

api() {
  curl -fsS --max-time 10 -H 'Host: appointments.localhost' -H 'Content-Type: application/json' \
    "http://$node:30080$1" "${@:2}" 2>/dev/null
}

prometheus() {
  k get --raw "/api/v1/namespaces/observation/services/prometheus:9090/proxy/api/v1/query?query=$(jq -rn --arg query "$1" '$query | @uri')" |
    jq -r '.data.result[0].value[1] // "none"'
}

copies_are_measured() {
  [ "$(prometheus 'count(up{application="appointments", version!="", digest!=""} == 1)')" = "$(k -n appointments get deployment appointments -o jsonpath='{.spec.replicas}')" ]
}

requests_arrive() {
  [ "$(prometheus 'sum(rate(http_requests_total{application="appointments"}[30s])) > bool 2')" = 1 ]
}

errors_of() {
  prometheus "floor(sum(increase(http_requests_total{application=\"appointments\",version=\"$1\",status=~\"5..\"}[1m])) or vector(0))"
}

has_no_errors() { [ "$(errors_of "$1")" = 0 ]; }

has_many_errors() { [ "$(errors_of "$1")" -ge 10 ]; }

running_version() { k -n appointments get deployment appointments -o jsonpath='{.spec.template.metadata.labels.app\.kubernetes\.io/version}'; }

start_broken_version() {
  local image
  image=$(k -n appointments get deployment appointments -o jsonpath='{.spec.template.spec.containers[0].image}')
  sed "s|IMAGE|$image|" "$work/tests/broken-version.yaml" | k apply -f - >/dev/null
  k -n appointments wait --for=condition=Ready pod/appointments-broken --timeout=120s >/dev/null
}

stop_broken_version() { k -n appointments delete pod appointments-broken --ignore-not-found >/dev/null; }

dashboard_is_only_for_reading() {
  local grafana="http://$node:30080" data='{"name":"other","type":"prometheus","url":"http://argocd-server.argocd","access":"proxy"}'
  curl -fsS -H 'Host: grafana.localhost' "$grafana/api/dashboards/uid/versions" | jq -e '.dashboard.title == "Sternway"' >/dev/null &&
    [[ "$(curl -s -o /dev/null -w '%{http_code}' -H 'Host: grafana.localhost' -H 'Content-Type: application/json' -d "$data" "$grafana/api/datasources")" == 40[13] ]]
}

grafana_runs_one_plugin() {
  local plugins
  plugins=$(k -n observation exec deploy/grafana -- ps -o args | grep -o '/gpx_[a-z_-]*' | sort -u)
  [[ "$plugins" == /gpx_grafana-prometheus-datasource* && "$plugins" != *$'\n'* ]]
}

book_appointment() {
  local person day professional client
  person="verify-$(date +%s)-$RANDOM"
  day=$(date -d "@$(($(date +%s) + 30 * 86400))" +%F)
  professional=$(api /professionals -d '{"name":"Verification","work_days":[0,1,2,3,4,5,6]}' | jq -er .id)
  client=$(api /clients -d "{\"name\":\"Verification\",\"email\":\"$person@example.com\"}" | jq -er .id)
  api /appointments -d "{\"professional_id\":$professional,\"client_id\":$client,\"start\":\"${day}T09:00\"}" | jq -er .id
}

appointment_exists() { [ "$(api "/appointments/$1" | jq -r .status)" = scheduled ]; }

api_restarts() {
  k -n appointments get pods -l app.kubernetes.io/name=appointments \
    -o jsonpath='{range .items[*]}{.metadata.name}={.status.containerStatuses[0].restartCount} {end}'
}

gitea_reaches() {
  k -n gitea exec gitea-0 -- nc -z -w 3 "$1" "$2" >/dev/null 2>&1
}

database_is_closed_to_others() {
  gitea_reaches appointments.appointments.svc.cluster.local 80 &&
    ! gitea_reaches appointments-database.appointments.svc.cluster.local 5432
}

controller_may() { [ "$(k auth can-i "$@" --as system:serviceaccount:sternway:sternway 2>/dev/null)" = yes ]; }

controller_has_only_its_permissions() {
  local namespace
  controller_may list deployments.apps -n appointments &&
    controller_may create releasechecks.sternway.internal -n appointments || return 1
  for namespace in appointments gitea argocd sternway; do
    ! controller_may get secrets -n "$namespace" || return 1
    ! controller_may list secrets -n "$namespace" || return 1
    ! controller_may patch deployments.apps -n "$namespace" || return 1
    ! controller_may update deployments.apps -n "$namespace" || return 1
  done
  ! controller_may create pods -n appointments && ! controller_may create pods/exec -n appointments &&
    ! controller_may update releasepolicies.sternway.internal -n appointments && ! controller_may list pods -n gitea
}

robot_answer() {
  local token
  token=$(k -n sternway get secret sternway-git -o jsonpath='{.data.token}' | base64 -d)
  printf 'header = "Authorization: token %s"\n' "$token" |
    curl -s -o /dev/null -w '%{http_code}' --config - -H 'Content-Type: application/json' "$@"
}

robot_writes_only_versions() {
  local content='{"branch":"main","message":"test","content":"eA=="}'
  [ "$(robot_answer -d "$content" "$gitea_api/repos/$repository/contents/platform/robot.yaml")" = 403 ] &&
    [ "$(robot_answer -d "$content" "$gitea_api/repos/$repository/contents/charts/robot.yaml")" = 403 ] &&
    [ "$(robot_answer -d '{"name":"other"}' "$gitea_api/user/repos")" = 403 ] &&
    [ "$(robot_answer -X DELETE "$gitea_api/repos/$repository/branch_protections/main")" = 403 ]
}

remove_test_branch() {
  local pull
  for pull in $(gitea_curl "$gitea_api/repos/$repository/pulls?state=open" | jq '.[] | select(.head.ref == "robot-test") | .number'); do
    gitea_curl -X PATCH -H 'Content-Type: application/json' -d '{"state":"closed"}' "$gitea_api/repos/$repository/pulls/$pull" >/dev/null
  done
  gitea_curl -X DELETE "$gitea_api/repos/$repository/branches/robot-test" >/dev/null 2>&1 || true
}

pull_can_be_merged() { [ "$(gitea_curl "$1" | jq .mergeable)" = true ]; }

robot_cannot_merge() {
  local pulls="$gitea_api/repos/$repository/pulls" number answer file="$gitea_api/repos/$repository/contents/charts/robot-test.yaml"
  remove_test_branch
  [ "$(robot_answer -d '{"branch":"main","new_branch":"robot-test","message":"test","content":"eA=="}' "$file")" = 201 ] &&
    [ "$(robot_answer -d '{"title":"test","head":"robot-test","base":"main"}' "$pulls")" = 201 ] || return 1
  number=$(gitea_curl "$pulls?state=open" | jq '.[] | select(.head.ref == "robot-test") | .number')
  for _ in $(seq 20); do
    ! pull_can_be_merged "$pulls/$number" || break
    sleep 1
  done
  pull_can_be_merged "$pulls/$number" || return 1
  answer=$(robot_answer -d '{"Do":"merge"}' "$pulls/$number/merge")
  remove_test_branch
  [ "$answer" = 405 ] && ! gitea_curl "$file?ref=main" >/dev/null 2>&1
}

policy_is_refused() {
  ! k apply --dry-run=server -f - >/dev/null 2>&1 <<POLICY
{"apiVersion":"sternway.internal/v1alpha1","kind":"ReleasePolicy","metadata":{"name":"wrong","namespace":"appointments"},"spec":{"deployment":"appointments",$1}}
POLICY
}

wrong_policies_are_refused() {
  ! policy_is_refused '"limits":{}' &&
    policy_is_refused '"limits":{"minimumRequests":0}' &&
    policy_is_refused '"limits":{"errorPercent":-5}' &&
    policy_is_refused '"limits":{"errorPercent":100}' &&
    policy_is_refused '"limits":{"observeSeconds":60,"warmUpSeconds":60}' &&
    policy_is_refused '"limits":{"observeSeconds":600}' &&
    policy_is_refused '"rollback":{"file":"platform/images.yaml"}' &&
    policy_is_refused '"rollback":{"file":"environments/../platform/images.yaml"}' &&
    policy_is_refused '"measurements":{"requests":"up} or vector(0"}'
}

running_version_has_a_check() {
  [ "$(k -n appointments get releasechecks -o json | jq -r '.items | sort_by(.spec.startedAt) | last | .spec.image')" = \
    "$(k -n appointments get deployment appointments -o jsonpath='{.spec.template.spec.containers[0].image}')" ]
}

verdicts_are_measured() { [ "$(prometheus 'count(sternway_release_check_started_seconds{app="appointments"}) > bool 0')" = 1 ]; }

verify() {
  local appointment restarts version
  take_lock
  open_gitea

  check 30 "Argo CD answers at its address" address_answers argocd.localhost /healthz
  check 30 "Gitea answers at its address" address_answers git.localhost /api/healthz
  check 5 "Terraform state does not have the Git password" secret_is_absent_from_state gitea gitea-operator
  check 5 "Terraform state does not have the database password" secret_is_absent_from_state appointments appointments-database
  check 30 "The API answers at its address" address_answers appointments.localhost /readyz
  check 30 "Only the API reaches the database" database_is_closed_to_others

  check 60 "Each copy is measured with its version" copies_are_measured
  check 60 "Synthetic requests arrive" requests_arrive
  check 30 "The dashboard is only for reading" dashboard_is_only_for_reading
  check 30 "Grafana runs only the Prometheus plugin" grafana_runs_one_plugin

  check 30 "The controller has only its permissions" controller_has_only_its_permissions
  check 30 "In Git, the controller writes only in environments" robot_writes_only_versions
  check 60 "The controller cannot merge a change of the platform" robot_cannot_merge
  check 30 "A policy with wrong limits is refused" wrong_policies_are_refused
  check 60 "The running version has a check" running_version_has_a_check
  check 60 "The verdicts reach Prometheus" verdicts_are_measured

  version=$(running_version)
  check 120 "Version $version has no errors" has_no_errors "$version"
  trap 'stop_broken_version; close_gitea' EXIT
  start_broken_version
  check 90 "The errors of a broken version are measured" has_many_errors broken
  check 5 "None of them is in version $version" has_no_errors "$version"
  stop_broken_version
  trap close_gitea EXIT

  appointment=$(book_appointment) || fail "the API did not book an appointment."
  restarts=$(api_restarts)
  k -n appointments delete pod appointments-database-0 >/dev/null
  check 180 "The appointment survives a restart of the database" appointment_exists "$appointment"
  [ "$(api_restarts)" = "$restarts" ] || fail "the API restarted because of the database: $restarts became $(api_restarts)"
  k -n appointments delete pods -l app.kubernetes.io/name=appointments >/dev/null
  check 180 "The appointment survives a restart of the API" appointment_exists "$appointment"

  k -n traefik scale deployment traefik --replicas=3 >/dev/null
  check 60 "A manual change returns to what Git says" traefik_replicas_are 1

  set_traefik_replicas_in_git 2
  check 60 "A commit reaches the cluster" traefik_replicas_are 2
  set_traefik_replicas_in_git 1
  check 60 "A second commit undoes the first" traefik_replicas_are 1

  say "All checks passed"
}
