# rebelot-agent architecture

`rebelot-agent` is an outbound-only, controller-driven provisioning executor for the ephemeral provisioning OS and
for a deployed OS with persistent configuration. The controller owns machine identity, the immutable disk/run plan,
step ordering, and final action. The agent owns controller communication, sequential typed-step execution, mount
cleanup, and truthful result reporting.

The normative `rebelot/v1alpha1` run schema, full JSON example, destructive-operation semantics, and result contract
are in [RUN_SPEC.md](RUN_SPEC.md). The implementation supports direct GPT partitions, mdadm RAID 0/1/5/6/10,
LVM2 VGs/LVs on partitions or arrays, and redundant ESP/UEFI boot registration. LUKS is not implemented.

The agent deliberately has no inbound listener, local task scheduler, DAG evaluator, automatic step retry, parallel
execution, persistent resume journal, disk selection, or replanning.

## 1. Boot and networking

iPXE used for the initial HTTP boot flow does **not** pass its network configuration to Linux. The ephemeral image
must configure networking again after the kernel starts.

The image uses `systemd-networkd`; the agent does not implement DHCP or modify interfaces.
`packaging/90-rebelot-dhcp.network` enables IPv4 DHCP on conventional Ethernet interface names. The agent unit
starts with networking (`Wants=network.target`, `After=network.target`) and independently retries controller requests
until DHCP and routing become usable.

A chainloaded iPXE response can use the following shape:

```ipxe
#!ipxe
kernel http://10.0.0.10/boot/vmlinuz \
  ip=dhcp \
  BOOTIF=01-${netX/mac:hexhyp} \
  rebelot.controller=http://10.0.0.10 \
  rebelot.bootstrap=<single-use-bootstrap-token>
initrd http://10.0.0.10/boot/initramfs.img
boot
```

`ip=dhcp` and `BOOTIF` are available to the image/initramfs. The agent itself consumes only `rebelot.controller` and
`rebelot.bootstrap` from `/proc/cmdline`.

```mermaid
sequenceDiagram
  participant M as Machine
  participant C as Controller
  participant N as networkd
  participant A as Agent
  M->>C: Request iPXE configuration over HTTP
  C-->>M: Kernel/initrd URLs and kernel arguments
  M->>M: Boot ephemeral Linux
  N->>N: DHCP until at least one interface is online
  A->>C: Report agent_started and network_ready
  A->>C: Exchange bootstrap token for metadata
  C-->>A: machine_id and agent_token
  A->>C: GET /agent/v1/run
  C-->>A: Machine-bound typed run
  A->>C: Step transitions and results in array order
  C-->>A: completion.action = idle or reboot
```

The initial network cannot depend on metadata from the controller: that would make the configuration needed to reach
the controller depend on reaching the controller.

## 2. Configuration

The default persistent configuration path is `/etc/rebelot/agent.json`:

```json
{
  "controller": "https://controller.example",
  "machine_id": "machine-01",
  "agent_token": "secret-agent-token"
}
```

If this file does not exist, the agent is in ephemeral bootstrap mode and requires a controller URL and bootstrap
token.

After every step passes, a run containing a `flash` step also makes the agent write this file into the installed system
(mode `0600`), with the controller URL, machine ID, and long-lived agent token it is using. This happens before
the target is unmounted; a failure to write it fails the run. Otherwise deployment tooling must create the file.

An agent in the installed system requests a run on every boot and keeps no record of completed runs. The controller
MUST NOT return the provisioning run to it again; a new `run_id` with no steps and `idle` completion is the no-op.

Configuration precedence is:

1. command-line flags or their corresponding `REBELOT_*` environment variables;
2. the persistent JSON file;
3. `rebelot.controller=` and `rebelot.bootstrap=` in the kernel command line.

Important flags:

| Flag | Default | Purpose |
|---|---|---|
| `--config` | `/etc/rebelot/agent.json` | Persistent configuration path |
| `--controller` | discovered | Controller base URL |
| `--bootstrap-token` | discovered | Ephemeral metadata credential |
| `--work-dir` | `/run/rebelot` | Temporary step storage |
| `--retry-interval` | `5s` | Delay between retryable controller calls |
| `--request-timeout` | `30s` | Timeout for one controller HTTP request, and for a silent image server |
| `--step-timeout` | `5m` | Default timeout per typed step |
| `--heartbeat-interval` | `15s` | Time between heartbeats; `0` disables them |
| `--output-limit` | `65536` | Retained bytes per stdout/stderr stream; `0` disables output capture |
| `--kernel-cmdline` | `/proc/cmdline` | Kernel argument source; useful for tests |

