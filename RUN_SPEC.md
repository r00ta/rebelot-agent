# Provisioning run wire specification (`rebelot/v1alpha1`)

This document specifies the controller-to-agent provisioning API defined in `api/types.go` and implemented in
`internal/agent`. A run is an immutable, controller-planned sequence of typed steps. The agent validates
the complete response before executing anything, then executes steps sequentially in array order. It does not select
disks, calculate partition layouts, replan failed operations, or execute steps in parallel.

The controller MUST treat every run as privileged input. The current implementation supports whole-disk GPT layouts,
mdadm RAID 0/1/5/6/10 arrays, LVM2 volume groups on partitions or mdraid arrays, ext4/xfs/vfat/swap formatting,
streaming image extraction, host scripts, commands in the installed system, and redundant UEFI boot entries.
LUKS encryption is not implemented.

## 1. Fetch a run

```http
GET /agent/v1/run?machine_id=machine-01&boot_id=8e56d03c6a1e4de4a6f8537e3b86481c
Authorization: Bearer <agent-token>
Accept: application/json
```

The response is a JSON run object:

| Field | Contract |
|---|---|
| `api_version` | Required; exactly `rebelot/v1alpha1`. |
| `run_id` | Required, non-empty, at most 128 bytes as supplied in the JSON string. Identifies this immutable intent. |
| `machine_id` | Required and MUST exactly equal the agent's configured or metadata-issued machine ID. This binds the plan, including destructive disk operations, to that machine. |
| `steps` | Ordered array of steps; an empty array is valid. IDs MUST be unique within the run. |
| `completion.action` | Exactly `idle` or `reboot`. It applies only after every step passes and every result is acknowledged. |

Retried fetches for the same current intent MUST return the same run. A new intent MUST use a new `run_id`; do not
mutate a run already issued to an agent.

A run with a `flash` step installs the agent's identity in the target system. If that system runs the agent, it fetches
a run on every boot, with a different `boot_id`. The controller MUST NOT return the completed provisioning run then; it
SHOULD return a new `run_id` with empty `steps` and `idle` completion.

### Complete example

The following is one complete run. Sector bounds are exact and inclusive. All filesystem and mount sources are stable
paths derived from the declared disk and partition UUIDs, and mounts are parent-first.

```json
{
  "api_version": "rebelot/v1alpha1",
  "run_id": "run-2026-11-26-machine-01",
  "machine_id": "machine-01",
  "steps": [
    {
      "id": "partition-root-disk",
      "kind": "partition",
      "timeout_seconds": 900,
      "partition": {
        "disks": [
          {
            "path": "/dev/disk/by-id/nvme-SAMSUNG_MZVLB512HAJQ-00000_S4DZNF0N123456",
            "identity": {"serial": "S4DZNF0N123456"},
            "partitions": [
              {
                "number": 1,
                "start_sector": 2048,
                "end_sector": 1050623,
                "type_guid": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b",
                "uuid": "11111111-1111-4111-8111-111111111111",
                "name": "EFI"
              },
              {
                "number": 2,
                "start_sector": 1050624,
                "end_sector": 209715166,
                "type_guid": "0fc63daf-8483-4772-8e79-3d69d8477de4",
                "uuid": "22222222-2222-4222-8222-222222222222",
                "name": "root"
              }
            ]
          }
        ],
        "filesystems": [
          {
            "source": "/dev/disk/by-partuuid/11111111-1111-4111-8111-111111111111",
            "type": "vfat",
            "label": "EFI"
          },
          {
            "source": "/dev/disk/by-partuuid/22222222-2222-4222-8222-222222222222",
            "type": "ext4",
            "label": "root",
            "options": ["-m", "0"]
          }
        ],
        "mounts": [
          {
            "source": "/dev/disk/by-partuuid/22222222-2222-4222-8222-222222222222",
            "target": "/",
            "type": "ext4"
          },
          {
            "source": "/dev/disk/by-partuuid/11111111-1111-4111-8111-111111111111",
            "target": "/boot/efi",
            "type": "vfat",
            "options": ["umask=0077"]
          }
        ],
        "target": "/mnt/rebelot-target"
      }
    },
    {
      "id": "flash-rootfs",
      "kind": "flash",
      "timeout_seconds": 1800,
      "flash": {
        "sources": [
          "https://images.example.invalid/rootfs-amd64.tar.zst",
          "https://mirror.example.invalid/rootfs-amd64.tar.zst"
        ],
        "sha256": "3a7f3c98f9216f5383d13c50cbde62e1e4a625b875ec1d3ba64e28ee76e1a44b",
        "target": "/mnt/rebelot-target"
      }
    },
    {
      "id": "regenerate-initramfs",
      "kind": "chroot",
      "timeout_seconds": 600,
      "chroot": {
        "target": "/mnt/rebelot-target",
        "command": ["/usr/sbin/update-initramfs", "-u"],
        "environment": ["DEBIAN_FRONTEND=noninteractive"]
      }
    }
  ],
  "completion": {
    "action": "reboot"
  }
}
```

