# Benchmarking & Hardware Telemetry

Nebu supports online prompt suites and offline `llama-bench` parameter sweeps with opt-in GPU and CPU hardware telemetry, phase-separated summaries, and persisted telemetry timeseries.

## Telemetry Backends

- **GPU telemetry (`sample_gpu`)**: Uses native NVML (`libnvidia-ml.so.1`) via `purego` when available, collecting per-GPU utilization, memory utilization, VRAM used, power draw, SM/memory clocks, P-state, temperature, PCIe link generation/width, and PCIe RX/TX throughput (`nvmlDeviceGetPcieThroughput`). Falls back to `nvidia-smi` CSV queries and `nvidia-smi dmon` when NVML is absent or when `benchmarks.nvidia_smi_bin` is explicitly set.
- **CPU PMU counters (`sample_perf`)**: Uses native Linux `perf_event_open` directly (requiring no `perf` CLI binary in the image) or an explicit/discovered `perf` binary to measure `cycles`, `instructions`, `ipc`, `cache-misses`, and `llc-load-misses`.
- **Host preflight & diagnostics**: Run `nebu doctor` (or inspect `host_profile` -> `telemetry`) before starting benchmarks to verify `telemetry.perf` and `telemetry.pcie` availability and permissions.

## Configuring Tool Paths

Set tool paths in `config.yaml` or via environment variables:

```yaml
benchmarks:
  perf_bin: /usr/bin/perf
  nvidia_smi_bin: /usr/bin/nvidia-smi
```

Equivalent environment variables:

- `NEBU_BENCHMARKS_PERF_BIN`
- `NEBU_BENCHMARKS_NVIDIA_SMI_BIN`

## Container Requirements

Collecting Linux PMU counters and NUMA memory binding inside Docker or Podman containers requires kernel permissions that default container profiles restrict:

1. **Linux `perf` / `perf_event_open`**:
   - Grant `CAP_PERFMON` (`cap_add: [PERFMON]`).
   - Allow the `perf_event_open` syscall in the container's seccomp profile (Docker's default seccomp profile blocks `perf_event_open` with `EPERM`/`ENOSYS`).
   - On the host, ensure `kernel.perf_event_paranoid <= 2` for user-space (`:u`) counters or `<= 1` for kernel + user counters:
     ```sh
     sudo sysctl -w kernel.perf_event_paranoid=1
     ```
   - Optional: mount or install a matching `perf` binary and point `NEBU_BENCHMARKS_PERF_BIN` to it. Without a `perf` binary, Nebu automatically uses `perf_event_open` directly.
2. **NUMA memory binding (`set_mempolicy`)**:
   - Grant `CAP_SYS_NICE` (`cap_add: [SYS_NICE]`) or allow `set_mempolicy` in seccomp.
3. **Physical memory DIMM inspection (`memory-hw`)**:
   - Reading `/sys/firmware/dmi/tables/DMI` requires root or `CAP_DAC_READ_SEARCH`. When restricted, Nebu falls back to `/sys/devices/system/edac/mc` if available and otherwise reports an explicit unavailable reason without failing host probing.

Example `compose.yaml` additions on a trusted host:

```yaml
services:
  nebu:
    cap_add:
      - SYS_NICE
      - PERFMON
    security_opt:
      - seccomp=unconfined
    environment:
      NEBU_BENCHMARKS_PERF_BIN: /usr/bin/perf
```

## Telemetry Export

Fetch or export persisted per-sample hardware telemetry for any completed benchmark run:

```sh
nebu bench telemetry <benchmark-id> --format csv --out telemetry.csv
nebu bench telemetry <benchmark-id> --phase decode --format json
```