An existing configured `machine_id` requires an `agent_token` and skips metadata exchange. A missing `machine_id`
requires a bootstrap token. The run's `machine_id` must exactly match the resulting identity before any step executes.

## 3. Lifecycle

The agent executes one immutable run in strict controller order. Stage notifications are synchronous and are retried
until acknowledged unless the controller returns a terminal error.

| Stage | Meaning |
|---|---|
| `agent_started` | Process started and work directory is available |
| `network_ready` | The first controller request succeeded; networking and routing are usable |
| `metadata_started` | Ephemeral metadata exchange is starting |
| `metadata_received` | Machine ID and agent token were received and validated |
| `run_started` | The agent is requesting the current run |
| `run_received` | The complete typed run passed local validation |
| `step_started` | A step is about to execute |
| `step_finished` | Execution ended; the accompanying message is `passed`, `failed`, or `timeout` |
| `completed` | Every step passed, every result was acknowledged, and run mounts were cleaned up |
| `rebooting` | The controller requested reboot; the agent will reboot after this event is acknowledged |
| `idle` | The agent will leave the machine running and will not refetch the run |
| `failed` | Validation, execution, cleanup, or reboot failed; automatic reboot is suppressed |

A failed or timed-out step stops the run. The agent posts its result, skips later steps, cleans up mounts, reports
`failed` and then `idle`, and waits. It never applies the requested completion action to an incomplete run.

An idle agent process remains alive until it receives SIGTERM or SIGINT. It does not poll for another run; this
prevents accidental re-execution. A later run requires an explicit controller/deployment flow that starts a new agent
process with new intent.

## 4. Controller HTTP API

All endpoints are relative to the configured controller base URL. Requests and responses use JSON unless stated
otherwise. Any `2xx` response is considered an acknowledgement.

Authentication uses:

```http
Authorization: Bearer <token>
```

The bootstrap token is accepted for pre-metadata status reports and `POST /agent/v1/metadata`. The returned agent
token is required for all subsequent calls. `machine_id` may be empty only in pre-metadata status reports.

The agent retries network errors, HTTP `408`, HTTP `429`, and HTTP `5xx` responses at `--retry-interval`. Other
non-2xx responses are terminal. The agent does not automatically retry a step after producing its result. JSON
responses are limited to 16 MiB.

The controller must treat hardware hints as hints, not proof of identity. Tokens authorize the operation; MAC
addresses, SMBIOS UUID, and serial number merely assist machine association and diagnostics.

### 4.1 Report a lifecycle stage

```http
POST /agent/v1/status
Authorization: Bearer <bootstrap-or-agent-token>
Content-Type: application/json
```

```json
{
  "event_id": "018f4ca7-98c1-4df3-9bc7-14bb3e1fd90f",
  "machine_id": "machine-01",
  "boot_id": "8e56d03c6a1e4de4a6f8537e3b86481c",
  "stage": "step_started",
  "occurred_at": "2026-11-26T12:00:00Z",
  "message": "executing partition",
  "run_id": "run-01",
  "step_id": "partition-root-disk"
}
```

`event_id` is generated once and remains unchanged across retries. The controller must deduplicate status events by
`event_id`. `run_id` and `step_id` are omitted when they do not apply. Timestamps are UTC.

A successful response can be empty:

```http
HTTP/1.1 204 No Content
```

### 4.2 Exchange bootstrap credentials for metadata

```http
POST /agent/v1/metadata
Authorization: Bearer <bootstrap-token>
Content-Type: application/json
```

```json
{
  "hostname": "node-17",
  "boot_id": "8e56d03c6a1e4de4a6f8537e3b86481c",
  "mac_addresses": ["52:54:00:12:34:56"],
  "smbios_uuid": "2bc4e55e-0e7a-4d25-a57e-d12c0f264b50",
  "serial": "VM-12345"
}
```

Response:

```json
{
  "machine_id": "machine-01",
  "agent_token": "secret-agent-token"
}
```

