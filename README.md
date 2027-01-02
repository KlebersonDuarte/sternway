# Sternway

A local deployment platform that publishes a version from Git, measures it with real requests and, when it is bad, undoes it with a commit that says why.

*Sternway* is the movement of a ship backwards.

> **Status:** a real API with PostgreSQL runs on the platform. A commit exchanges its version without losing requests, and the cluster always returns to what Git says. Synthetic requests arrive all the time, and a dashboard shows errors and response time by version. A controller in Go measures each new version, and a bad one goes back alone to the last approved one, through a commit with the reason and the numbers. In doubt, nothing is undone and a person is told why.

## Run it

You need Docker with 8 GB of memory. Everything else runs in a container with fixed versions.

```sh
docker compose run --rm platform up
```

| Address | What it is | User |
|---|---|---|
| http://appointments.localhost:4200/docs | [appointments-api](https://github.com/KlebersonDuarte/appointments-api), the application being published | |
| http://grafana.localhost:4200/d/versions?kiosk | Dashboard with the course of each version, only for reading | |
| http://argocd.localhost:4200 | Argo CD | `admin` |
| http://git.localhost:4200 | Git server that commands the cluster | `operator` |

The passwords are random for each cluster:

```sh
docker compose run --rm platform password argocd
docker compose run --rm platform password git
```

| Command | Does |
|---|---|
| `up` | Creates what is missing or turns on what is stopped. Safe to repeat or interrupt |
| `stop` | Turns off and keeps the data |
| `down` | Removes the cluster, its data and its state |
| `status` | Applications, last verdicts, memory and addresses |
| `verify` | Checks the platform in the real cluster |
| `verify returns` | Publishes six bad versions and checks that each one goes back, in about 15 minutes |
| `verify holds` | Takes away the database, the numbers, the requests and the permission, and checks that nothing is undone, in about 20 minutes |
| `publish <application> <image>` | Writes a new version of the application in Git. With `--irreversible`, this version is never undone alone |
| `recheck <application>` | Checks again a version that was held |
| `sync` | Sends `platform/` and `charts/` to the Git server of the cluster |
| `kubectl` | Runs `kubectl` in this cluster only |

## How it works

```mermaid
flowchart LR
  TF[Terraform] -.->|creates once| ARGO & GIT
  subgraph Local Kubernetes cluster
    GIT[(Gitea)] -->|what should run| ARGO[Argo CD]
    ARGO -->|installs and corrects| GW[Traefik with Gateway API]
    ARGO -->|exchanges versions| API[appointments-api, two copies]
    GW --> API --> DB[(PostgreSQL)]
    TRAFFIC[sternway traffic] -->|synthetic requests| GW
    API -->|errors and time by version| PROM[(Prometheus)] --> GRAF[Grafana]
    PROM -->|evidence| SW[sternway controller]
    API -.->|which version is running| SW
    SW -->|verdict| CHECK[(ReleaseCheck)]
    SW ==>|commit that undoes a bad version| GIT
  end
  USER[Browser] -->|127.0.0.1:4200| GW
```

**Terraform stops where Git starts.** It creates only what must exist before Git can command: the cluster, Argo CD, the Git server and its password. Argo CD installs the rest from [`platform/`](platform). No object has two owners.

**The Git server lives in the cluster.** The controller writes commits there. This way it needs no GitHub token and does not write in this repository. `up` sends the settings to it, and keeps the published version of each application.

**The state is not in this folder.** The Terraform state has the key of the cluster, so it stays in the Docker volume `sternway-state`. The passwords do not enter the state: they are ephemeral values sent to a write-only attribute.

**One chart for any application.** [`charts/web-service`](charts/web-service) knows nothing about this API. A schema refuses an image without digest, an unknown field or zero copies before they reach the cluster. The database has its own chart, and a network rule lets only the API reach it.

**A new version waits outside until it is ready.** The old copies keep answering while the new ones download, prepare the tables and pass the check. An image that does not exist never receives a request.

**The version comes from the platform, not from the application.** The chart writes the tag and the beginning of the digest on each copy, and Prometheus adds them to every measurement. The application needs no code for it, and two images with the same tag stay apart.

**Requests that never stop.** `sternway traffic`, in Go, enters by the same door as a person. It asks for free times, books, tries to take the same time twice and cancels, always with the same two invented people. When the API is slow it limits the requests that wait, and counts the ones it skipped.

**Each version receives a verdict.** A change of image opens a `ReleaseCheck`, and every 15 seconds `sternway controller` reads the copies, the database and Prometheus:

