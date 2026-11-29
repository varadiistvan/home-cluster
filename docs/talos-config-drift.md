# Talos config drift: patches in talconfig that were never applied

Found on 2026-11-28 while changing the RPi5 schematic (see `rpi5-boot-chain.md`). Needs a
deliberate decision — until then, treat freshly generated `clusterconfig/` files as **not safe to
`apply-config`** during unrelated maintenance.

## What

`talos/talconfig.yaml` contains cluster patches that are **not running on the nodes**:

```yaml
- |-
    cluster:
      controllerManager: { extraArgs: { bind-address: 0.0.0.0 } }
      scheduler:         { extraArgs: { bind-address: 0.0.0.0 } }
      etcd:              { extraArgs: { listen-metrics-urls: http://0.0.0.0:2381 } }
```

Evidence on `p1`:

```
$ kubectl get --raw ... # and:
$ talosctl -n 192.168.0.139 netstat -tulnp | grep -E ':10257|:10259'
127.0.0.1:10259   LISTEN      # kube-scheduler  -> still loopback
127.0.0.1:10257   LISTEN      # kube-controller-manager -> still loopback
```

The `clusterconfig/` files on disk also predated the patches, so `talhelper genconfig` adds them
for **all five** nodes — i.e. regenerating makes the generated configs differ from what is applied
in a way that has nothing to do with whatever you were trying to change.

## Why it matters

`bind-address: 0.0.0.0` moves scheduler/controller-manager endpoints from loopback to every
interface, and `listen-metrics-urls` opens etcd metrics on `:2381`. Both are plausible things to
want (Prometheus scraping), but they are security-relevant and should not ride along with a
boot-chain fix.

## How to resolve it deliberately

1. Decide: are these patches wanted?
   - **Yes** → apply them as their own change, then verify the listeners and that monitoring
     actually scrapes them.
   - **No** → delete the patches from `talconfig.yaml` so generated configs match reality again.
2. Either way, afterwards `talhelper genconfig` should produce configs that differ from the live
   ones only in the intended way.

## Reproduce the check

```sh
cd talos && cp -a clusterconfig /tmp/cc.bak
SOPS_AGE_KEY_FILE=../flux.agekey talhelper genconfig
for n in mini2 macm1 p1 p2 p3; do diff /tmp/cc.bak/home-$n.yaml clusterconfig/home-$n.yaml; done
```

Previous (pre-change) generated configs from 2026-11-28 are in `/tmp/clusterconfig.bak` if needed.

## Related, already fixed

The `# minipc / mac mini schematic id` comments at the bottom of `talconfig.yaml` were stale — the
comments said `9ba0b24a…` / `88d1f7a5…` while the nodes actually run `bd134264…` / `e187c9b9…`
(verified with `talosctl get extensionstatus`). Comments now match the live nodes.
