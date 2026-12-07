# Design under test: provenance

`dut/rv-secure-boot-soc/` is an unmodified snapshot of the RTL from the
`rv-secure-boot-soc` project, a small RISC-V SoC with a SHA-256 accelerator.
tidepool uses it as the workload for its regression runner. tidepool never
edits these files; testbench access to internal signals is set up from the
outside in `tb/soc/soc.vlt`.

| | |
|---|---|
| Source project | `rv-secure-boot-soc` (same author as tidepool) |
| Source commit | `8170884765cfb266f92d323f8eaa5763e38be549` (2026-10-18) |
| Snapshot taken | 2026-12-06 |
| Copied | `rtl/` (8 files), `rtl/third_party/picorv32/` (2 files), `generated/` (7 files), `LICENSE` |
| Not copied | firmware, boot ROM, cocotb tests, tools, the original Verilator harness |

## Licences

* The SoC RTL (`rtl/*.v`, `generated/*`) is MIT licensed. See
  `rv-secure-boot-soc/LICENSE`.
* The CPU core, `rtl/third_party/picorv32/picorv32.v`, is
  [PicoRV32](https://github.com/YosysHQ/picorv32) by Claire Xenia Wolf, ISC
  licensed. See `rv-secure-boot-soc/rtl/third_party/picorv32/COPYING`. It is
  third-party code and was not written for this project or for the SoC.

## File checksums

`dut/SHA256SUMS` lists the SHA-256 of every snapshot file as copied. The test
in `dut/snapshot_test.go` (run by `go test ./...` and `make check-dut`)
recomputes them, so an accidental edit to the snapshot is caught.

## What the SoC is

`soc_top` wires a PicoRV32 core (configured as plain RV32I: no multiply, no
compressed instructions) to a boot ROM, RAM, flash, OTP, a UART, a timer, the
SHA-256 accelerator and a small system-control block. The parts tidepool's
testbenches rely on:

| Region | Base | Size | Used by the testbench for |
|---|---|---|---|
| ROM | `0x0000_0000` | 32 KB | the generated test program (reset vector is 0) |
| RAM | `0x1000_0000` | 256 KB | a 4 KB scratch window for loads and stores |
| SYSCTL.HALT | `0x4000_3008` | 4 B | the store that ends the test |

The full register map is in `rv-secure-boot-soc/generated/REGISTERS.md`.