| Verdict | When, with the default limits |
|---|---|
| `Passed` | 2 minutes ready, with 50 requests or more and no reason to reject |
| `Rejected` | Two readings in a row, of different requests, with more than 5% of errors, or with 95% of the requests above 500 ms. Also when a copy restarts twice or is not ready in 3 minutes |
| `Held` | It cannot be blamed or there is no evidence: the database is down, Prometheus does not answer, few requests arrived, the cluster has no room, the registry does not answer, it fails and recovers, or the last approved version already had a problem of the same size |
| `RolledBack` | It was rejected, and the commit that undoes it is in Git |
| `Superseded` | A newer version arrived first |

The decision is a function without Kubernetes or Prometheus ([`internal/verdict`](internal/verdict)), so each failure is a test of milliseconds. An empty or strange answer from Prometheus means "no evidence", never "no errors". The limits belong to each application, in a `ReleasePolicy`, and Kubernetes refuses the ones that make no sense. The controller cannot read secrets or change a Deployment, and `verify` proves it.

**A bad version goes back through Git.** Going back directly in the cluster would not last, because Argo CD would put the bad version again. So the controller commits:

```text
revert: return appointments to 1.1.0

Version broken was rejected. 100.0% of the answers are errors. ...

Release-Check: appointments/appointments-20270101-120000
```

- It changes only the line `image:`, and only if Git still asks for the bad version. Other changes made at the same moment stay, and a version published by a person wins.
- The last line identifies the check. If the controller stops between the commit and the record, it finds the commit and does not repeat it.
- It goes to the last **approved** version, skipping the ones that were never approved or that failed later.
- Before the commit it reads the history of the file, back to that version. If one of the versions in between changed the database, it stops, even when the controller was off and never saw it.
- If Git is down, the verdict is already recorded and the commit waits for it.
- If the cluster is late to receive the commit, it waits. The same version is checked again only when Git asks for it again.

It stops and calls a person (`Held`) when there is no approved version, when the version that returned is also bad, when Git refuses, or when a version was published with `--irreversible`, because the old code may not understand the new data. `recheck` measures a held version again and keeps its history. An application without `rollback` in its settings receives only the verdict.

**The robot has little power.** Its user in Git is not an administrator, and the branch is protected: it writes in `environments/` and nowhere else, and it cannot merge a pull request. Its token is created by `up` and is not in Git or in the Terraform state.

**Prometheus sees little.** Its permission is to list the copies in the declared namespaces. It has no public address, and only Grafana and the controller reach it. Grafana has no users, so there is no password and nothing to change by hand.

## Before you run it

- The container receives the Docker socket, which gives control over Docker. It is how kind creates a cluster. The commands act only on what is named `sternway`, and refuse to start beside another kind cluster.
- etcd does not wait for the disk, because a slow SSD stopped the cluster in the tests. After a power cut the cluster may need `down` and `up`, which removes its Git history.
- If the whole computer becomes slow, a good version can look slow and go back. The one that returns will also look slow, so it is held for a person. It does not alternate.
- Everything listens on `127.0.0.1`, without HTTPS. This is a local laboratory, not a production installation.

## Tests

```sh
docker compose run --rm checks
```

Shell, Terraform, charts, manifests and every refusal of the command, with a false Docker. The Go tests run with `docker build --target tests -t sternway-tests . && docker run --rm sternway-tests`. CI also creates the whole platform from zero, creates it again to prove that nothing changes, and runs `verify`, which puts a broken version beside the good one to prove that their errors do not mix, books an appointment and restarts the database and the API. Then it exchanges versions while requests arrive and none can fail ([`tests/publication.sh`](tests/publication.sh)). Two jobs test the decisions ([`toolbox/releases.sh`](toolbox/releases.sh)). One publishes versions that are broken, slow, falling, never ready, without a database and without an image, stops Git in the middle of a return, and compares Git, Argo CD and the cluster after each one. The other stops the database, Prometheus and the requests, hangs the database, publishes an image from a registry that does not answer, takes away the permission of the robot, and no commit can appear without proof. Another stops the command in the middle, removes the cluster from outside and turns it off, and `up` has to recover each time ([`tests/interruptions.sh`](tests/interruptions.sh)).

## Versions

Kubernetes 1.37 in kind 0.33 · Argo CD 3.6 · Terraform 1.17 · Helm 4.3 · Traefik 3.8 with Gateway API 1.7 · Gitea 29 · PostgreSQL 16 · Prometheus 3.17 · Grafana 13.4 · Go 1.27. Images are fixed by digest.

## License

[Apache License 2.0](LICENSE)
