# Documentation

- [Architecture](architecture.md) — `columnbatch` GC-invisible batch layout, VCSB stripe wire format, physical encodings, compressed-domain operators, Go 1.27 SIMD kernels, `vibemem` slab leasing, `colview`, `pipe`, `backupimage`, `rans`, `alp`, `bwv1`, `structuralfsst`, `structural`, `tabledict`, `vcd1`, `vdf1`, `bloom`, `swar`, `codec`, `paxblock`, `vcs1`, `vli1`, `vli2`, `vkl1`, `vjw1`, `vrs1`, `termposting`, `bp128`, `crc32cpatch`, and concurrency rules.
- [API Reference](api.md) — exported constants, errors, types, functions, and methods across all packages (`columnbatch`, `colview`, `pipe`, `backupimage`, `rans`, `alp`, `bwv1`, `structuralfsst`, `structural`, `tabledict`, `vcd1`, `vdf1`, `bloom`, `swar`, `codec`, `paxblock`, `vcs1`, `vli1`, `vli2`, `vkl1`, `vjw1`, `vrs1`, `termposting`, `bp128`, `crc32cpatch`).
- [Testing & Verification](testing.md) — unit tests, `-race`, `GOEXPERIMENT=simd`, fuzz smoke targets, benchmarks, and cross-compilation matrix.
