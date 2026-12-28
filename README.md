# rebelot-agent

> [!WARNING]
> **This tool erases whole disks.** It runs as root and executes the disk plans, scripts, and commands its controller
> sends. Run it only on machines whose data you can lose, with a controller you trust.
>
> It is **alpha** software: the API may change, and it has been tested in virtual machines, not on a range of real
> hardware. Plain HTTP gives anyone on the network path control of the machine, so use it only on a trusted,
> isolated network.

`rebelot-agent` is a small Go agent that runs in the rebelot ephemeral provisioning OS or in a deployed OS. It
contacts the controller outbound, exchanges an ephemeral bootstrap token for machine metadata, downloads one immutable
typed provisioning run, executes its steps sequentially, reports lifecycle transitions and results, and finally either
reboots or remains idle as instructed by the controller.

Step kinds are host `script`, destructive exact-GPT `partition`, streaming `flash`, target-system `chroot`, and redundant-ESP `boot`. The
controller owns machine identity, disk planning, step ordering, and completion policy. The agent has no inbound
listener, task scheduler, parallel execution, automatic step retry, or disk selection/replanning logic.

See [RUN_SPEC.md](RUN_SPEC.md) for the complete `rebelot/v1alpha1` wire contract and a full provisioning payload.
[ARCHITECTURE.md](ARCHITECTURE.md) describes boot, lifecycle, security, and packaging.

## How it works

1. iPXE chainloads the ephemeral kernel/initrd with a controller URL and bootstrap token in the kernel arguments.
2. `systemd-networkd` configures DHCP; the agent does not manage interfaces itself.
3. The agent reports `agent_started` and `network_ready` as soon as the controller is reachable.
4. In ephemeral mode it exchanges the bootstrap token for a `machine_id` and agent token.
5. It downloads and validates one machine-bound run, then executes each typed step sequentially.
6. It reports every stage and posts each step's exit state, bounded output, and error before continuing.
7. After all results are acknowledged and mounts are cleaned up, it reports `completed` and performs the requested
   action:
   - `idle`: report `idle` and leave the machine running without fetching the run again;
   - `reboot`: report `rebooting`, sync, and reboot the machine.

A failed or timed-out step stops the run, suppresses reboot, and leaves the agent idle. Temporary controller errors
are retried without advancing the lifecycle.

## Build

Go 1.26.12 or newer is required; older 1.26 releases have known vulnerabilities in the standard library. The module has no third-party dependencies.

```sh
make build
```

The binary is written to `bin/rebelot-agent`.

## Try it

`examples/controller` is a minimal controller for one machine, for experiments only. The default run prints a greeting
and does not touch any disk. In one terminal:

```sh
go run ./examples/controller --bootstrap-token try-me
```

In another:

```sh
bin/rebelot-agent --config /nonexistent --work-dir /tmp/rebelot \
  --controller http://127.0.0.1:8080 --bootstrap-token try-me
```

The controller prints each stage and the script output. The agent then stays idle; stop it with Ctrl+C. Pass `--run`
to serve another run, but note that `partition` steps **destroy the disks they list**.

## Ephemeral configuration

Pass these values through the chainloaded kernel command line:

```text
rebelot.controller=http://10.0.0.10 rebelot.bootstrap=<single-use-token>
```

For example:

```ipxe
#!ipxe
kernel http://10.0.0.10/boot/vmlinuz \
  ip=dhcp \
  rebelot.controller=http://10.0.0.10 \
  rebelot.bootstrap=<single-use-token>
initrd http://10.0.0.10/boot/initramfs.img
boot
```

The agent reads `/proc/cmdline` when no explicit or persistent configuration supplies these values. For direct
execution, equivalent flags are available:

```sh
bin/rebelot-agent \
  --controller http://10.0.0.10 \
  --bootstrap-token '<single-use-token>'
```

## Persistent configuration

A deployed machine uses `/etc/rebelot/agent.json`:

```json
{
  "controller": "https://controller.example",
  "machine_id": "machine-01",
  "agent_token": "secret-agent-token"
}
```

When this configuration supplies a machine ID and agent token, metadata exchange is skipped.

After every step passes, a run containing a `flash` step also makes the agent write this file into the installed system
(mode `0600`), with the controller URL, machine ID, and long-lived agent token it is using. An agent in that
system then contacts the controller and requests a run on every boot, so the controller must not return the
provisioning run again; it should return a new run with no steps and `idle` completion. The agent never stores the
bootstrap token. For images installed any other way, deployment tooling must create the file.