The URLs and digest above illustrate the wire format; a real controller MUST publish an archive whose compressed-byte
SHA-256 is the supplied value.

The agent rejects a run containing unknown fields, so a misspelled optional field such as `identity` cannot be silently
ignored. A complete response that is not a valid run is reported as `failed` and is not requested again.

## 2. Common step rules

Every step has `id`, `kind`, optional `timeout_seconds`, and exactly one payload selected by `kind`:

| `kind` | Required payload | Other payload fields |
|---|---|---|
| `script` | `script` | Must be absent or null |
| `partition` | `partition` | Must be absent or null |
| `flash` | `flash` | Must be absent or null |
| `chroot` | `chroot` | Must be absent or null |
| `boot` | `boot` | Must be absent or null |

Supplying zero payloads, multiple payloads, a payload that does not match `kind`, or an unknown `kind` rejects the
whole run. Step IDs match `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`. `timeout_seconds` of zero or omission uses
`--step-timeout` (default `5m`); a positive value overrides it for that step, and a negative value is invalid.
The deadline covers execution, including downloads, formatting, mounts, chroot setup, and the chroot command.
Post-command chroot bind cleanup has a separate 30-second deadline.

When a run contains a partition step, every flash/chroot/boot step MUST appear after it and use exactly that step's mounted
`target`. A run without a partition step MAY operate on an explicitly pre-mounted staging root, subject to the runtime
checks below. Multiple partition steps mounting installation roots are rejected.

All steps use the same result and bounded-output behavior described in section 7. Commands receive separate process
groups; timeout or cancellation kills the process group and waits for cleanup.

## 3. `script`: trusted host shell code

A script payload contains:

- `content`: non-empty literal POSIX shell text, not a URL;
- `sha256`: 64 hexadecimal characters encoding SHA-256 of the exact UTF-8 bytes of `content`.

The agent writes the content to a private temporary `script.sh` and invokes `/bin/sh script.sh` **on the host
provisioning OS**, not in the flash target. Its environment includes `REBELOT_MACHINE_ID`, `REBELOT_BOOT_ID`,
`REBELOT_RUN_ID`, and `REBELOT_STEP_ID`; no controller token is exported. A background process left by a successful script keeps running, but holding the
script's output open delays the result by 5 seconds and its later output is discarded. Scripts are trusted privileged code, not a
sandbox.

A partition-table resize (for example, an `sgdisk` operation on an existing disk) is therefore a host `script` step.
By contrast, `resize2fs`, `grub-install`/`grub-mkconfig`, and `update-initramfs` are typical `chroot` commands when
they operate on the installed system.

## 4. `partition`: destructive exact GPT apply

### Disk layouts

`disks` MUST be non-empty. Each disk has:

