# Isolate Go tools from the ShadowDNS module

Keep each external Go CLI in its own module under `tools/<tool>/`, with its own pinned dependencies. A change to a load generator, linter, or packager must not change the library versions selected for the server or another tool. This costs extra module maintenance, but avoids coupling benchmark results to unrelated tool upgrades.

The project's own black-box benchmark belongs in a separate module at `test/benchmark/`, not under `tools/`. It exercises server binaries rather than importing server internals. Root-module test and lint commands do not cover this nested module, so it needs explicit checks.

A module pins the tool's build dependencies, not its working directory. Tools that inspect or package the project still run against the project root.
