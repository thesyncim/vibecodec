# Documentation

- [Architecture](architecture.md) — `columnbatch` GC-invisible batch layout, VCSB stripe wire format, physical encodings, compressed-domain operators, Go 1.27 SIMD kernels, `vibemem` slab leasing, `colview` zero-alloc slice views, and concurrency rules.
- [API Reference](api.md) — exported constants, errors, types, functions, and methods across `columnbatch` and `colview`.
- [Testing & Verification](testing.md) — unit tests, `-race`, `GOEXPERIMENT=simd`, fuzz smoke targets, benchmarks, and 5-target cross-compilation matrix.