- `path`: a unique, clean canonical `/dev/disk/by-id/...` path;
- optional `identity`: an expected per-disk `serial`, `wwn`, or both from hardware inventory (for example, MAAS `resources.storage.disks`). It is an assertion, not a selector: the controller still resolves `path` to the canonical by-id link. When present, at least one non-empty field is REQUIRED and every supplied field MUST match `lsblk` before any write. `serial` is compared exactly after trimming whitespace; `wwn` is compared case-insensitively after trimming whitespace and removing optional leading `wwn-` and `0x` prefixes;
- `partitions`: a non-empty array with unique numbers from 1 through 128.

For each partition, the controller supplies `number`, non-zero `start_sector`, inclusive `end_sector` greater than or
equal to the start, `type_guid`, and `uuid`. Type and partition UUIDs MUST be canonical hyphenated UUID strings;
partition UUIDs MUST be unique case-insensitively across the plan. Bounds on one disk MUST NOT overlap. Optional
`name` is a valid UTF-8 GPT name without NUL and at most 36 UTF-16 code units.

Before any write, the agent inspects every listed disk with tree-shaped `lsblk` output, including byte size, logical
sector size, `SERIAL`, and `WWN`. If `identity` is supplied, every non-empty field MUST match the resolved whole disk;
missing or mismatched identity data rejects the plan before any write. It also rejects multiple by-id paths resolving
to one physical device, non-whole-disk targets, and any mountpoint on a target or its children.
It checks every partition's inclusive sector range against the fresh GPT's usable LBAs, computed from that disk's
logical sector size and `sgdisk`'s default 128-entry partition table. Missing or inconsistent disk geometry, a range
covering GPT metadata, or a range beyond the device is refused before any disk write. Only after every target passes
does it run `wipefs -a` and `sgdisk --zap-all`, then create exactly the supplied GPT entries with their exact sectors,
type GUIDs, partition UUIDs, and names. **Every listed disk is destroyed wholesale.** The agent does not preserve
unlisted partitions, choose a safer disk, resize a layout, or calculate alternative sector bounds.

### Existing RAID and LVM

Disks from an earlier installation usually carry md arrays or LVM groups that the provisioning OS activates at boot.
After the checks above pass for every disk, the agent removes such storage: it starts inactive arrays so that LVM
inside becomes visible, deactivates volume groups, erases their physical volumes, and stops the arrays. It then
repeats all checks, now also refusing any remaining active sysfs holder, and erases signatures inside the old
partitions before wiping the disks. New arrays are likewise erased before use, because old content at the same offset
can reappear in them.

The step fails, before erasing anything, when:

- an array or volume group also uses a device that is not on a disk listed in the plan. List every disk of the old
  array or group, or detach the other disk first. A member disk that is no longer present does not cause a refusal;
- a disk is held by anything other than md or LVM, such as an encrypted volume or multipath.

Shared arrays are recognized only when the provisioning OS has assembled them. Do not disable md auto-assembly in the
provisioning image: the agent would then erase a planned disk without noticing that its array has members elsewhere.

### Software RAID arrays

The optional `arrays` field is an ordered list of mdadm arrays:

```json
{"name":"root","level":1,"members":["/dev/disk/by-partuuid/<uuid-1>","/dev/disk/by-partuuid/<uuid-2>"],"spare_members":["/dev/disk/by-partuuid/<spare-uuid>"],"metadata":"1.2"}
```

- `name` is unique and matches `[A-Za-z0-9][A-Za-z0-9._-]{0,30}`; the resulting device is `/dev/md/<name>`.
- `level` is one of `0`, `1`, `5`, `6`, or `10`; minimum member counts are 2, 2, 3, 4, and 4 respectively.
  RAID10 requires an even member count.
- Each `members` entry MUST resolve to a partition declared in this layout, have the Linux RAID GPT type GUID
  `A19D880F-05FC-4D3B-A006-743F0F84911E`, and come from a distinct physical disk within that array. A partition may
  belong to at most one array.
