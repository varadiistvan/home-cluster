# tagd — the tag app's bridge daemon

`tag serve google`: holds the owner's Google session, registers tags on the Find-my-device
network, uploads the ~4 days of ephemeral identifiers, and repolls coverage so the phone can
ask instead of knowing. The app holds no Google credential (`tag/docs/FIND_HUB.md`), so this is
the half that does — and the reason a phone on the other side of the house needs a URL rather
than a laptop.

Image: `harbor.stevevaradi.me/stevevaradi/tagd`, built from `deploy/tagd.Containerfile` in the
`tag` repo.

## Build and push

Multi-arch or it will not schedule: p1/p2/p3/macm1 are arm64, `mini2` is amd64, and an
amd64-only image sits in `ImagePullBackOff` (`no match for platform in manifest`) on whatever
node the scheduler picks.

```sh
cd ~/Stuff/homeproj/tag
docker buildx build --builder multiarch --platform linux/amd64,linux/arm64 \
  -f deploy/tagd.Containerfile -t harbor.stevevaradi.me/stevevaradi/tagd:0.1.0 --push .
```

## The token (once)

Every route but `/healthz` answers 401 without `Authorization: Bearer <token>`. The daemon reads
it from `TAG_DAEMON_TOKEN`, which wins over `server.token` in the config file, because the
config file is a ConfigMap and a token in a ConfigMap is not a secret.

`tagd-secret.enc.yaml` holds it, sops-encrypted like every other secret here; the plaintext
source is gitignored. To rotate:

```sh
umask 077
printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: tagd\n  namespace: tagd\ntype: Opaque\nstringData:\n  TAG_DAEMON_TOKEN: %s\n' \
  "$(openssl rand -hex 24)" > apps/tagd/tagd-secret.yaml
./encrypt.sh && ./delete-unencrypted.sh
```

Whatever lands there is what goes in the app's token box — copy it out with
`sops --decrypt apps/tagd/tagd-secret.enc.yaml | grep TAG_DAEMON_TOKEN`.

## Seed the session and the key (once, and after a rebuild)

The daemon wants `/.fmdn-session.json` and `keys/tag-1.fmdn.json` under `/data` and exits without
them. `tagd-seed-secret.enc.yaml` holds both, sops-encrypted like everything else here, mounted
read-only at `/seed`; the `seed` initContainer copies each file only if it is missing. So a fresh
PVC — a rebuilt cluster, a wiped volume — comes up on its own, and a restart never rolls back the
daemon's own writes.

There is no volume backup in this cluster (Barman covers Postgres only), which is why the
bootstrap lives in git rather than in a snapshot.

When the laptop's copy moves (a fresh `tag login`, a re-pair), re-capture it:

```sh
cd ~/Stuff/homeproj/tag && umask 077
{
  printf 'apiVersion: v1\nkind: Secret\nmetadata:\n  name: tagd-seed\n  namespace: tagd\ntype: Opaque\nstringData:\n'
  printf '  .fmdn-session.json: |\n'; sed 's/^/    /' .fmdn-session.json
  printf '  tag-1.fmdn.json: |\n'; sed 's/^/    /' keys/tag-1.fmdn.json
} > ~/Stuff/homeproj/home-cluster/apps/tagd/tagd-seed-secret.yaml
cd ~/Stuff/homeproj/home-cluster && ./encrypt.sh && ./delete-unencrypted.sh
kubectl -n tagd delete pod -l app.kubernetes.io/name=tagd   # initContainer re-copies only what /data lacks
```

Note: a pod already holding a session will *keep* it, because the copy is copy-if-missing. To
force the new one on, delete `/data/.fmdn-session.json` from the running pod (or the PVC) first.

**What this does not survive.** `aas_token`/`oauth_token` are Google refresh tokens: no expiry
clock, but a password change, a "sign out everywhere", revoking the app's account access, or a
security review kills them, and only a browser login with 2FA brings them back. `adm_token` and
`spot_token` are throwaway access tokens re-derived from those, so their rotation is not a reason
to re-capture. `keys/tag-1.fmdn.json` holds the fmdn private key plus registration records that
`do_renew` writes back; an old copy of that file self-heals while the session lives, but losing it
outright means re-pairing the tag. Net: re-capture after a login, not after every poll.

## Point the app at it

Tag screen → *Your computer* → `https://tagd.stevevaradi.me` → token → *Ask your computer*.
`https://` is allowed anywhere; `http://` only to a LAN-shaped address, because the payload is a
tag's key bundle (`tag/docs/APP.md` A-28).

## Check

```sh
curl -s https://tagd.stevevaradi.me/healthz                       # {"ok":true}
curl -s -o /dev/null -w '%{http_code}\n' https://tagd.stevevaradi.me/   # 401
curl -s -H "Authorization: Bearer $TOKEN" https://tagd.stevevaradi.me/ | head -c 200
```

The third one names the tag and its coverage clock. If it names a different tag than the app is
showing, the app says so rather than borrowing the deadline.

## When the login dies

Google can revoke the refresh token (password change, "sign out everywhere", revoked app access).
Symptoms: `/` still answers 200, but the snapshot keeps `"updated": null`, and the log repeats
`poll failed: http 401`. A *shortened* ADM token is not this — the daemon re-mints that by itself
in 2 s.

Fix it from a browser: `https://tagd.stevevaradi.me/login`. The page states the session state,
shows the `android_id` the ac2dm exchange must use, and walks the `EmbeddedSetup → oauth_token →
gpsoauth.exchange_token` steps (`tag/docs/GOOGLE_LOGIN.md` §1). Paste the AAS token plus the
daemon's bearer token. `docs/GOOGLE_LOGIN.md` §3 records what that page never sees (your password)
and never writes (a session file it could not persist).

Both daemons publish to Vernemq (`vernemq.home.svc.cluster.local:1883`) under the `findmy`
MQTT user; the password arrives as `TAG_MQTT_PASSWORD` from the `tagd` Secret, same rule as
the daemon token. Apple: `findmy/device_tracker/<tag>/attributes` + `/availability` (retained).
Google: `fmdn/locations` and `fmdn/status` (retained, so a dead session is alertable):

```yaml
binary_sensor:
  - platform: mqtt
    name: tagd session
    state_topic: fmdn/status
    value_template: "{{ 'OFF' if value_json.session == 'live' else 'ON' }}"
```

Home Assistant consumes the location topics through the `tag` integration
(`tag/ha/custom_components/tag`), not through MQTT discovery — `discovery_prefix = ""`
in the Apple config keeps the daemon from creating a second `device_tracker` per tag.

## Not here

`tag serve apple` (the Apple side needs its own store and has never run in the cluster), and
`/register`, which still answers 501 until the daemon can make Google's gRPC call itself.
