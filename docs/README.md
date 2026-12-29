# Documentation

- [Architecture](architecture.md) — `columnbatch` GC-invisible batch layout, VCSB stripe wire format, physical encodings, compressed-domain operators, Go 1.27 SIMD kernels, `vibemem` slab leasing, `colview` zero-alloc slice views, `pipe` compressed-domain and radix SWAR operators, `backupimage` BKI1 streaming format, and concurrency rules.
- [API Reference](api.md) — exported constants, errors, types, functions, and methods across `columnbatch`, `colview`, `pipe`, and `backupimage`.
- [Testing & Verification](testing.md) — unit tests, `-race`, `GOEXPERIMENT=simd`, fuzz smoke targets, benchmarks, and cross-compilation matrix.