Configuration precedence is flags/environment, then the JSON file, then kernel arguments.

| Flag | Environment | Default |
|---|---|---|
| `--config` | `REBELOT_CONFIG` | `/etc/rebelot/agent.json` |
| `--controller` | `REBELOT_CONTROLLER` | discovered |
| `--bootstrap-token` | `REBELOT_BOOTSTRAP_TOKEN` | discovered |
| `--machine-id` | `REBELOT_MACHINE_ID` | empty |
| `--agent-token` | `REBELOT_AGENT_TOKEN` | empty |
| `--work-dir` | `REBELOT_WORK_DIR` | `/run/rebelot` |
| `--kernel-cmdline` | `REBELOT_KERNEL_CMDLINE` | `/proc/cmdline` |
| `--retry-interval` | — | `5s` |
| `--request-timeout` | — | `30s` |
| `--step-timeout` | — | `5m` |
| `--heartbeat-interval` | — | `15s`; `0` disables heartbeats |
| `--output-limit` | — | `65536` bytes per stream; `0` disables capture |

Run `bin/rebelot-agent --help` for the complete flag list.

## Controller API

| Endpoint | Purpose |
|---|---|
| `POST /agent/v1/status` | Report an idempotent lifecycle event |
| `POST /agent/v1/heartbeat` | Report liveness, current step, and download progress (best effort) |
| `POST /agent/v1/metadata` | Exchange bootstrap credentials for machine identity |
| `GET /agent/v1/run` | Return an immutable machine-bound run, ordered typed steps, and completion action |
| `POST /agent/v1/steps/{id}/result` | Report and acknowledge a step result |

The agent validates the entire `rebelot/v1alpha1` run before starting any step, applies per-step timeouts, kills timed
out process groups, and retains bounded stdout/stderr tails. Controller acknowledgement and result deduplication are
specified in [RUN_SPEC.md](RUN_SPEC.md#8-report-each-step-result); the other endpoint contracts are in
[ARCHITECTURE.md](ARCHITECTURE.md#4-controller-http-api).

## Provisioning behavior

Partition steps apply controller-computed GPT layouts, verify optional disk serial/WWN identity preconditions, remove RAID/LVM left on those disks by an earlier installation (refusing if it also uses an unplanned disk), create mdadm RAID 0/1/5/6/10 arrays, create LVM2 VGs/LVs on partitions or arrays, format direct partitions/arrays/LVs as ext4, xfs, vfat, or swap, self-bind the staging target as private to isolate mount propagation, and mount the staging tree.
Boot steps copy the primary ESP's `/EFI` tree to redundant ESPs, delete any matching stale firmware entries in NVRAM, and register every formatted ESP—including the primary—via `efibootmgr`, with the firmware boot order following the plan's entry order.
LUKS encryption is not implemented.
Flash steps stream a compressed tar archive through zstd into the mounted target, verify SHA-256 over compressed
bytes, and use `.rebelot-incomplete` to mark unfinished extraction. Chroot steps manage API/bind mounts for one argv
command in the installed system. Host scripts and target chroot commands are distinct; see the
[step semantics](RUN_SPEC.md#2-common-step-rules) before constructing a run.

## Image packaging

Install the binary and systemd unit:

```sh
install -m 0755 bin/rebelot-agent /usr/bin/rebelot-agent
install -m 0644 packaging/rebelot-agent.service /etc/systemd/system/rebelot-agent.service
```

For the initial DHCP-only ephemeral image, also install:

```sh
install -m 0644 packaging/90-rebelot-dhcp.network /etc/systemd/network/90-rebelot-dhcp.network
systemctl enable systemd-networkd rebelot-agent
```

`Restart=no` in the unit is intentional: restarting the process must not silently execute the same run again. Reboot
completion requires root or `CAP_SYS_BOOT`.

HTTP boot and controller traffic are supported for the initial trusted provisioning network. Use HTTPS for
chainloading, agent/controller traffic, and image downloads when operating outside that trust boundary.

## Development

```sh
make all          # gofmt check, go vet, tests and binary
make test         # unit and fake-controller integration tests
make test-race    # tests with the race detector
make vulncheck    # known vulnerabilities (downloads govulncheck)
make fmt          # format source
make clean        # remove bin/
make help         # list targets
```

## Security

See [SECURITY.md](SECURITY.md) to report a vulnerability.

## License

Licensed under the [Apache License 2.0](LICENSE).
