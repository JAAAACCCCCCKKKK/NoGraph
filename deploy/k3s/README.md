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
| `traefik.yaml` | K3s's Traefik: Let's Encrypt, a volume for the certificates, real client addresses |
| `networkpolicy.yaml` | Which pod may connect to which |
| `backup.yaml` | Nightly `pg_dump` of the three databases to S3 |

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
for the commit you want has finished, from a checkout of that commit:

```sh
tag=$(deploy/build-images.sh --list | head -n 1); tag=${tag##*:}
sed -i -E "s/newTag: [0-9a-f]{12}(-dirty)?$/newTag: $tag/" deploy/k3s/kustomization.yaml

# chat first, forum after it
kubectl apply -k deploy/k3s -l 'app.kubernetes.io/name!=forum'
kubectl -n nograph rollout status deployment/chat
kubectl apply -k deploy/k3s
for d in auth forum; do kubectl -n nograph rollout status deployment/$d; done
```

A commit that is not on `main` has no images until you push them yourself,
after `docker login ghcr.io` with a token that can write packages:

```sh
deploy/build-images.sh --platform linux/arm64 --registry ghcr.io/jaaaacccccckkkk --push
```

**Chat before forum**, always. Forum relays its outbox in order, publishing
each event as mandatory: if a new forum publishes an event that only the new
chat declares a queue for, the broker returns it, it stays at the head of
the outbox, and every notification after it waits until chat catches up. The
first apply above leaves out only forum's Deployment and Service, so chat is
running its new version before forum starts its own.

Each Deployment rolls over without dropping requests: the new pod runs its
migrations and becomes ready before the old one stops. The old pod still
serves while the new one's migrations run, so a migration must not break the
version before it. Open WebSockets end with the old pod; clients reconnect.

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
- **Traefik's configuration lives in `kube-system`.** `traefik.yaml` is the
  one object outside `nograph`; K3s re-installs Traefik when it changes,
  which drops open connections for a moment.
