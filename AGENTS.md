# Working with Moka

Choose the guide that matches what you're changing:

- **Building a Java application or library with Moka:** Read [the application guide](docs/agents.md). Start with the project's `moka.toml`, `src/main`, and `src/test`. Use `moka lint`, `moka test`, and `moka build` to check your changes.
- **Contributing to Moka itself:** Read [CONTRIBUTING.md](CONTRIBUTING.md) before changing this repository. Run `make verify` before pushing. Fix or revert performance regressions; never bypass the hooks, remove a failing benchmark, weaken a limit, approve an exception, or reset the reference on your own.

Moka's contributor setup, Git hooks, and benchmarks belong only in this repository. Keep them out of applications created with `moka new` or `moka init`.