Both response fields are required. Metadata calls must be idempotent for one bootstrap token: if the first response
was lost, a retry must return the same machine identity and agent token rather than creating another machine or
credential. A bootstrap token must never authorize metadata for a different machine.

The agent keeps ephemeral metadata in memory. It does not write the returned token to the ephemeral
image, but installs it in a flashed target as described in [Configuration](#2-configuration).

### 4.3 Return the provisioning run

```http
GET /agent/v1/run?machine_id=machine-01&boot_id=8e56d03c6a1e4de4a6f8537e3b86481c
Authorization: Bearer <agent-token>
Accept: application/json
```

The response contains `api_version`, `run_id`, `machine_id`, ordered `steps`, and `completion`. Each step selects
exactly one of `script`, `partition`, `flash`, `chroot`, or `boot`. See [RUN_SPEC.md](RUN_SPEC.md) for the complete wire schema
and a valid payload shape. Validation of the complete response, including machine binding and exactly-one-payload
rules, finishes before any operation executes.

Retried fetches for the same current intent return the same immutable run. A new intent uses a new `run_id`.

### 4.4 Report a step result

```http
POST /agent/v1/steps/partition-root-disk/result
Authorization: Bearer <agent-token>
Content-Type: application/json
```

The body identifies `(run_id, machine_id, step_id)` and also carries `boot_id`, `kind`, `state`, exit/timing fields,
bounded output, truncation flags, and any local error. The exact fields and output/timeout behavior are specified in
[RUN_SPEC.md](RUN_SPEC.md#8-report-each-step-result).

Result requests are idempotent and use the same body on every retry. The controller must deduplicate them by
`(run_id, machine_id, step_id)`. It must acknowledge a result before the agent starts the next step or performs a
completion action.

### 4.5 Heartbeats

```http
POST /agent/v1/heartbeat
Authorization: Bearer <agent-token>
Content-Type: application/json
```

```json
{
  "machine_id": "machine-01",
  "boot_id": "8e56d03c6a1e4de4a6f8537e3b86481c",
  "occurred_at": "2026-11-26T12:03:15Z",
  "stage": "step_started",
  "run_id": "run-01",
  "step_id": "flash-rootfs",
  "step_started_at": "2026-11-26T12:03:00Z",
  "bytes_done": 268435456,
  "bytes_total": 753317803
}
```

Once the machine identity is known, the agent sends a heartbeat every `--heartbeat-interval`, including while idle.
`stage` is the last acknowledged stage. The step fields are present only while a step executes, and the byte counts
only during a flash download; `bytes_total` is omitted if the image server announces no length.

Heartbeats are best effort. They are not retried, any error response is ignored apart from a log message, and a
controller without this endpoint still works. The controller MUST NOT derive lifecycle transitions or results from
them, and should consider a machine lost only after several missed intervals. A heartbeat shows that the agent
process is alive, not that the current command is making progress; step timeouts bound a command that hangs.

## 5. Typed execution model

Every step runs sequentially with a common deadline and result path. Controller-provided `timeout_seconds` overrides
`--step-timeout` when positive. The agent captures independent bounded stdout/stderr tails. External commands receive
new process groups; timeout or cancellation kills the process group and waits for cleanup.

- **`script`** executes verified POSIX shell content in a private temporary directory on the host provisioning OS.
  Partition-table resizing is a host-script operation. Scripts are trusted privileged code, not sandboxed.
- **`partition`** preflights every listed whole disk, including any supplied expected serial/WWN identity, and refuses mismatches and mounted devices. It removes md arrays and LVM groups left by an earlier installation, but refuses when they also use an unplanned disk or when anything else holds a disk. It wipes every stable by-id target, applies exact controller-computed GPT entries, creates mdadm arrays and LVM PVs/VGs/LVs, formats direct partitions/arrays/LVs as ext4/xfs/vfat/swap, self-binds the staging root and sets it `rprivate` to prevent host mount namespace propagation, and mounts parent-first. It does not select disks, preserve unlisted partitions, or calculate layouts.
- **`flash`** streams an HTTP(S) `.tar.zst` through zstd and tar into an already-mounted target, hashing the
  compressed bytes. `.rebelot-incomplete` remains after failed extraction. Source fallback is safe only before an
  HTTP `200` response starts extraction; later failures require a fresh apply.
- **`chroot`** executes one argv inside the populated target, with temporary recursive binds for `/dev`, `/dev/pts`,
  `/proc`, `/sys`, and `/run`. `resize2fs`, GRUB installation/configuration, and `update-initramfs` are target-command
  examples, not implicit host-script behavior.
- **`boot`** mounts the primary ESP read-only, copies `/EFI` to each secondary ESP, inspects existing NVRAM boot entries to delete stale entries with the same label and loader path on the same or a no longer existing partition, and invokes `efibootmgr` for every formatted ESP, including the primary, using controller-supplied disk/partition identities, keeping the firmware boot order equal to the entry order. It runs after bootloader installation; NVRAM failures are not hidden by a removable fallback.

Chroot binds are cleaned up after each command. Partition mounts persist between steps and are recursively unmounted
in reverse order after the run or on failure. MD arrays and LVM groups/LVs remain active but unmounted until reboot
or until a later partition step that lists all their disks. [RUN_SPEC.md](RUN_SPEC.md) is authoritative for details.

## 6. Completion and failure behavior

After all steps pass and all results are acknowledged, mount cleanup succeeds, and `completed` is acknowledged:

### `completion.action = reboot`

1. Report `rebooting` and wait for controller acknowledgement.
2. Call `sync(2)`.
3. Invoke the Linux reboot syscall.

The production agent therefore needs root/`CAP_SYS_BOOT`. If reboot returns an error, the agent reports `failed` and
then `idle`; it does not retry reboot in a loop.

### `completion.action = idle`

Report `idle` and wait for process termination. Do not power off, reboot, or fetch the run again.

### Failure behavior

| Event | Behavior |
|---|---|
| Controller temporarily unreachable | Retry the current HTTP operation; do not advance the lifecycle |
| Controller returns terminal HTTP error | Return an error; never execute a different run |
| Metadata is incomplete | Report `failed`, then `idle` when the controller remains reachable |
| Run response fails validation | Execute no steps; report `failed`, then `idle` |
| Step fails | Post its result, skip later steps, clean up mounts, report `failed`, then `idle` |
| Step times out | Kill its process group, post `timeout`, skip later steps, and remain idle |
| Result acknowledgement is lost | Retry the identical result request |
| Mount cleanup fails | Report `failed`, then `idle`; suppress reboot |
| Reboot fails | Report `failed`, then `idle` |

There is no claim of exactly-once execution across arbitrary process or machine crashes. The controller uses
`run_id`, `boot_id`, and result identity to reconcile such cases and explicitly decides whether to issue another run.

## 7. Security model

The first release permits HTTP boot and HTTP controller traffic. This makes the trusted provisioning network the
security boundary: an on-path attacker can alter kernel arguments, metadata, run payloads, and reported results. A
SHA-256 field detects accidental corruption and controller/agent encoding mistakes, but an attacker who can alter an
HTTP response can alter both content and digest.

For an HTTPS deployment:

- configure an `https://` controller URL and a CA trusted by the agent OS;
- use HTTPS for iPXE chainloading and flash image downloads as well;
- keep bootstrap and agent tokens out of logs and command output;
- treat installed disks as holding a credential: `/etc/rebelot/agent.json` contains the agent token in clear text.

The endpoint contract does not change. Kernel command-line values are visible to local users, so bootstrap tokens
must be short-lived and limited to metadata exchange. Controller scripts, disk plans, and chroot argv must be treated
as privileged input.

## 8. Packaging and verification

The implementation is stdlib-only Go.

```sh
go build ./cmd/rebelot-agent
go test ./...
```

Package the binary as `/usr/bin/rebelot-agent`, install `packaging/rebelot-agent.service`, and enable
`systemd-networkd` plus the agent unit. Install `packaging/90-rebelot-dhcp.network` in
`/etc/systemd/network/` for the initial DHCP-only ephemeral configuration. `Restart=no` is intentional: automatic
process restart must not silently execute the same run again.

Source layout:

```text
cmd/rebelot-agent/       CLI and configuration wiring
api/                    Public v1alpha1 machine-agent wire types
internal/agent/         Controller API, lifecycle, and typed-step executors
examples/               Minimal example controller and run
packaging/              Example systemd and networkd configuration
RUN_SPEC.md             Normative v1alpha1 run and result wire contract
ARCHITECTURE.md         Boot, lifecycle, security, and packaging
```
