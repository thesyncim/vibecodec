# Documentation

- [Architecture](architecture.md) — `columnbatch` GC-invisible batch layout, VCSB stripe wire format, physical encodings, compressed-domain operators, Go 1.27 SIMD kernels, `vibemem` slab leasing, `colview`, `pipe`, `backupimage`, `rans`, `alp`, `bwv1`, `structuralfsst`, `vcd1`, `vdf1`, `bloom`, `swar`, `codec`, and concurrency rules.
- [API Reference](api.md) — exported constants, errors, types, functions, and methods across `columnbatch`, `colview`, `pipe`, `backupimage`, `rans`, `alp`, `bwv1`, `structuralfsst`, `vcd1`, `vdf1`, `bloom`, `swar`, and `codec`.
- [Testing & Verification](testing.md) — unit tests, `-race`, `GOEXPERIMENT=simd`, fuzz smoke targets, benchmarks, and cross-compilation matrix.
