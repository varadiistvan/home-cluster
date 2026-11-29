# RPi5 boot chain: why Talos is pinned, and how to un-pin it

Status: design (not implemented). Last updated while the cluster is pinned to Talos v1.13.5.

## TL;DR

`p1`/`p3` (RPi5) boot from NVMe using a **custom U-Boot** (`talos/u-boot-rpi5-nvme.bin`) that the
stock Raspberry Pi overlay does not ship. Every Talos upgrade re-runs that overlay, which
overwrites `EFI/u-boot.bin` and `EFI/config.txt` on the boot partition — so the node boots fine
until the next upgrade, then dies. That is why `infra-configs/talos-upgrade.yaml` excludes `p1`
and `p3`, and (because all 5 nodes share one control plane) why the whole cluster is pinned.

Two ways out:

> Probe result (2026-11-28): both Pi5s are booting the custom U-Boot right now, and `p1`'s boot
> partition still contains the stock `u-boot.bin` that the 1.13.5 upgrade wrote before it was
> restored by hand — see §0. The mechanism is confirmed, so both options below are safe to plan.

| | A. custom overlay (durable) | B. drop the overlay (cheap) |
|---|---|---|
| Boot assets are written by | our own overlay, shipping our U-Boot | nothing — never touched again |
| Images come from | `imager` builds pushed to Harbor | public Image Factory |
| Upgrades | fully automatic forever | fully automatic forever |
| Cost | maintain an overlay image + a per-release build step | ~0, but boot assets drift from the kernel |
| Kernel args | from the overlay | must be set explicitly (see below) |

Both need **one** maintenance touch (UART + a way to re-flash). After that the `NotIn` nodeSelector
exclusion can be deleted instead of being re-applied by hand every release.

---

## 0. What the live boot partitions actually contain (probed 2026-11-28)

`talos/rpi5/efi-probe.yaml` mounts `nvme0n1p1` read-only on both Pi5s. Result:

| | `p1` (v1.13.5) | `p3` (v1.13.4) |
|---|---|---|
| `u-boot.bin` | **custom** — `a7de7ac9…`, 719216 B, Jun 29 11:20 | **custom** — `a7de7ac9…`, 719216 B, Jun 12 19:02 |
| `u-boot.bin.orig` | stock 704416 B, Jun 12 18:31 | stock 704416 B, Jun 12 18:31 |
| `u-boot.bin.talos-upgrade-20260629` | **stock 704416 B, Jun 29 11:20** | *(absent)* |
| dtbs, `EFI/boot/BOOTAA64.efi` | Jun 29 10:54 (refreshed) | Jun 2019 stamps (original image) |
| `config.txt` `[pi5] enable_uart` | **0** ← overlay's stock value | **1** ← the working custom value |

Both nodes boot the custom U-Boot today. `p1` also carries the forensic record of the clobber:

1. **Jun 12 18:31** — install from the factory image: overlay writes stock `u-boot.bin`
   (kept as `u-boot.bin.orig`) and `config.txt`.
2. **Jun 12 19:02** — custom `u-boot.bin` copied in by hand (this is the procedure remembered as
   "had to remake the image by hand").
3. **Jun 29 10:54** — the 1.13.4 → 1.13.5 upgrade ran the overlay: dtbs, `config.txt`,
   `BOOTAA64.efi` and `u-boot.bin` were all rewritten with the overlay's stock copies.
4. **Jun 29 11:20** — hand repair: the stock file was renamed
   `u-boot.bin.talos-upgrade-20260629` and the custom U-Boot restored.
   **`config.txt` was not repaired** — `p1` still has the overlay's `enable_uart=0`, while `p3`
   has the custom `enable_uart=1`.

Conclusions that change the design:

- The clobber mechanism is now **empirically proven**, not inferred: an upgrade really does
  overwrite `u-boot.bin`, `config.txt`, dtbs and `BOOTAA64.efi`.
- The repair fixed only `u-boot.bin`. Any future upgrade repeats the whole clobber, and the
  `config.txt` divergence (`enable_uart=0`) is already live on `p1` — check serial output during
  the maintenance window rather than assuming UART works.
- `p3` was never upgraded past 1.13.4, which is why the cluster has a patch-version skew today.
- ESP layout: `EFI/boot/BOOTAA64.efi` + `ubootefi.var` + dtbs/`overlays/` + `u-boot.bin`; the
  kernel/initramfs live on the separate `BOOT` partition (`nvme0n1p3`), not the ESP.