- `metadata` is optional and defaults to `1.2`; accepted values are `1.0`, `1.1`, and `1.2`.
- `spare_members` is an optional list of extra RAID-member partitions passed as mdadm spares. Spare partitions must
  also have the Linux RAID GPT type and be on distinct, otherwise unused physical disks.
- `chunk_size_kib` is optional for levels other than RAID1. Its default is 512 KiB; an explicit value must be a power
  of two from 4 through 1024. RAID1 does not accept a chunk size.

The agent clears member signatures, creates arrays in the supplied order, waits for udev to settle, then formats them.
Filesystem `source` and mount `source` fields may name `/dev/md/<name>`. RAID members MUST NOT be formatted or mounted
directly. Spare members are attached to the array by mdadm. The agent does not reshape existing arrays or recover/
assemble pre-existing arrays.
For a deployed root on mdraid, the controller MUST include chroot commands to write the target OS's mdadm initramfs
configuration and regenerate its initramfs; array creation alone does not make every distribution boot from RAID.
The same rule applies to md-backed LVM roots. The controller's boot configuration must write machine identity and
fstab, regenerate initramfs after mdadm/LVM configuration, then install the target OS's bootloader before `boot`.

An initramfs may also depend on a specific disk. dracut's default host-only image, built while the primary ESP is
mounted, waits for that ESP and does not boot without its disk, even though the root array and a redundant ESP are
intact. For a dracut-based target, such as Ubuntu 26.04, set `hostonly="no"` in `/etc/dracut.conf.d/` before generating
the initramfs and add `rd.auto=1` to the kernel command line. By default dracut also waits several minutes before
starting a degraded array; `rd.retry=<seconds>` shortens this. Mark the ESP and swap as `nofail` in fstab.

### LVM2 volume groups

The optional `volume_groups` field declares linear LVM2 groups. Each `physical_volumes` entry references a declared
partition with the Linux LVM GPT type (`E6D6D379-F507-44C2-A23C-238F2A3DF928`) or a declared md array. A physical
volume may belong to only one group, and names of groups and LVs must be unique.

Each LV in `logical_volumes` requires exactly one of `size_bytes` (a positive multiple of the default 4 MiB VG
physical extent) or `size_percent` (1 through 100, applied to the group space still free when that LV is created). Percentages
are therefore not cumulative: two equal halves are `50` then `100`. No LV may follow one that takes `100`. Fixed sizes that
cannot fit in the group are refused before any write; RAID metadata is not included in that check. LVs use the `/dev/mapper/<vg>-<lv>` source form in `filesystems` and `mounts`:

```json
{"name":"vg_sys","physical_volumes":["/dev/md/root"],"logical_volumes":[{"name":"root","size_bytes":1073741824},{"name":"var","size_percent":50},{"name":"home","size_percent":100}]}
```

The agent executes `pvcreate`, `vgcreate`, then `lvcreate` in plan order, waits for udev, and formats the resulting
LVs. Thin LVs, online resizing, snapshots, and preservation of existing groups are not implemented.

### Filesystems and sources

Each `filesystems` entry has `source`, `type`, optional `label`, and optional `options`. Supported types are exactly
`ext4`, `xfs`, `vfat`, and `swap`. Options are passed to the corresponding `mkfs.ext4`, `mkfs.xfs`, `mkfs.vfat`, or
`mkswap` invocation. The agent always passes `-f` to `mkfs.xfs`, so stale signatures inside a recreated partition
do not block formatting.

A source MUST name a declared partition, mdraid array, or LV using a stable path from this layout. The same physical
partition, array, or LV may be formatted only once. RAID members and LVM PVs cannot be formatted directly. Labels
and all option argv values MUST NOT contain NUL. Labels are limited to 16 bytes for ext4 and swap, 12 for xfs, and 11
for vfat. Arbitrary `/dev/sdX` paths and LUKS are unsupported.

### Mounts

