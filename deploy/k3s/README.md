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
