# sig

Minimal PID 1 signal forwarder and zombie reaper for container workloads.

`sig` starts a child process, forwards received OS signals to it, reaps orphaned zombie processes (`SIGCHLD`), and exits with the child's exit code (`128 + signal` when terminated by a signal).

## Usage

```sh
sig [flags] [--] <command> [args...]
```

Flag parsing stops at the first non-flag argument, so flags passed after `<command>` are forwarded directly to the child process.

## Configuration

| CLI Flag | Environment Variable | Default | Description |
| --- | --- | --- | --- |
| `--redeliver-interval` | `SIG_REDELIVER_INTERVAL` | `0` (disabled) | Interval for periodic signal redelivery (Go duration, `0` or `>= 10ms`, e.g. `5s`). |
| `--redeliver-signals` | `SIG_REDELIVER_SIGNALS` | `SIGTERM` | Comma-separated signal names eligible for redelivery (case-insensitive, optional `SIG` prefix). `SIGCHLD`, `SIGKILL`, and `SIGSTOP` are rejected. |
| `--verbose` | `SIG_VERBOSE` | `false` | Log signal forwarding and redelivery events to `stderr`. |

CLI flags take precedence over environment variables.

## Periodic Signal Redelivery

By default, each received signal is forwarded once. When `--redeliver-interval` (or `SIG_REDELIVER_INTERVAL`) is set to a positive duration, receiving an eligible signal forwards it immediately and re-sends it at that fixed interval until the child exits. Receiving the same signal again resets its timer rather than stacking timers.

### Caveats and Side-Effects

Only enable periodic redelivery when the child's signal handler for the configured signals is idempotent (for example, Laravel `queue:work` where `SIGTERM` sets a quit flag and works around PHP's dropped-signal bug in `ext/pcntl` when a blocking internal C call throws an exception).

- **Two-stage shutdown handlers:** Do not enable redelivery for applications that treat a second `SIGTERM` or `SIGINT` as an immediate abort.
- **Non-idempotent signals:** Avoid configuring signals such as `SIGHUP`, `SIGUSR1`, or `SIGUSR2` unless repeating them is safe.
- **Timed syscalls (`EINTR`):** While a child finishes in-flight work, periodic signal delivery interrupts timed syscalls (`sleep`, `poll`, `epoll_wait`, socket timeouts) that Linux does not automatically restart under `SA_RESTART`. Choose an interval (such as `5s` or `10s`) that balances prompt recovery against interruption frequency.