`target` is the host staging root and MUST be a clean absolute path other than `/` whenever mounts are present.
Before any disk write the agent refuses a target that exists as a non-directory, a symlink, or a non-empty
directory; a nonexistent or empty staging directory is accepted. Each mount has a formatted non-swap `source` from
this plan, an installed-system `target`,
a `type` equal to the type of that filesystem, and optional `options`. The first mount MUST be `/`. Installed-system targets are clean absolute paths such as `/` and `/boot/efi`; the agent mounts them below
the staging root, so `/boot/efi` becomes `<target>/boot/efi`. To keep staging mounts isolated from other host service mount namespaces, the agent binds `<target>` to itself and sets it `rprivate` before mounting child filesystems.

Mount targets MUST be unique and every ancestor MUST precede its descendants. In particular, mount `/` before
`/boot` and `/boot/efi`. Mounts remain available to subsequent flash/chroot steps, then are recursively unmounted in
reverse order. The agent leaves md arrays and LVM groups/LVs active but unmounted until reboot. A later partition step
that lists all their disks removes them, so no reboot is needed before replanning.

## 5. `flash`: streaming compressed root filesystem

A flash payload contains:

- `target`: an already-mounted, clean absolute staging path other than `/`;
- `sources`: non-empty ordered HTTP or HTTPS URLs, each with a host and no URL userinfo;
- `sha256`: 64 hexadecimal characters for the **compressed `.tar.zst` bytes**, not the decompressed tar stream or
  extracted tree.

Before trying a source, the agent verifies against `/proc/self/mountinfo` that the resolved target is a mounted
whole-filesystem root (`/` in that mount entry) with a different device identity from the ephemeral host root. It
refuses `/`, ordinary host directories, and host-root/subdirectory bind mounts, and does not download or create a
marker there. It then creates
`<target>/.rebelot-incomplete` (mode `0600`) and streams each HTTP `200` body through SHA-256, `zstd -d --stdout`,
and `tar --xattrs --xattrs-include=* --acls --numeric-owner -xpf -` with the target as tar's working directory. It
does not stage the complete archive on disk.

A later source is tried only when failure occurred safely before extraction began: request/connection failure, no
response within `--request-timeout`, or a non-`200` response. A download that then delivers no data for
`--request-timeout` fails. Once an HTTP `200` response starts the streaming pipeline, any download, decompression,
extraction, or digest failure stops the step and no later source is tried. This avoids mixing archives in a dirty
target; the controller MUST start a fresh apply rather than reuse that extraction. A digest mismatch after otherwise
successful extraction is a failure. On complete success the agent syncs and removes `.rebelot-incomplete`; failures
leave the marker in place.

## 6. `chroot`: argv in the installed system

A chroot payload contains:

- `target`: the already-populated staging root, a clean absolute path other than `/`;
- `command`: non-empty argv whose first element is a clean absolute executable path inside the target;
- optional `environment`: entries matching `NAME=value`, where `NAME` matches `[A-Za-z_][A-Za-z0-9_]*`.

Before modifying the mount namespace, the agent applies the same distinct whole-filesystem staging-root check used
by `flash`. It then recursively binds `/dev`, `/dev/pts`, `/proc`, `/sys`, and `/run` into the target and makes each
bind `rslave`. It then executes `chroot <target> <command...>` directly, without an implicit shell, using the base
`PATH=/usr/sbin:/usr/bin:/sbin:/bin`, `HOME=/root`, and `LANG=C.UTF-8` plus the supplied environment entries. Use an
explicit `["/bin/sh", "-c", "..."]` argv only when shell evaluation is intended.

Processes still running inside the target when the command ends, such as daemons started by package scripts, are killed.
The binds are recursively unmounted in reverse order after the command, including on failure; cleanup errors fail the
step. These are target-system commands, unlike host `script` steps. Example argv commands include
`["/usr/sbin/resize2fs", "/dev/disk/by-partuuid/<uuid>"]`,
`["/usr/sbin/grub-install", "--target=x86_64-efi", "--efi-directory=/boot/efi"]`, and
`["/usr/sbin/update-initramfs", "-u"]`.

## 7. `boot`: redundant ESP contents and UEFI entries

