# The external probe

[Gatus](https://github.com/TwiN/gatus), on a small machine of its own, away
from the NoGraph server: it checks NoGraph from outside, takes the heartbeats
pawpulse pushes from inside the cluster, and mails when either goes wrong.
What it watches, and why, is in the K3s README, [External checks](../k3s/README.md#external-checks).

| File | What |
| --- | --- |
| `compose.yaml` | Gatus and Caddy, images pinned |
| `gatus/config.yaml` | What Gatus checks, and whom it mails |
| `Caddyfile` | What the internet may reach: the push API, and `/metrics` for NoGraph's server alone |
| `probe.env.example` | What `probe.env` must hold |

Caddy takes the certificate from Let's Encrypt and answers 404 to everything
but two things: a pawpulse push, `POST /api/v1/endpoints/<key>/external`,
which Gatus then checks against the token; and `GET /metrics` from the
NoGraph server's address. The dashboard is reached over Tailscale alone, on
8443. Gatus keeps its history in SQLite, on a volume; nothing on the machine
needs a backup.

## Setting it up

The machine: an AWS t4g.nano, Ubuntu 24.04 arm64, with an Elastic IP and
IMDSv2 only, preferably in another region than the NoGraph server. Its
security group opens 80 and 443 to everyone (Let's Encrypt and pawpulse) and
22 to your own address. Ubuntu installs its security updates by itself.

Then an A record for `probe` at the registrar, pointing at the Elastic IP:
Caddy needs it before it can get a certificate.

On the machine:

```sh
# 1. Docker, from Ubuntu's own packages, which the security updates cover.
sudo apt-get update && sudo apt-get install -y docker.io docker-compose-v2
sudo usermod -aG docker "$USER"     # then log in again

# 2. Tailscale, for the dashboard.
curl -fsSL https://tailscale.com/install.sh | sh
sudo tailscale up
```

From your own machine, at the repository's root: `scp -r deploy/probe
ubuntu@<address>:probe`. Back on the probe:

```sh
cd ~/probe

# 3. The settings: the probe's name, the NoGraph server's address, the token
#    pawpulse pushes with (openssl rand -hex 32), and the SMTP account.
cp probe.env.example probe.env && chmod 600 probe.env && nano probe.env

# 4. Gatus and Caddy.
docker compose --env-file probe.env up -d
docker compose --env-file probe.env logs caddy | grep -i certificate     # "certificate obtained successfully"

# 5. The dashboard, at https://<machine>.<tailnet>.ts.net:8443/ in the tailnet.
sudo tailscale serve --bg --https=8443 http://127.0.0.1:8080
```

From anywhere else, `curl -i https://probe.nograph.cc/` answers 404, and
`curl -i -X POST 'https://probe.nograph.cc/api/v1/endpoints/pawpulse_nograph-auth/external?success=true'`
401, without a token.

Then pawpulse, by "Setting it up" under [External checks](../k3s/README.md#external-checks)
in the K3s README, and soon: five minutes after Gatus starts, each heartbeat that
has not come mails an alert, and a resolve once it does.

## Changing it

Every `docker compose` command here takes `--env-file probe.env`, `ps` and
`logs` too: without it, compose stops at the settings `compose.yaml` requires.

- **`gatus/config.yaml`**: copy it over; Gatus reads it again by itself.
  Should the new one not load, Gatus stops, and
  `docker compose --env-file probe.env logs gatus` says why. Alerts that are
  firing stay as they are, and mail nothing.
- **`Caddyfile`**: copy it over, then
  `docker compose --env-file probe.env restart caddy`.
- **`probe.env`**: `docker compose --env-file probe.env up -d`, which
  recreates what uses it.
- **Another version** of Gatus or Caddy: the tag in `compose.yaml`, then
  `docker compose --env-file probe.env up -d`.

## What to know about it

- **One place.** A failure between the probe and NoGraph alone, a network
  path, looks like NoGraph being down. Gatus waits five minutes before
  mailing about the HTTP checks.
- **The heartbeat alert comes 5 to 10 minutes** after the last push: Gatus
  looks every 5 minutes for one in the 5 minutes before.
- **A push of a failure is mailed without its reason**, "ready 0/1" and the
  like; the dashboard shows it.
- **No reminders.** An alert mails when it starts and when it ends, nothing
  in between, even after a week. Gatus does not keep when it last reminded,
  so with reminders a restart would mail every alert still firing again.
- **Pod readiness only.** pawpulse counts ready pods; when the API server
  stops answering, it keeps reporting what it last saw.
- **NoGraph counts the probe.** Its requests to `/readyz` go through Traefik
  like any other, a 503 among them in the 5xx alert's rate.
- **Taking it away:** pawpulse first (`kubectl delete -k deploy/k3s/pawpulse`),
  then `docker compose --env-file probe.env down -v` on the probe, the
  `gatus` job out of `deploy/k3s/monitoring/prometheus.yml`, the DNS record,
  and the machine.