- A custom overlay (design A) must therefore ship **both** our `u-boot.bin` and our `config.txt`
  (`enable_uart=1`, `dtparam=pciex1_gen=3`) — i.e. automate exactly what was done by hand on
  Jun 12, including the part that was forgotten on Jun 29.

---

## 1. Verified mechanism (evidence, not inference)

Upgrade path, Talos v1.13.5 and v1.14.7 (identical in both):

1. tuppr builds the target image from the node's current `machine.install.image`
   — `home-operations/tuppr internal/controller/talosupgrade/upgrade.go:1012` (`buildTalosUpgradeImage`).
   For `p1`/`p3` that was `factory.talos.dev/metal-installer/ea157f0b…:vX` before the
   migration; both boards now name `c1688433…`, so this step builds the overlay-less image.
2. `talosctl upgrade` → machined `Upgrade` task → `install.RunInstallerContainer(...)`
   — `talos internal/app/machined/pkg/runtime/v1alpha1/v1alpha1_sequencer_tasks.go:1235`.
3. The installer image was built **with an overlay**, so it carries `/overlay/extra-options` +
   `/overlay/installers/default`. `overlayPresent()` is therefore true in `ModeUpgrade`, and
   `ExtraInstallStep` is set to the overlay installer.
4. `grub.Upgrade()` ends with `if opts.ExtraInstallStep != nil { opts.ExtraInstallStep() }`
   — `talos internal/app/machined/pkg/runtime/v1alpha1/bootloader/grub/upgrade.go:74`.
5. The `rpi_5` overlay installer (`siderolabs/sbc-raspberrypi installers/rpi_5/src/main.go`) then does:
   - `copy.Dir(artifacts/rpi_5 → <boot>/EFI)` — dtbs + overlays
   - `copy.File(artifacts/arm64/u-boot/rpi_generic/u-boot.bin → <boot>/EFI/u-boot.bin)` — **stock U-Boot**
   - rewrites `<boot>/EFI/config.txt`

Our U-Boot is a different build: `strings` on `talos/u-boot-rpi5-nvme.bin` shows RP1 / brcmstb-PCIe
support that the stock `u-boot.bin` pulled off a p1 boot partition does not have. Overwriting it is
what loses NVMe boot.

### Related facts that constrain the fix

- **Image Factory only accepts official overlays** — public *and* self-hosted:
  `image-factory internal/profile/profile.go:552-569` resolves `schematic.Overlay.Name` against
  `GetOfficialOverlays(version)` and otherwise errors `official overlay %q is not available`.
  → a custom overlay **cannot** go through Image Factory. Docs say the same: factory produces
  "official Talos Linux releases, official system extensions and official Talos Overlays".