Place a `boot` step after target OS bootloader installation (`grub-install`/GRUB configuration). Its `target` is the
mounted staging root; `primary_esp` is the stable block-device source whose FAT32 ESP was formatted by this run.
The agent mounts that source read-only and requires an `EFI` directory.

`entries` MUST contain one registration for every ESP formatted as `vfat` by the partition step, including
`primary_esp`. Each entry supplies its ESP `source`, whole-disk by-id `device`, partition `number`, firmware `label`,
and `loader`. For the primary ESP, the agent registers the firmware entry without remounting or copying it. For each
secondary ESP, the agent copies `/EFI` from the primary with `rsync -r --delete`. Before creating an entry with `efibootmgr --create`, the agent inspects existing entries via `efibootmgr -v` and deletes stale entries: those with the same label and loader path whose partition UUID is either the planned one or no longer present on the machine. Entries are registered so that the firmware boot order follows the order of `entries`; list the preferred ESP first. This registers redundant firmware entries on physical disks independently of software RAID without accumulating duplicate boot numbers across reprovisioning runs.

`loader` is the UEFI path relative to the ESP with one leading backslash, for example `\EFI\debian\shimx64.efi`.
Double-leading backslashes, paths without a leading backslash, NULs, `..` components, or a trailing backslash are
rejected. Boot steps bind to the same partition-mounted target as flash/chroot and validate that ESP sources and
firmware identities match the run's formatted GPT partitions. Multiple source aliases for one ESP are rejected.

If efivars is unavailable and `efibootmgr` fails, a controller's target-specific boot configuration MAY also install
the architecture's removable fallback (`\EFI\BOOT\BOOTX64.EFI` on x86-64 or `\EFI\BOOT\BOOTAA64.EFI` on arm64) on
each ESP. A boot step never treats the fallback as success when a requested firmware registration fails.

## 8. Report each step result

After `step_started` is acknowledged and execution finishes, the agent reports `step_finished`, then sends:

```http
POST /agent/v1/steps/{id}/result
Authorization: Bearer <agent-token>
Content-Type: application/json
```

`{id}` is the URL-escaped step ID. The JSON body contains:

| Field | Contract |
|---|---|
| `run_id`, `machine_id`, `boot_id` | Identity of the run, bound machine, and current kernel boot. |
| `step_id`, `kind` | The executed step's ID and kind; `step_id` also appears in the URL. |
| `state` | `passed`, `failed`, or `timeout`. |
| `exit_code` | `0` on success; the external command's non-zero status when available; otherwise `-1`. Timeouts use `-1`. |
| `started_at`, `finished_at` | UTC JSON timestamps. |
| `stdout`, `stderr` | Captured output strings; empty when there is no retained output. |
| `stdout_truncated`, `stderr_truncated` | Whether output exceeded the configured retention. |
| `error` | Omitted when empty; otherwise the local execution/timeout error. |

Output is captured independently. `--output-limit` retains the last N bytes of each stream (default `65536`), setting
the corresponding truncation flag when bytes are discarded; `0` disables output retention. This applies to scripts
and to output from partition, flash, and chroot commands.

The result request is idempotent and identical across transport retries. The controller MUST deduplicate/acknowledge
by `(run_id, machine_id, step_id)` and validate the embedded identity against the URL and bound run. Any `2xx` response
acknowledges the result. The agent waits for that acknowledgement before starting the next step or completing the
run.

## 9. Completion and failure

After every result is acknowledged, partition mounts are cleaned up and the agent reports `completed`. `idle` leaves
the machine running without fetching the run again. `reboot` reports `rebooting`, waits for acknowledgement, syncs,
and reboots.

A failed or timed-out step posts its result, skips all later steps, cleans up mounts, reports `failed` followed by
`idle`, and suppresses the requested reboot. Validation failure executes no steps. There is no automatic retry of a
step and no claim of exactly-once execution across process or machine crashes; use run/boot/result identity to
reconcile a new intent.
