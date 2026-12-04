# tagd — the tag app's bridge daemon

`tag serve google`: holds the owner's Google session, registers tags on the Find-my-device
network, uploads the ~4 days of ephemeral identifiers, and repolls coverage so the phone can
ask instead of knowing. The app holds no Google credential (`tag/docs/FIND_HUB.md`), so this is
the half that does — and the reason a phone on the other side of the house needs a URL rather
than a laptop.

Image: `harbor.stevevaradi.me/stevevaradi/tagd`, built from `deploy/tagd.Containerfile` in the
`tag` repo.

## Build and push

```sh
cd ~/Stuff/homeproj/tag
podman build -f deploy/tagd.Containerfile -t harbor.stevevaradi.me/stevevaradi/tagd:0.1.0 .
podman push harbor.stevevaradi.me/stevevaradi/tagd:0.1.0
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
./encrypt.sh && rm apps/tagd/tagd-secret.yaml
```

Whatever lands there is what goes in the app's token box — copy it out with
`sops --decrypt apps/tagd/tagd-secret.enc.yaml | grep TAG_DAEMON_TOKEN`.

## Seed the session and the key (once)

Both live on the PVC, relative to `/data`. Getting them there beats running a browser login
inside a pod:

```sh
kubectl -n tagd cp .fmdn-session.json deploy/tagd:/data/.fmdn-session.json
kubectl -n tagd cp keys/tag-1.fmdn.json deploy/tagd:/data/keys/tag-1.fmdn.json
```

`kubectl cp` into a running pod needs the file's parent directory; create `keys/` first
(`kubectl -n tagd exec deploy/tagd -- mkdir -p /data/keys`). A restart without them is not
fatal — the pod just sits until they arrive — but it is why `renew_ahead_secs` is a day: a
bridge that has been down since morning still has time.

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

## Not here

`tag serve apple` (the Apple side needs its own store and has never run in the cluster), and
`/register`, which still answers 501 until the daemon can make Google's gRPC call itself.
