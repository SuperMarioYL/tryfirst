# Changelog

All notable changes to Tryfirst are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.2.0] - 2026-12-29

Correctness and reliability release for the existing CLI surface.

### Fixed

- **Live gate caps stop the run immediately.** A single response that crosses
  the 50k token cap records `cap_hit` without waiting for another request, the
  90-second gate limit stops an idle demo, streaming SSE responses count OpenAI
  and Anthropic usage (or derive tokens when the stub provides none), and the
  live sandbox timeout is bounded by `min(--timeout, gate TimeLimit)`. A
  gate-stopped run kills the container, seals the receipt with `cap_hit: true`
  and exit code 124, and prints a gate note on stderr.
- **Upstream `/v1` prefix applied once.** `TRYFIRST_UPSTREAM_BASE_URL` values
  that already end in `/v1` (or `/v1/`) no longer produce `/v1/v1/...`
  requests, while bare client paths still reach `/v1/...`.
- **Clean interruption and Docker failure handling.** `SIGINT`/`SIGTERM` and
  Docker CLI/daemon failures (`exit 125`, killed CLI, `docker: ` stderr) stop
  and remove the container by name, exit non-zero, and write no receipt
  instead of sealing a repository `fails` verdict.
- **Per-run receipt identity and atomic writes.** Receipts use the
  `<owner>-<repo>-<ident8>-<run_id>` stem derived from the canonical source
  and commit, so same-named local directories, different hosts, and repeated
  runs never overwrite each other. The log, JSON, and HTML are rendered first
  and renamed into place together; a failed write leaves existing files intact.
- **Image build failures are recorded.** A failed `docker build` becomes a
  sealed `fails` receipt with the build error on stderr and no container
  started, instead of exiting 1 with no report.
- **UTF-8 BOM normalization.** A leading BOM in `package.json`,
  `pyproject.toml`, `README`, and `SKILL.md` is stripped before parsing, so
  valid manifests detect identically with or without a BOM.

## [0.1.0] - 2026-11-25

First release.

### Added

- **Detect and plan (m1).** `tryfirst plan <repo>` copies or clones a repository,
  resolves the commit, and derives install and demo commands from `package.json`,
  `pyproject.toml`, `requirements.txt`, or a positively-matched README quickstart
  section. Every command carries its evidence (`package.json:scripts.start`,
  `README:## Quick Start > bash fence @L66`), `--json` writes `plan.json`, and a
  repository with nothing runnable returns `no_runnable_demo` with a reason
  instead of an error.
- **Isolated sandbox (m2).** `tryfirst run <repo>` renders a per-run image from a
  cached base (`python:3.12-slim`, `node:22-slim`, `debian:bookworm-slim`), starts
  a deterministic OpenAI/Anthropic-compatible stub on `127.0.0.1:8787` inside the
  container, runs the demo under `--network none`, prints the exit code and the
  captured output, then removes the container, the per-run image, and the temp
  checkout.
- **Receipt and report (m3).** Every run writes a digest-sealed
  `tryfirst/receipt@1` JSON, a self-contained offline HTML report with the verdict,
  the plan provenance, model-call counts, logs, and artifact hashes, and a `.log`
  file, all under `--report-dir` (default `tryfirst-report`). `--keep` leaves the
  cloned work directory in place for inspection.
- **Live gate and gc (m4).** `--model live` proxies model calls through a
  host-side gate that holds the operator credential, gives the container only a
  per-run ephemeral token, and stops the run at 20 requests, 50k tokens, or 90
  seconds; a missing upstream fails closed before any container starts.
  `tryfirst gc` prunes Tryfirst-labelled images older than seven days.

[0.2.0]: https://github.com/SuperMarioYL/tryfirst/releases/tag/v0.2.0
[0.1.0]: https://github.com/SuperMarioYL/tryfirst/releases/tag/v0.1.0
