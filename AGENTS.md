# Working with Moka

Choose the guide that matches what you're changing:

- **Building a Java application or library with Moka:** Read [the application guide](docs/agents.md). Start with the project's `moka.toml`, `src/main`, and `src/test`. Use `moka lint`, `moka test`, and `moka build` to check your changes.
- **Contributing to Moka itself:** Read [CONTRIBUTING.md](CONTRIBUTING.md) before changing this repository. Run `make verify` before pushing. Fix or revert performance regressions; never remove a failing benchmark, weaken a limit, approve an exception, or reset the reference on your own.

Start Moka changes from `dev` and target `dev` with pull requests. Reserve `main` for releases. Keep contributor checks and benchmarks out of applications created with `moka new` or `moka init`.