- **The `imager` container does accept custom overlays** (`talos pkg/imager/profile/profile.go:60-68`,
  `OverlayOptions.Image ContainerAsset`; docs: "the `imager` also allows to install custom overlays
  which are not part of the official Talos overlays"). This is the only supported route.
- **`machine.install.extraKernelArgs` is applied on upgrade** —
  `talos internal/pkg/install/install.go:348-359` (`OptionsFromUpgradeRequest` →
  `WithExtraKernelArgs(r.Config().Machine().Install().ExtraKernelArgs())`). The field is marked
  *deprecated* in `v1alpha1_types.go:630` but still functional. Relevant to design B.
- **Extensions live in the installer image**, so upgrading `p1`/`p3` with the vanilla
  `ghcr.io/siderolabs/installer` would silently drop `iscsi-tools` (the iSCSI CSI node runs there).
  tuppr guards exactly this — see the `reinstalling would wipe extensions` error below.
- **k8s 1.37 needs Talos ≥ 1.14**, and tuppr's webhook validates against Talos's own
  `machinery/compatibility` tables, so PR #238 stays blocked until the Talos bump lands.

---

## 2. Design A — custom overlay, imager-built installer in Harbor

### 2.1 Components

**(1) Overlay image** `harbor.stevevaradi.me/stevevaradi/talos-overlay-rpi5:<tag>`

Layout expected by the overlay installer (`/overlay/…`):

```
overlay/
  extra-options                    # written by the imager from schematic `options:`; its
                                   # presence is what makes overlayPresent() true
  installers/default               # small Go binary (fork of sbc-raspberrypi rpi_5 main.go)
  artifacts/arm64/u-boot/rpi5/u-boot.bin     # OUR build, from talos/u-boot-rpi5-nvme.bin
  artifacts/rpi5/                  # bcm2712.dtb + dtb- overlays for the target kernel
```

`Install()` in our installer:

```go
copy.Dir(artifacts/rpi5            → <mount>/boot/EFI)              // dtbs, overlays
copy.File(u-boot/rpi5/u-boot.bin   → <mount>/boot/EFI/u-boot.bin)   // ours, not stock
os.WriteFile(<mount>/boot/EFI/config.txt, cfg)   // enable_uart=1 + dtparam=pciex1_gen=3
```

`GetOptions()` returns `Name: "rpi5"` and the kernel args the overlay used to contribute
(`console=tty0`, `console=ttyAMA10,115200`, `sysctl.kernel.kexec_load_disabled=1`,
`talos.dashboard.disabled=1`).

Fork `talos-rpi5/sbc-raspberrypi5` if a starting point is wanted — it is already an overlay repo
with a patched U-Boot fork; swap in our own U-Boot and `config.txt`.

**(2) Per-release build** (`talos/rpi5/build.sh`, run by CI or by hand on each renovate bump)

```sh
V=v1.14.7
SCH=ea157f0b3d7f19380e597fc45a65a85f792ff8af0a24caebea099536fe7f9ccb   # keep the same ID

# pin the extension images that match this Talos release
crane export ghcr.io/siderolabs/extensions:$V | tar x -O image-digests \
  | grep -E 'iscsi-tools|util-linux-tools'

# installer image (what upgrades run)
docker run --rm -t -v "$PWD/_out:/out" ghcr.io/siderolabs/imager:$V installer \
  --arch arm64 --platform metal \
  --system-extension-image ghcr.io/siderolabs/iscsi-tools:<digest-pinned-ref> \
  --system-extension-image ghcr.io/siderolabs/util-linux-tools:<digest-pinned-ref> \
  --overlay-image  harbor.stevevaradi.me/stevevaradi/talos-overlay-rpi5:<tag>@sha256:<digest> \
  --overlay-name   rpi5
crane push _out/metal-arm64-installer.tar \
  harbor.stevevaradi.me/stevevaradi/rpi5-installer/$SCH:$V

# disk image (the re-flash artifact — replaces talos-rpi.raw.xz)
docker run --rm -t -v "$PWD/_out:/out" ghcr.io/siderolabs/imager:$V metal \
  --arch arm64 <same --system-extension-image / --overlay-* flags>
```

Push both under the **schematic-ID repo name** — that is what keeps tuppr happy (§2.3).

**(3) talconfig** — for `p1`/`p3`, replace the `schematic:` block with an explicit install image:

```yaml
# p1, p3
installerImageURL: harbor.stevevaradi.me/stevevaradi/rpi5-installer/ea157f0b3d7f19380e597fc45a65a85f792ff8af0a24caebea099536fe7f9ccb:v1.13.5
```

(Verify the exact talhelper field name for a per-node install-image override before applying;
the requirement is only that `machine.install.image` ends up as that path.)

### 2.3 Why the repo is named `…/rpi5-installer/<schematic-id>`

`buildTalosUpgradeImage` refuses to upgrade a node whose install image does not carry the runtime
schematic:

> `install image %q does not embed the runtime schematic %s; reinstalling would wipe extensions.
> Fix .machine.install.image to a factory image, or set annotation tuppr.dev/factory-url`

It checks `strings.HasSuffix(repo, "/"+ext.Schematic)`. Naming the Harbor repo so it ends with
`ea157f0b…` satisfies that check while the node still reports the old schematic, and stays correct
afterwards (a self-built image reports no schematic, and that branch is skipped entirely), so
tuppr just produces `harbor…/rpi5-installer/ea157f0b…:<new version>`.

Fallback if that ever trips: annotate the nodes with `tuppr.dev/factory-url:
harbor.stevevaradi.me/stevevaradi/rpi5-installer` **and** `tuppr.dev/schematic: ea157f0b…` —
tuppr then builds `<base>/<schematic>:<version>`, the same shape.

### 2.4 Migration (one window)

1. **Probe first** (§4) — know what is actually on the boot partition before touching anything.
2. Build the overlay image + a **v1.13.5** installer (same version as today) and push to Harbor.
   Upgrading to the *same* version with our own image is a boot-asset rewrite test with zero
   version risk.
3. Attach UART to `p1`. Have the known-good disk image ready.
4. Patch `machine.install.image` on `p1` → Harbor path; run a **staged** upgrade
   (`stage: true` in the CR, or `talosctl upgrade --stage`) so nothing reboots automatically.
5. Verify offline: `sha256sum` of `EFI/u-boot.bin` on the boot partition == our artifact.
6. Reboot `p1` by hand, watch UART. Then repeat for `p3`.
7. Delete `NotIn: [p1, p3]` from `infra-configs/talos-upgrade.yaml`, let Flux + tuppr do 1.14.

### 2.5 Rollback

- `stage: true` means the reboot is a separate, deliberate step — the rollback point.
- `machine.install.image` is patchable back to the factory path at any time.
- The disk image from step 2 is a full recovery path (re-flash, node rejoins with the same config).

### 2.6 Costs

- Maintain a U-Boot build + overlay image (rebuild when the kernel/dtbs we care about change).
- A build step per Talos release (automatable: a job triggered by the renovate PR).
- Harbor storage for installer images + disk images per release.

---

## 3. Design B — drop the overlay, freeze the boot chain  ← chosen

**Status: implemented in `talos/talconfig.yaml` (working tree), verified offline, NOT yet applied
to the cluster.**

`p1`/`p3` now get a schematic with the same extensions, **no `overlay:` block**, plus the four
kernel args the overlay used to supply:

```
schematic id: c1688433a882c7253a4793512362fe48279fb8352e16636841aa5fa3b5302944
factory.talos.dev/metal-installer/c1688433…:v1.13.5
```

A factory installer built without an overlay carries no `/overlay`, so `overlayPresent()` is false
and **nothing ever touches `EFI/u-boot.bin`, `config.txt` or the dtbs again**.

### Why the args live in the schematic, not in `machine.install.extraKernelArgs`

The generated config already sets `machine.install.grubUseUKICmdline: true`, and Talos rejects the
combination:

> `install.extraKernelArgs and install.grubUseUKICmdline can't be used together`

`grubUseUKICmdline` means grub.cfg takes the cmdline **embedded in the installer's UKI** — which is
exactly how the overlay's args got there in the first place. The factory bakes schematic
`customization.extraKernelArgs` into that UKI (`image-factory internal/profile/profile.go:600-607`,
gated on `SupportsUnifiedInstaller()` = Talos ≥ 1.10), so the schematic is the supported route and
the deprecated machine-config field is not needed.

### Offline verification (done, no node touched)

| check | result |
|---|---|
| `GET factory.talos.dev/schematics/c1688433…` | stored: 4 `extraKernelArgs`, both extensions, **no overlay** |
| `GET …/v2/metal-installer/c1688433…/manifests/v1.13.5` | HTTP 200 (OCI index, arm64 present) |
| `crane pull` that installer → `usr/install/arm64/vmlinuz.efi` → `strings \| grep talos.platform` | `talos.platform=metal console=tty0 console=ttyAMA10,115200 init_on_alloc=1 slab_nomerge pti=on consoleblank=0 nvme_core.io_timeout=4294967295 printk.devkmsg=on selinux=1 module.sig_enforce=1 proc_mem.force_override=never sysctl.kernel.kexec_load_disabled=1 talos.dashboard.disabled=1` |

Same arg **set** as the current `p1` `/proc/cmdline` (the two hardening args move to the end —
order is not significant). So the migration should produce an unchanged effective cmdline.

### Boot chain, for reference (measured on `p1`)

```
Pi firmware → config.txt (kernel=u-boot.bin) → u-boot.bin (custom, ESP)
  → EFI/boot/BOOTAA64.efi (grub core image, ESP)
  → /grub/grub.cfg on the BOOT partition (nvme0n1p3, ext4, A/B slots)
  → /B/vmlinuz + /B/initramfs.xz
```

The overlay only ever replaced the ESP files; grub and the A/B slots are Talos's own and keep
working without it — `p1`'s `BOOTAA64.efi` was written by the June upgrade, not by the overlay.

### Migration runbook

Do one node at a time, `p1` first, with UART attached and the disk image at hand.

```sh
SCH=c1688433a882c7253a4793512362fe48279fb8352e16636841aa5fa3b5302944

# 0a. FIX p1's config.txt WHILE YOU STILL HAVE A REASON TO: dropping the overlay means
#     nothing will ever rewrite config.txt again, and p1 currently carries the overlay's
#     `[pi5] enable_uart=0` (p3 has the working `enable_uart=1`). Set it to match p3 in
#     this window, otherwise the divergence is frozen permanently.

# 0b. record the pre-state (expected hashes are in §4)
kubectl --context admin@home apply -f talos/rpi5/efi-probe.yaml

# 1. same-version upgrade through the overlay-less installer (staged: no auto-reboot)
talosctl -n 192.168.0.139 upgrade --stage \
  --image factory.talos.dev/metal-installer/$SCH:v1.13.5

# 2. re-probe: u-boot.bin / config.txt / dtbs MUST be byte-identical to step 0,
#    and the new grub.cfg slot must contain console=ttyAMA10,115200
# 3. reboot by hand, watch UART
talosctl -n 192.168.0.139 reboot
# 4. verify: version, /proc/cmdline, node Ready, then repeat for p3
```

`p3` is still on **v1.13.4**, so for it the same command is a version bump *and* a schematic change
at once — that is fine, but it means `p3` has no same-version dry run; do `p1` first.

### Making it stick for tuppr

After the upgrade the node reports schematic `c1688433…` while `machine.install.image` still names
`ea157f0b…`, and tuppr refuses that mismatch. **Chosen approach: node annotations** —
`infra-configs/tuppr-rpi5-schematic.yaml` (in the Flux kustomization) sets
`tuppr.home-operations.com/factory-url: factory.talos.dev/metal-installer` and
`tuppr.home-operations.com/schematic: c1688433…` on `p1`/`p3`, so tuppr builds
`<base>/<schematic>:<version>` and never reads the install image. No Talos config change, survives
reboots, and it is safe to apply early because the `NotIn` exclusion is still in force.

The alternative — patching `machine.install.image` — stays open until the extraArgs drift below is
resolved deliberately; the annotations can be deleted once it matches.

Then delete `NotIn: [p1, p3]` from `infra-configs/talos-upgrade.yaml` — **only after both nodes have
been migrated by hand**, otherwise tuppr performs the first boot-asset rewrite unattended.

> ### ⚠ Drift found while regenerating configs
>
> `talos/talconfig.yaml` contains patches (scheduler/controller-manager `bind-address: 0.0.0.0`,
> etcd `listen-metrics-urls`) that are **not live** — `p1` still listens on `127.0.0.1:10257/10259`,
> and the `clusterconfig/` files on disk predated them. So `talhelper genconfig` output for *every*
> node now differs from what is applied. **Do not `apply-config` the regenerated `p1`/`p3` files
> during this window** — that would silently bundle a control-plane endpoint change into a boot-chain
> fix. Previous configs were backed up to `/tmp/clusterconfig.bak`.
> Also stale: the `# minipc/mac mini schematic id` comments in `talconfig.yaml` no longer match the
> generated IDs (`bd134264…`, `e187c9b9…`).

Trade-offs: nothing rewrites the boot assets any more, so `config.txt` and the **dtbs freeze**
wherever they were left — and §6 shows the dtbs really are the kernel's device tree, so they have
to be refreshed by hand when a Talos bump changes them. Procedure is in §6 (done for v1.14.7 on
2026-11-29). The boot chain also stays a documented manual artifact rather than a pipeline output.

---

## 4. Guard-rail: catch a clobber before the reboot

Answered by §0 — both partitions hold the custom U-Boot, and `p1` proves the overlay overwrites it.
`talos/rpi5/efi-probe.yaml` is the reusable probe (own privileged namespace; PSA blocks hostPath +
privileged in `default`). Run it after any upgrade that touches `p1`/`p3`, and diff against:

| file | expected |
|---|---|
| `u-boot.bin` | sha256 `a7de7ac93fd0b56564d1af0b98f1dd93523d01b6e041664458a8d94a9795be94` (719216 B) |
| stock overlay `u-boot.bin` (the bad one) | sha256 `213b180a0d5359f728c2a69189c67f541dcb5fa8942cd13ce5dfaf073ea89c45` (704416 B) |
| `config.txt` | `[pi5] enable_uart=1` and `dtparam=pciex1_gen=3` present |

Better still: report `sha256(EFI/u-boot.bin)` per node as a metric so a clobber pages while the
node is still up, instead of showing up as a dead Pi after the reboot.

---

## 5. Repo artifacts this touches

| Path | Change |
|---|---|
| `talos/talconfig.yaml` | `p1`/`p3`: install image (A) or overlay-less schematic + `extraKernelArgs` (B) |
| `infra-configs/talos-upgrade.yaml` | delete `NotIn: [p1, p3]` |
| `talos/u-boot-rpi5-nvme.bin` | stays as the reference artifact; in A it also becomes overlay input |
| `talos-rpi.raw.xz` | in A, replaced by a per-release imager-built disk image |
| `CLAUDE.md` | rewrite the "why the version is pinned" note once the pin is gone |

---

## 6. The ESP dtbs ARE the kernel's device tree — refresh them by hand

Measured 2026-11-29 while refreshing both Pi5s to the v1.14.7 dtb set.

`grub.cfg` has **no `devicetree` line** — just `linux /A/vmlinuz …` + `initrd /A/initramfs.xz`. The
device tree therefore comes from **U-Boot**, which loads `$fdtfile` (`bcm2712-rpi-5-b.dtb`) off the
ESP and hands it to the kernel through the EFI DT table. So a stale ESP dtb pins the kernel to a
stale device tree, silently, forever — the opposite of the old overlay behaviour, which refreshed
them (along with clobbering `u-boot.bin`).

Proof — decompile `/sys/firmware/fdt` (the blob the kernel actually booted with) and compare:

| | vs ESP dtb (from 1.13.5) | vs the v1.14.7 dtb |
|---|---|---|
| live DT before refresh | **86** differing dts lines | 405 |
| live DT after refresh | 407 | **92** |

The relationship flips, so the ESP file is the source. The residual ~90 lines are runtime fixups:
`/chosen` bootargs, `local-mac-address`, `max-link-speed`, `status`, `reg`.

`overlays/*.dtbo` were deliberately **left alone** (365 on the nodes, 385 in v1.14.7): the EEPROM
firmware applies those per `config.txt`, so they pair with the firmware version, not the kernel,
and no `config.txt` line references anything new.

### Procedure

```sh
# 1. pull the dtbs out of the target release's overlay-built image.
#    The ESP is the first 100MB of the disk, so only ~100MB needs decompressing.
OLD=ea157f0b3d7f19380e597fc45a65a85f792ff8af0a24caebea099536fe7f9ccb   # the overlay schematic
curl -sL "https://factory.talos.dev/image/$OLD/v1.14.7/metal-arm64.raw.xz" \
  | xz -dc | head -c 105906176 > head.img
dd if=head.img of=efi.img bs=512 skip=2048 count=204800 status=none
mkdir newdtbs && mcopy -s -i efi.img '::*.dtb' ./newdtbs/
tar -czf newdtbs.tgz -C newdtbs .

# 2. back up, then write — talos/rpi5/esp-maint.yaml gives a privileged pod per node
kubectl -n efi-probe exec esp-maint-p1 -- sh -c \
  'mount -t vfat /dev/nvme0n1p1 /mnt; tar -czf /tmp/esp-backup.tgz -C /mnt .'
kubectl -n efi-probe cp efi-probe/esp-maint-p1:/tmp/esp-backup.tgz ./esp-p1-pre-refresh.tgz
kubectl -n efi-probe cp newdtbs.tgz esp-maint-p1:/tmp/
kubectl -n efi-probe exec esp-maint-p1 -- sh -c '
  mount -o remount,rw /mnt
  mkdir -p /mnt/dtbs-pre-1.14.7 && cp /mnt/*.dtb /mnt/dtbs-pre-1.14.7/
  tar -xzf /tmp/newdtbs.tgz -C /mnt && sync
  sha256sum /mnt/bcm2712-rpi-5-b.dtb /mnt/u-boot.bin /mnt/config.txt   # last two must not change
  mount -o remount,ro /mnt'
```

Two gotchas, both hit for real:

- Talos's root fs is read-only, so a `hostPath` + `DirectoryOrCreate` mountpoint fails with
  `mkdir /mnt-esp: read-only file system`. Mount **inside** the container; only `/dev` needs a
  hostPath.
- The ESP is `nvme0n1p1` (vfat). `by-partlabel/BOOT` is the ext4 **A/B** partition `nvme0n1p3` —
  mounting it as vfat gives `Invalid argument`.

### State after 2026-11-29

Both ESPs hold the v1.14.7 dtbs (`bcm2712-rpi-5-b.dtb` = `01fba066…`); the previous set is kept on
each ESP under `/dtbs-pre-1.14.7/`, and full pre-refresh ESP tarballs are in
`/tmp/esp-backup/esp-p{1,3}-pre-dtb-refresh.tgz`. Both nodes rebooted onto the new DT and are Ready
on Talos v1.13.5 — each shows the same signature (live DT 92 dts lines from the v1.14.7 dtb, 407
from the old one), so the refresh is confirmed in the running kernel, not just on disk.
