# NoGraph on K3s

The whole platform on a single-node K3s cluster, one Pod per component, in
the `nograph` namespace. Plain YAML put together by Kustomize; `kubectl` is
all it needs.

| File | What |
| --- | --- |
| `kustomization.yaml` | Puts it together: the shared ConfigMap, the Secret from `secrets.env`, and every image's tag |
| `secrets.env.example` | What `secrets.env` must hold |
| `namespace.yaml` | The namespace, enforcing the `restricted` Pod Security Standard |
| `storageclass.yaml` | `local-path-retain`: K3s's local-path storage, keeping data when a claim is deleted |
| `postgres.yaml` | Postgres, the three databases on one volume; `../postgres/init.sql` creates them |
| `rabbitmq.yaml`, `rabbitmq.conf` | RabbitMQ, on a volume, with a fixed node name |
| `redis.yaml` | Redis, nothing on disk |
| `auth.yaml`, `forum.yaml`, `chat.yaml` | Each service and its migrations |
| `ingress.yaml` | `auth.` / `forum.` / `chat.nograph.cc` to the three services, HTTPS only |
| `server/traefik-config.yaml` | K3s's Traefik: Let's Encrypt, a volume for the certificates, real client addresses. Copied to the server, not applied with the rest |
| `server/deployer.yaml` | The account the Deploy workflow uses, and what it may do. Applied once, by hand |
| `networkpolicy.yaml` | Which pod may connect to which |
| `backup.yaml` | Nightly `pg_dump` of the three databases to S3 |
| `deploy.sh` | Upgrades the cluster to what is here, and goes back if that fails |
| `monitoring/` | Prometheus and Grafana, in namespaces of their own. Applied by hand, apart from the rest: [Monitoring](#monitoring) |
| `pawpulse/` | The agent that tells the external probe, `../probe/`, whether the Services have a ready pod. Applied by hand: [External checks](#external-checks) |

Only Traefik is reachable from outside, on 80 and 443. The gRPC ports,
Postgres, Redis and RabbitMQ are reachable inside the cluster alone, and
`networkpolicy.yaml` narrows that to the pods that use them.

## First deploy

The images must be public on GHCR, DNS must point the three hosts at the
server, and the tunnel to the API must be open
(`ssh -N -L 6443:127.0.0.1:6443 ubuntu@<server>`).

```sh
cp deploy/k3s/secrets.env.example deploy/k3s/secrets.env   # fill in every value
kubectl apply -k deploy/k3s
kubectl -n nograph get pods -w
```

Postgres and RabbitMQ start first. Each service waits for Postgres
(`Init:0/2`), runs its migrations (`Init:1/2`) and starts. Within a minute or
two all six are `1/1 Running`. Then:

```sh
for svc in auth forum chat; do curl -sk "https://$svc.nograph.cc/readyz"; echo; done
```

Each answers `"status":"ready"` with the deployed tag as its `version`. `-k`
because the certificate is from Let's Encrypt's staging service at first.

Then run a backup by hand rather than waiting for 03:00 (see Backups).

## Certificates

`ingress.yaml` asks the `letsencrypt-staging` resolver first: its
certificates are not trusted, but a mistake there costs nothing against
Let's Encrypt's rate limits. Once all three hosts have one:

```sh
kubectl -n kube-system logs deploy/traefik | grep -i acme    # no errors
echo | openssl s_client -connect auth.nograph.cc:443 -servername auth.nograph.cc 2>/dev/null | openssl x509 -noout -issuer
```

shows a `(STAGING)` issuer. Change the annotation in `ingress.yaml` to
`letsencrypt` and apply again; Traefik fetches the real certificates, and
renews them, by itself.

Plain HTTP on port 80 answers the ACME challenge and otherwise redirects to
HTTPS. Traefik keeps its account and certificates in `/data/acme.json` on a
volume of its own in `kube-system`.

## Upgrading

The images are tagged with the last commit that changed `services/`, which
is all they are built from: a commit that leaves `services/` alone needs no new
images, and keeps the tag it had. Once CI has passed on a push to `main`, the
`Images` workflow (`.github/workflows/images.yml`) builds and pushes the six
linux/arm64 images for that tag, unless GHCR has them already. When its run
for the commit you want has finished:

1. Set the tag, and get that onto `main`. This is the change to review: `main`
   says what production runs.

   ```sh
   tag=$(deploy/build-images.sh --list | head -n 1); tag=${tag##*:}
   sed -i -E "s/newTag: [0-9a-f]{12}(-dirty)?$/newTag: $tag/" deploy/k3s/kustomization.yaml
   ```

2. On GitHub, **Actions → Deploy → Run workflow**, on `main`. Only the
   repository's owner can, and nothing else starts it.

The run checks that the images exist and were built from `main`, shows what
would change, applies it with chat before forum, and asks each service's
public `/readyz` for the new version. If any of that fails it puts the old
version back. The run's summary page has the changes and the outcome.

It applies new image tags and stops at anything else: a changed manifest or
setting, or a `SECRETS_ENV` that differs from what the cluster has. Read what
it shows, and if all of it is meant, run it again with **All changes** ticked.
A change to `namespace.yaml` or `storageclass.yaml` it cannot apply at all; do
that by hand. "Continuous deployment", below, is how it is set up.

By hand, the same script does the same, from WSL or Linux with the tunnel open
and `secrets.env` in place:

```sh
deploy/k3s/deploy.sh      # --all-changes for more than image tags
```

A commit that is not on `main` has no images until you push them yourself,
after `docker login ghcr.io` with a token that can write packages:

```sh
deploy/build-images.sh --platform linux/arm64 --registry ghcr.io/jaaaacccccckkkk --push
```

**Chat before forum**, always. Forum relays its outbox in order, publishing
each event as mandatory: if a new forum publishes an event that only the new
chat declares a queue for, the broker returns it, it stays at the head of
the outbox, and every notification after it waits until chat catches up. So
`deploy.sh` first applies everything but forum's Deployment and Service, and
forum only once chat is running its new version.

Each Deployment rolls over without dropping requests: the new pod runs its
migrations and becomes ready before the old one stops. The old pod still
serves while the new one's migrations run, so a migration must not break the
version before it. Open WebSockets end with the old pod; clients reconnect.

### Going back

A deployment that fails goes back by itself, but `main` still names the
version that failed: fix it, or set the tag back as below, before the next run.

To leave a version that deployed and turned out bad, set the three services'
tags back, **and leave the three migrations' tags alone**. Then run Deploy.

```sh
old=<the tag before>
sed -i -E "/nograph-(auth|forum|chat)\$/{n;s/newTag: .*/newTag: $old/}" deploy/k3s/kustomization.yaml
```

Nothing undoes a migration, and an older migrations image refuses to start on
a schema newer than it knows (`no migration found for version N`), which would
keep the pod from starting. The newer one finds nothing to do, and the older
service runs on the newer schema, since no migration may break the version
before it. That holds for one version back; further back, check the migrations
in between.

### A failed migration

When a migration fails, golang-migrate marks that database dirty and refuses
to run again. The old pod goes on serving, but a new one, after a reboot for
instance, cannot start until this is repaired. With the tunnel open, as the
cluster's admin, here for chat:

```sh
kubectl -n nograph exec postgres-0 -- psql -U nograph -d nograph_chat -c 'SELECT * FROM schema_migrations'
```

`version` is the migration that failed. Postgres runs each file as one
transaction, so nothing of it is left, unless the file commits part way or
uses `CONCURRENTLY`: then undo by hand what it did. Then go back to the version
before it, the last that succeeded:

```sh
kubectl -n nograph exec postgres-0 -- psql -U nograph -d nograph_chat -c 'UPDATE schema_migrations SET version = <N-1>, dirty = false'
```

Fix the migration, let `Images` build it, and deploy that.

## Continuous deployment

The Deploy workflow (`.github/workflows/deploy.yml`) reaches the cluster
through [Tailscale](https://tailscale.com): the runner joins the tailnet for
the length of the job and may open one port on the server, the Kubernetes
API's. The security group stays as it is, with nothing new open to the
internet. What keeps everyone else out is not in the workflow file, which
anyone with write access could edit on a branch, but in these settings:

- The `production` environment admits `main` only, and holds the secrets.
- Tailscale admits only a job of that environment and that file on `main`.
- The cluster account can apply this deployment and nothing more. It cannot
  delete, reach another namespace, or change the namespace's own label, which
  is what refuses privileged pods.
- `main` takes changes only with the owner's review.

Within that, the job runs only when the repository's owner started it: a run
somebody else starts, or re-runs, is skipped.

### Setting it up

Once, with the tunnel open and `gh` signed in as the owner.

1. **The environment**, before the workflow first runs, as GitHub would
   otherwise create it open to every branch: Settings → Environments →
   `production`, with deployment branches limited to `main`.

2. **The cluster account:**

   ```sh
   kubectl apply -f deploy/k3s/server/deployer.yaml
   kubectl -n nograph-deploy get secret deployer-token -o jsonpath='{.data.token}' | base64 -d | gh secret set K3S_TOKEN --env production
   gh variable set K3S_CA --env production --body "$(kubectl -n nograph-deploy get secret deployer-token -o jsonpath='{.data.ca\.crt}')"
   gh secret set SECRETS_ENV --env production < deploy/k3s/secrets.env
   ```

   `SECRETS_ENV` is a copy: whenever `secrets.env` changes, set it again.

3. **Tailscale's access rules** (admin console → Access controls). A new
   tailnet lets every device reach every other, so this replaces that rule
   rather than adding to it. Saving fails if the tests at the end do not hold.

   ```json
   {
     "tagOwners": {
       "tag:nograph-server": ["autogroup:admin"],
       "tag:nograph-deploy": ["autogroup:admin"]
     },
     "acls": [],
     "grants": [
       {"src": ["tag:nograph-deploy"], "dst": ["tag:nograph-server"], "ip": ["tcp:6443"]}
     ],
     "tests": [
       {"src": "tag:nograph-deploy", "proto": "tcp", "accept": ["tag:nograph-server:6443"], "deny": ["tag:nograph-server:22", "tag:nograph-server:443"]}
     ]
   }
   ```

   If the tailnet has other devices that talk to each other, keep them working
   with a grant of their own, such as
   `{"src": ["autogroup:member"], "dst": ["autogroup:self"], "ip": ["*"]}`.

4. **The server**, over SSH. It prints a link to sign in with. `accept-dns`
   stays off so that Tailscale leaves the node's DNS, and with it the
   cluster's, alone:

   ```sh
   curl -fsSL https://tailscale.com/install.sh | sh
   sudo tailscale up --advertise-tags=tag:nograph-server --accept-dns=false --hostname=nograph
   tailscale ip -4
   ```

   ```sh
   gh variable set K3S_HOST --env production --body <that address>
   ```

5. **The runner's way in** (admin console → Settings → Trust credentials →
   Credential → OpenID Connect):

   | Field | Value |
   | --- | --- |
   | Issuer | GitHub Actions |
   | Subject | `repo:JAAAACCCCCCKKKK@187427463/NoGraph@1407379700:environment:production` |
   | Custom claim `workflow_ref` | `JAAAACCCCCCKKKK/NoGraph/.github/workflows/deploy.yml@refs/heads/main` |
   | Scope | Auth Keys: Write, with the tag `tag:nograph-deploy` |

   It stores no secret anywhere. The two values it shows only name it:

   ```sh
   gh variable set TS_CLIENT_ID --env production --body <client ID>
   gh variable set TS_AUDIENCE --env production --body <audience>
   ```

6. **`main`'s ruleset** (Settings → Rules): require a pull request with one
   approval and a review from code owners (`.github/CODEOWNERS`), with
   repository admins allowed to bypass it.

Then run Deploy once without changing a tag. It goes all the way to the
cluster and answers "Nothing to deploy", or shows how the cluster or
`SECRETS_ENV` differs from `main`.

### Taking it away

Any one of these stops it: deleting the trust credential in Tailscale,
deleting the `production` environment, or revoking the cluster account's token
with `kubectl -n nograph-deploy delete secret deployer-token`. After the last,
step 2 issues a new one.

`deploy.yml` pins kubectl, which works with a K3s one minor version older or
newer. Raise it when you upgrade K3s.

## Backups

Every day at 03:00 UTC `postgres-backup` dumps the three databases with
`pg_dump -Fc` and uploads them to `daily/<time>/<database>.dump`; on Sundays
to `weekly/<time>/` as well. The bucket's lifecycle rules delete them; the
IAM user can only add.

```sh
kubectl -n nograph create job --from=cronjob/postgres-backup backup-$(date +%s)
kubectl -n nograph logs -f job/<that name> -c dump      # then -c upload
```

To restore one, fetch it with credentials that can read the bucket (the
backup's cannot), then:

```sh
kubectl -n nograph exec postgres-0 -- createdb -U nograph restore_drill
kubectl -n nograph exec -i postgres-0 -- pg_restore -U nograph -d restore_drill --no-owner < nograph_forum.dump
kubectl -n nograph exec postgres-0 -- psql -U nograph -d restore_drill -c '\dt'
kubectl -n nograph exec postgres-0 -- dropdb -U nograph restore_drill
```

Restoring over a live database means stopping its service first
(`kubectl -n nograph scale deployment/forum --replicas=0`), dropping and
recreating the database, restoring, and scaling back to 1.

## Monitoring

Prometheus collects every 30 seconds and keeps 15 days, 4 GiB at most;
Grafana shows it, and mails an alert when something goes wrong. Both are
reached through Tailscale alone: Grafana on 8443, and Prometheus's own pages,
for its targets and configuration, on 9443.

| File in `monitoring/` | What |
| --- | --- |
| `kustomization.yaml` | Puts it together, and pins every image |
| `secrets.env.example` | What `secrets.env` must hold |
| `namespace.yaml` | `monitoring`, `restricted` like `nograph`; `monitoring-node`, privileged, for node-exporter alone |
| `prometheus.yaml`, `prometheus.yml` | Prometheus on a 5 Gi volume, its read-only access, and what it collects from where |
| `kube-state-metrics.yaml` | Pods, restarts, deployments, the backup's last success, as metrics |
| `node-exporter.yaml` | The node's CPU, memory and filesystems, from the host's `/proc`, `/sys` and `/` |
| `postgres-exporter.yaml`, `redis-exporter.yaml` | Postgres's and Redis's own statistics |
| `grafana.yaml`, `grafana/` | Grafana on a 1 Gi volume; its data source, dashboards and alert rules come from `grafana/` |
| `networkpolicy.yaml` | Who may connect to whom in the two namespaces |

It collects from: the kubelet's cAdvisor (each container's CPU, memory and
network), kube-state-metrics, node-exporter, Traefik (requests, status codes
and open connections per service; certificate expiry), RabbitMQ's own
endpoint on 15692 (totals, and each queue), postgres-exporter,
redis-exporter, auth, forum and chat themselves (below), and the external
probe ([External checks](#external-checks)). The
`networkpolicy.yaml` beside this README has four policies for it, the only
openings into `nograph` from outside it.

It is not part of `kubectl apply -k deploy/k3s`: the Deploy workflow never
applies it and its account has no rights here, because Prometheus and
kube-state-metrics read the whole cluster. Prometheus may read nodes and the
kubelet's metrics, but not `nodes/proxy`, which would let it run commands in
any pod. Always apply it with `--server-side`: a plain `kubectl apply` keeps a
copy of each object in an annotation of at most 256 KiB, and the node
dashboard is larger.

### What the services report

Each replica of auth, forum and chat serves `/metrics` on `METRICS_PORT`,
9091 in `nograph-config`. The port is on the pods only, named `metrics`, and
not on their Services: Prometheus lists the pods in `nograph` (a Role there
lets it) and scrapes each one, job `nograph`, labelled `service` and `pod`.
`metrics-from-prometheus` in `networkpolicy.yaml` lets Prometheus alone
connect. Which routes are called, how often and how slowly is nobody's
business outside the cluster.

| Metric | Labels | From |
| --- | --- | --- |
| `nograph_build_info` | `version`, `go_version` | all three |
| `nograph_http_requests_total`, `nograph_http_request_duration_seconds` | `method`, `route` (chi's route template, never the path), `code` | all three |
| `nograph_grpc_server_handled_total`, `nograph_grpc_server_handling_seconds` | `method`, `code` | all three |
| `nograph_grpc_client_handled_total`, `nograph_grpc_client_handling_seconds` | `method`, `code` | forum, chat |
| `nograph_ratelimit_rejections_total`, `nograph_ratelimit_errors_total` | `scope` | all three |
| `nograph_websocket_connections`, `nograph_websocket_disconnects_total` | `code` (the close code) | forum, chat |
| `nograph_amqp_consumer_up`, `nograph_amqp_messages_total` | `consumer` (the queue), `outcome` | forum, chat |
| `nograph_outbox_published_total`, `nograph_outbox_publish_failures_total`, `nograph_outbox_events`, `nograph_outbox_oldest_event_age_seconds` | | auth, forum |
| `nograph_token_cache_lookups_total` | `cache` (`redis`, `negative`), `result` | auth |

Each metric's help text says what it counts; the code is in each service's
`internal/metrics`. Go's own `go_*` and `process_*` come with them. The
overview's "Services, as they report themselves" row shows them.

### Alerts

Grafana checks the rules in `grafana/alerting.yaml` every minute, and mails
what fires, and later what has recovered, to `ALERT_EMAIL_TO` in
`secrets.env`, through the SMTP server named there. Whoever deploys this gets
the mail at their own address: none of it is in git.

| Alert | When |
| --- | --- |
| Target down | Something Prometheus collects from has not answered for 5 minutes, or postgres-exporter or redis-exporter cannot reach its database |
| Consumer not subscribed | One of forum's or chat's RabbitMQ consumers has not been subscribed for 5 minutes |
| Outbox not draining | An event in auth's or forum's outbox has waited over 10 minutes |
| Server errors rising | Over 5% of a service's requests failed on the server for 5 minutes, as Traefik counts them; only with 10 requests or more in those 5 minutes |
| Container restarting | A container restarted 3 times in 30 minutes |
| Container memory near its limit | Over 90% of its memory limit for 10 minutes |
| Node memory low | Under 10% of the node's memory available for 5 minutes |
| Disk filling up | A filesystem over 80% full for 10 minutes |
| Dead letters waiting | A dead-letter queue is not empty |
| Backup overdue | No Postgres backup has succeeded for 26 hours |
| Certificate expiring | A certificate Traefik serves expires within 14 days |

Every alert, each pod or queue or disk of a rule on its own, is mailed once
when it starts firing, after 30 seconds; at most once a day while it keeps
firing, a reminder no sooner than 24 hours after the last, so never two on
one calendar day; and once when it resolves, within 5 minutes. Another alert starting or ending, even one of the same
rule, never mails it again. Should what reports an alert stop for a few
minutes, while RabbitMQ or kube-state-metrics restarts say, the alert waits
5 minutes before it counts as resolved, so that the gap does not mail it
twice; a longer gap does. When Prometheus does not answer, one
DatasourceError email says so for every rule, and the alerts already firing
stay as they are. The links in an email lead to Grafana, in the tailnet.
To quiet an alert for a while, follow its Silence link, or use Alerting,
Silences, in Grafana.

Grafana's own alerting rather than Prometheus's Alertmanager: Grafana reads
the address from its environment, which Alertmanager's configuration cannot,
and nothing more runs on a node without swap. What none of it can report is
the machine itself going down, since that takes Grafana down with it: that
is what the [external checks](#external-checks) are for.

### Setting it up

First, in TailScale's admin console:

- Under DNS, turn on MagicDNS and HTTPS certificates. The server's tailnet
  name then appears in public certificate transparency logs.
- Under Access controls, change the one policy the tailnet has, the one from
  step 3 of [continuous deployment](#continuous-deployment). Add two grants:
  one that lets the tailnet's members reach the server on 8443 for Grafana,
  and one that lets you alone reach it on 9443 for Prometheus, which has no
  login of its own. "You" is your login as the Users page shows it, such as
  `name@github` or `name@gmail.com`. Also add both ports to the ones its test
  denies the Deploy workflow. The two sections become:

  ```json
  "grants": [
    {"src": ["tag:nograph-deploy"], "dst": ["tag:nograph-server"], "ip": ["tcp:6443"]},
    {"src": ["autogroup:member"], "dst": ["tag:nograph-server"], "ip": ["tcp:8443"]},
    {"src": ["<your login>"], "dst": ["tag:nograph-server"], "ip": ["tcp:9443"]}
  ],
  "tests": [
    {"src": "tag:nograph-deploy", "proto": "tcp", "accept": ["tag:nograph-server:6443"], "deny": ["tag:nograph-server:22", "tag:nograph-server:443", "tag:nograph-server:8443", "tag:nograph-server:9443"]}
  ]
  ```

Next, install Tailscale on the device whose browser will show Grafana, and
sign in as a member of the tailnet. Leave its DNS
setting on, because only Tailscale's DNS resolves `*.ts.net` names. Don't tag
the device: a tagged device is not a member, so the grant would not cover
it. Once the grant is saved, `tailscale status` on the device lists the
server.

Then, with kubectl pointing at the cluster as its admin:

```sh
# 1. Grafana's and Prometheus's Services take the fixed addresses 10.43.0.30
#    and 10.43.0.31: make sure nothing has them.
kubectl get svc -A | grep -E ' 10\.43\.0\.3[01] ' || echo free

# 2. The secrets. Both passwords from `openssl rand -hex 24`; the root URL is
#    the server's tailnet name, https://<machine>.<tailnet>.ts.net:8443/; then
#    who gets the alerts and the SMTP server they go through, as
#    secrets.env.example describes.
cp deploy/k3s/monitoring/secrets.env.example deploy/k3s/monitoring/secrets.env

# 3. A role for postgres-exporter that reads statistics and no table. The
#    password goes through stdin, never onto a command line.
PW=$(sed -n 's/^POSTGRES_EXPORTER_PASSWORD=//p' deploy/k3s/monitoring/secrets.env)
printf "CREATE ROLE monitoring LOGIN PASSWORD '%s';\nGRANT pg_monitor TO monitoring;\n" "$PW" |
  kubectl -n nograph exec -i postgres-0 -- psql -U nograph -d postgres -v ON_ERROR_STOP=1
unset PW

# 4. The four policies in nograph, and METRICS_PORT: kubectl diff -k deploy/k3s
#    shows them as all that is new. From main, by the Deploy workflow with
#    "all changes" ticked, or by hand:
kubectl apply -k deploy/k3s

# 5. Monitoring itself.
kubectl apply --server-side -k deploy/k3s/monitoring
kubectl -n monitoring get pods; kubectl -n monitoring-node get pods
```

Last, on the server, hand the tailnet's HTTPS on 8443 to Grafana and on
9443 to Prometheus. `--bg` keeps it across restarts; 8443 and 9443 rather
than 443 stay clear of Traefik, whose load balancer takes 80 and 443 on
every address of the node. `serve`, never `funnel`: funnel is what would put
them on the internet.

```sh
sudo tailscale serve --bg --https=8443 http://10.43.0.30:3000
sudo tailscale serve --bg --https=9443 http://10.43.0.31:9090
tailscale serve status    # both: (tailnet only)
```

Grafana is then at `https://<machine>.<tailnet>.ts.net:8443`, from a device
in the tailnet: sign in as `admin` with `GRAFANA_ADMIN_PASSWORD`. Its home
page is the NoGraph overview. Prometheus's own pages are at
`https://<machine>.<tailnet>.ts.net:9443`, from your own devices: its
targets, say, at `/targets`. Without Tailscale, kubectl reaches it too:

```sh
kubectl -n monitoring port-forward svc/prometheus 9090   # http://localhost:9090/targets
```

Prometheus's Service got its fixed address after monitoring first went
live. On a cluster where it still has another, the apply refuses to change
it (a Service's address can only be set when it is made), so remove the
Service first. Grafana loses Prometheus for the few seconds
between:

```sh
kubectl -n monitoring get svc prometheus    # CLUSTER-IP not 10.43.0.31?
kubectl -n monitoring delete svc prometheus
kubectl apply --server-side -k deploy/k3s/monitoring
```

Then check that alert email goes out. This has Grafana send a test email to
`ALERT_EMAIL_TO` now, signing in as `admin` with the password and the
address from `secrets.env`; the password goes through stdin, never onto a
command line. If you have changed the admin password since (below), use
that one instead. The answer holds `"status":"success"` once the SMTP server
has taken the email, and otherwise says why not, such as
`failed to send email: dial tcp ...: i/o timeout`.

```sh
TO=$(sed -n 's/^ALERT_EMAIL_TO=//p' deploy/k3s/monitoring/secrets.env)
sed -n 's/^GRAFANA_ADMIN_PASSWORD=\(.*\)/user = "admin:\1"/p' deploy/k3s/monitoring/secrets.env |
  kubectl -n monitoring exec -i deploy/grafana -- curl -sS -K - -H 'Content-Type: application/json' \
    -d "{\"integration\":{\"uid\":\"nograph-email\",\"type\":\"email\",\"version\":\"v1\",\"settings\":{\"addresses\":\"$TO\",\"singleEmail\":true}}}" \
    http://localhost:3000/apis/notifications.alerting.grafana.app/v1beta1/namespaces/default/receivers/ZW1haWw/test
```

`ZW1haWw` is the contact point's name, `email`, in base64.

### Changing it

```sh
kubectl diff --server-side -k deploy/k3s/monitoring
kubectl apply --server-side -k deploy/k3s/monitoring
```

A change to `prometheus.yml`, a dashboard, the alert rules or `secrets.env`
rolls the pods that use it. Prometheus keeps its data across that; Grafana
keeps its users, anything saved in the UI, and which alerts are firing.

Alerts came after the rest. Monitoring set up before them needs the five
alert entries of `secrets.env.example` added to its `secrets.env` before the
next apply: Grafana does not start without them. A missing entry stops its
container from being created; an empty `ALERT_EMAIL_TO` stops Grafana with
`could not find addresses in settings`.

The alert rules are `grafana/alerting.yaml`, and like the dashboards cannot
be changed in the UI. Each is a query and a threshold: try the query in
Explore first. Grafana replaces `$NAME` in that file with the environment
variable of that name, so its templates say `.Labels` and `.Values`, not
`$labels` and `$values`. A rule taken out of the file stays in Grafana until
its uid is listed under `deleteRules`. A key Grafana does not know is ignored
without a word: `missing_series_evals_to_resolve` is snake_case, though the
keys around it are not.

The dashboards are files in `grafana/dashboards/` and cannot be saved in the
UI: change the file, or change a copy in the UI and export its JSON over the
file. `nograph.json` is our own. The other five come from grafana.com, or
from the exporter's own repository, and were changed only as far as
provisioning needs: the export-only `__inputs` and `__requires` dropped, `id`
emptied.

| File | Source | Also changed |
| --- | --- | --- |
| `node.json` | [Node Exporter Full](https://grafana.com/grafana/dashboards/1860), revision 46 | |
| `traefik.json` | [Traefik Official Standalone Dashboard](https://grafana.com/grafana/dashboards/17346), revision 9 | |
| `rabbitmq.json` | [RabbitMQ-Overview](https://grafana.com/grafana/dashboards/10991), revision 15 | |
| `postgres.json` | postgres_exporter's `postgres_mixin/dashboards/postgres-overview.json`, commit 90a293ce9649 | |
| `redis.json` | [Redis Dashboard for Prometheus Redis Exporter 1.x](https://grafana.com/grafana/dashboards/763), revision 6 | A `DS_PROM` data source variable, which its panels name and it never defined |

To upgrade a component, change its tag in `kustomization.yaml`. Keep
Prometheus on a long-term-support release line (3.13 now), and check that a
new tag is published for `linux/arm64`.

The admin password in `secrets.env` is read only when Grafana first creates
its database. To change it later:

```sh
printf '%s\n' "<new password>" |
  kubectl -n monitoring exec -i deploy/grafana -- grafana cli admin reset-admin-password --password-from-stdin
```

### What to know about it

- **About 0.5 GiB in all**, measured: Grafana 13 about 300Mi, Prometheus
  about 100Mi, the rest about 10-20Mi each. The node has no swap.
- **No network from node-exporter.** It runs in the pod's own network, so a
  policy can decide who reads it; on the host's network it would listen to
  anyone on the node. What it would report of the network is therefore the
  pod's, so those collectors are off, and the network rows of the node
  dashboard stay empty. Traffic per pod comes from cAdvisor instead: the
  overview shows Traefik's, which is nearly all the node serves. For the same
  reason the node dashboard's "nodename" is node-exporter's pod name.
- **The overview leaves out Traefik's durations.** Traefik counts forum and
  chat's WebSockets as requests lasting minutes, which swamps the rest; the
  Traefik dashboard shows them anyway.
- **The node may always connect to pods.** K3s's policy controller lets
  through connections from the node itself, as the kubelet's probes are, so
  `tailscale serve` reaches Grafana and Prometheus with no opening in
  `networkpolicy.yaml`.
  So does `kubectl port-forward`, which connects inside the pod.
- **Its volumes outlive it** (`local-path-retain`), like the others. To take
  it all away: `sudo tailscale serve --https=8443 off` and
  `sudo tailscale serve --https=9443 off` on the server,
  `kubectl delete -k deploy/k3s/monitoring`, the four policies out of
  `networkpolicy.yaml`, and `DROP ROLE monitoring` in Postgres. The services
  can keep `METRICS_PORT`: nothing else can reach it.
- **Prometheus's pages have no login.** Whoever reaches 9443 can read every
  series and run any query, and a heavy one can take its memory. That is why
  the tailnet's policy names you alone for 9443, where Grafana, which has
  its own sign-in, is open to every member. Its admin and lifecycle APIs are
  off, so nobody can delete data or reload it from there.
- **The kubelet's probes are requests too.** `/healthz` and `/readyz` are
  counted like any other route; the overview leaves them out.
- **A path no route matches** is counted as `/*`, the catch-all the health
  handler's sub-router puts under the root, or else as `unmatched`. Either
  way the label stays one value, whatever paths are tried.

## External checks

Nothing in the cluster can report the machine itself going down. Two checks
watch it from elsewhere, and mail through Gatus, an uptime checker on a
small machine of its own ([`../probe/`](../probe/README.md)):

- **From outside.** Every minute Gatus asks `https://auth.`, `forum.` and
  `chat.nograph.cc/readyz`, the way users come in: DNS, the certificate,
  Traefik and the service. After five failures in a row, five minutes, it
  mails.
- **From inside.** pawpulse, one pod per node, counts the ready pods of
  eight Services: the six in `nograph`, Grafana and Prometheus. Every minute
  it pushes the answer to Gatus; after 90 seconds with no ready pod it
  pushes a failure, with the reason, which the dashboard shows. Gatus mails
  on a failure, and when no push has come for 5 to 10 minutes: the server
  is gone, or pawpulse is.

The cluster watches the probe back: Prometheus reads Gatus's `/metrics` over
the internet, so a probe gone quiet is a "Target down" alert. Only the two
failing at once goes unreported. Gatus mails once when an alert starts and
once when it ends, without Grafana's daily reminder in between
([`../probe/`](../probe/README.md#what-to-know-about-it) says why).

| File in `pawpulse/` | What |
| --- | --- |
| `kustomization.yaml` | Puts it together, pins the image, and makes the Secret from `heartbeats.yaml` |
| `heartbeats.yaml.example` | What `heartbeats.yaml` must hold: where each Service's status goes, and the token |
| `namespace.yaml` | `pawpulse`, `restricted` |
| `rbac.yaml` | Read only: Services, EndpointSlices and pods everywhere; in its own namespace, its ConfigMap, DaemonSet and pod logs |
| `targets.yaml` | The Services it watches |
| `daemonset.yaml` | The agent |
| `networkpolicy.yaml` | Nothing may connect to it |

pawpulse's code is a fork, [JAAAACCCCCCKKKK/pawpulse](https://github.com/JAAAACCCCCCKKKK/pawpulse),
with a sink for Gatus; only its image, `ghcr.io/jaaaacccccckkkk/pawpulse`,
is used here. Like monitoring, it is applied by hand: it reads Services and
pods in every namespace, which the Deploy workflow's account may not.

### Setting it up

The probe first, by [`../probe/README.md`](../probe/README.md). Then, from
the repository's root with the tunnel open:

```sh
# 1. Where to push, and with what: the probe's name for probe.example.com,
#    and PAWPULSE_TOKEN from its probe.env for <PAWPULSE_TOKEN>.
cp deploy/k3s/pawpulse/heartbeats.yaml.example deploy/k3s/pawpulse/heartbeats.yaml

# 2. pawpulse; everything in the diff is new.
kubectl diff --server-side -k deploy/k3s/pawpulse
kubectl apply --server-side -k deploy/k3s/pawpulse
kubectl -n pawpulse rollout status ds/pawpulse
kubectl -n pawpulse exec ds/pawpulse -- /pawpulse check

# 3. Prometheus's job for the probe, in monitoring/prometheus.yml.
kubectl apply --server-side -k deploy/k3s/monitoring
```

The eight heartbeats then turn healthy on Gatus's dashboard, and `gatus` is
up on Prometheus's `/targets`. `pawpulse check` warns that KEDA support is
off: this cluster has no KEDA, and the ClusterRole leaves it out.

### Changing it

- **Another Service to watch** goes in three places: `pawpulse/targets.yaml`,
  `pawpulse/heartbeats.yaml`, and an external endpoint in
  `../probe/gatus/config.yaml`. Its backends need a readinessProbe: without
  one, pawpulse reports it down. Apply, and copy the probe's file over.
- **A new pawpulse** is a new `newTag` in `pawpulse/kustomization.yaml`, once
  the fork has published it, and whatever changed in the fork's `deploy/base`,
  its Role say, then an apply.
- **To take it away:** `kubectl delete -k deploy/k3s/pawpulse` (the probe
  then mails that the heartbeats stopped), the external endpoints out of
  the probe's configuration, and the `gatus` job out of
  `monitoring/prometheus.yml`.

## Worth knowing

- **Passwords are read once.** Postgres and RabbitMQ take theirs from the
  Secret when their volume is first initialised. Changing `secrets.env`
  afterwards changes only what the services present: change the password in
  the database or broker first.
- **Changing `secrets.env` rolls the three services**, each the way an
  upgrade does, new pod before old, and leaves Postgres and RabbitMQ
  running: they read `nograph-secrets-bootstrap`, a copy under a fixed name.
- **Data outlives its claim.** The two volumes use `local-path-retain`, so
  deleting the namespace or a claim leaves the data under
  `/var/lib/rancher/k3s/storage` and the volume `Released`. Even so, never
  `kubectl delete -k deploy/k3s`: getting a released volume back takes
  editing it by hand.
- **`configured` on every apply.** kubectl reports the two Secrets and the
  two StatefulSets as `configured` each time, even when nothing changed:
  the API server fills in defaults in their volume templates, and stores
  long Secret values without the line breaks kustomize writes.
  `kubectl diff -k deploy/k3s` shows what an apply would really change.
- **A new pod waits a few seconds for the network.** K3s's network-policy
  controller lets a new pod's connections through only once it has caught up
  with it, and until then Postgres refuses them. The services' init
  containers and the backup wait for Postgres, which covers it.
- **Traefik's configuration lives in `kube-system`.** K3s applies
  `server/traefik-config.yaml` itself, from the copy on the server, and
  re-installs Traefik when it changes, which drops open connections for a
  moment.
