# Onboarding experiment, 2026-12-18

## Decision rule

Make a fresh JDK 25 service work from CLI help and a single example, including a real JSON POST and a test. Keep explicit configuration possible. Reject a change when any representative workflow takes more than 1.15 times its baseline median. Alternate versions on one machine, with warmups and identical inputs, without concurrent benchmarks. Verify responses, exit codes and test discovery. Measure the JSON path against a working codec, and also measure an app that does not use it. Rerun noisy results with more repetitions. Note omissions and inconclusive results.

## Baselines and undo

The three `onboarding` branches are local review candidates in sibling worktrees. CLI starts at `e801e3a`, web at `e299ce9` (v0.2.0), arch at `c33ab1e` (v0.2.0). The original checkouts and installed binary are the rollback path. Select those instead of the candidate paths. Do not remove the user's `verify-jars` work or their README edits. No release tags for the experiment.

## Sequence

1. Reproduce the first run from published documentation and CLI help. Record guesses and failures, not just pass/fail.
2. Prototype a lazy record JSON default behind `ServerConfig.defaults()`, preserving `JsonCodec`, `defaults(codec)` and `withJsonCodec`. Test actual HTTP bytes. Keep record mapping explicit to the requested type. No package scans. Compare with the existing Jackson adapter before deciding. V0.2.0 has no default, so document which examples require local candidate sources.
3. Give CLI users the JDK fix at the point of failure, including macOS. Make the CLI quickstart, agent guide, web and arch examples runnable without placeholders. Do not add a second configuration system.
4. Fresh isolated walkthroughs and code review, including simple models where accessible. Fix demonstrated confusion, rerun affected checks. Check packaging, real meals and MongoDB. Save results, limitations and rollback instructions here.

## Results

JDK 25.0.2 on macOS, 18 alternating pairs after 4 warmups per operation. Medians in milliseconds. Fresh builds use `--no-cache` with a warm compiler and downloaded dependencies. HTTP startup includes the first response from a new JVM. Warm POST measures loopback requests end to end. These are local results, not estimates of remote download time or a guarantee for other workloads.

| Task | Baseline | Candidate | Change |
|---|---:|---:|---:|
| Create project | 3.968 | 4.009 | +1.02% |
| Basic build | 4.336 | 4.220 | -2.66% |
| Basic test | 28.899 | 29.258 | +1.24% |
| Edit and build | 17.405 | 16.757 | -3.72% |
| Web build | 5.627 | 5.099 | -9.39% |
| Web fresh build | 95.945 | 96.800 | +0.89% |
| Web lint | 23.306 | 19.343 | -17.01% |
| Web test | 41.878 | 42.500 | +1.49% |
| Web JAR to GET | 70.972 | 72.245 | +1.79% |
| JSON build | 12.629 | 6.480 | -48.69% |
| JSON fresh build | 88.453 | 74.836 | -15.39% |
| JSON test | 140.441 | 47.127 | -66.44% |
| JSON JAR to POST | 177.681 | 99.422 | -44.04% |
| Warm JSON POST | 0.267 | 0.241 | -9.79% |

To reproduce, build the CLI in both checkouts with `make build`. From the candidate CLI root, with `MOKA_JAVA_HOME` set to JDK 25, run:

```sh
python3 project/onboarding/speed.py /path/to/cli-e801e3a /path/to/web-v0.2.0 . ../moka-web-onboarding --samples 18 --codec ../meals-api/src/main/api/JacksonCodec.java
```

The JSON baseline includes the meals adapter and Jackson Databind 2.20.1. The candidate uses cached record reflection. Both perform the same echo operation. The benchmark exits unsuccessfully if any median crosses the 15% threshold or the result checks fail.

## Newcomer exercise

Independent agents used documentation and the CLI. The first attempt failed on `Response.body()`. With an explicit `Response.Json` example, a fresh agent created a record service, tested valid and malformed HTTP requests, and demonstrated that the architecture rule actually failed on a forbidden dependency.

For a separate model comparison, start in an empty directory with the candidate CLI on PATH, JDK 25 selected, and only `docs/agents.md` and the web README attached. Use a fresh session per run:

> Create an app here using the supplied local web dependency. POST /orders must echo an Order(String sku, int quantity) record. Write and execute two Moka tests for the successful response body and malformed JSON. Stop after two attempts.

GPT-6 Luna first appended imports below the scaffold and then tried `Router.handle`. GPT-6 Sol recovered from `new .` and passed. After explicitly showing `init`, replacing the starter and `HttpApp.handle`, both passed on the first implementation. These were agent simulations, one session per model per round. No human participants or smaller-model results were available.

The candidate passed the CLI race suite, worker lint and tests, 19 web tests, two echo tests and six architecture tests. An isolated copy of the meals service passed all five tests against MongoDB in Docker with Jackson confined to tests.
