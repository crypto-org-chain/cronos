# AGENTS.md

This file provides guidance to coding agents when working with code in this repository. Most tools
read it natively; Claude Code loads it via `CLAUDE.md`, Gemini CLI via `.gemini/settings.json` and Aider
via `.aider.conf.yml`.

## What this is

Cronos is an EVM-compatible Cosmos SDK blockchain (the Crypto.org EVM chain). It is built on top of
**Ethermint** (EVM execution, imported from `github.com/crypto-org-chain/ethermint`, a fork) and the
**Cosmos SDK**, with **CometBFT** consensus and **IBC-go**. The daemon binary is `cronosd`.

## Development workflow

### Build, test, lint

```bash
make build          # -> build/cronosd  (respects NETWORK=mainnet|testnet, LEDGER_ENABLED)
make install        # go install ./cmd/cronosd
make test           # go unit tests, ALWAYS with -tags=objstore
make lint           # golangci-lint (v2.1.6) + go mod verify
make lint-fix       # auto-fix Go lint issues
make lint-py        # flake8 for integration_tests python
make lint-py-fix    # isort + black
make vulncheck      # govulncheck ./... over the resolved module graph
```

**The `objstore` build tag is required for tests.** Running `go test ./...` without it will fail to
compile parts of the store layer. Use:

```bash
go test -tags=objstore ./app/...                       # a package
go test -tags=objstore -run TestName ./x/cronos/keeper # a single test
make test-race-mempool                                 # mempool concurrency tests (needs -race)
```

Default build tags: `netgo objstore pebbledb mainnet nativebyteorder ledger`. `ledger` is on by default
(`LEDGER_ENABLED=true`) and the build fails without gcc; set `LEDGER_ENABLED=false` to skip it.
`COSMOS_BUILD_OPTIONS=rocksdb make install` builds with the RocksDB backend (needs cgo + rocksdb libs);
a bare `go build`/`ls` in this repo may print harmless "Package rocksdb was not found" pkg-config
warnings from cgo probing — ignore them.

### Nix / dev environment

Building and CI rely heavily on **Nix**. `gomod2nix.toml` mirrors `go.mod` — after changing Go deps run
`gomod2nix generate` to regenerate it, or CI will fail.

```bash
nix develop            # default dev shell (go, gomod2nix, nixfmt)
nix develop .#rocksdb  # adds rocksdb libs for the rocksdb backend
nix develop .#full     # adds the integration-test environment (test-env)
```

### Integration tests (Python / pytest, via Nix)

Integration tests live in `integration_tests/` and drive real `cronosd` nodes with **pystarport**.
They are orchestrated with Nix, not plain pytest.

```bash
make run-integration-tests                    # runs everything via scripts/run-integration-tests
TESTS_TO_RUN=upgrade make run-integration-tests  # run only tests with a given pytest marker

# Manual, inside the nix shell:
nix-shell ./integration_tests/shell.nix
cd integration_tests && pytest -m upgrade       # select by marker
pytest -k test_basic                              # select by test name
pytest -k cronos    # some tests run on both geth and cronos; filter by platform
```

`TESTS_TO_RUN` maps to pytest markers (see `integration_tests/pytest.ini`). Node topologies are defined
by jsonnet configs in `integration_tests/configs/`.

### Protobuf

Proto sources are in `proto/{cronos,e2ee,memiavl}`. Generation runs in a Docker proto-builder image:
```bash
make proto-gen           # regenerate Go from .proto
make proto-lint          # buf lint
make proto-format        # clang-format
make proto-check-breaking
```
`memiavl` protos are checked for breaking changes against the external `cronos-store` repo.

## Architecture

### App wiring (`app/app.go`)
`CronosApp` composes standard Cosmos SDK modules + Ethermint's `x/evm` and `x/feemarket` + the two
custom modules below. Read `app/app.go` to find keeper wiring, store keys, ante handlers, and upgrade
handler registration. Related app-level files:
- `app/upgrades.go` — chain upgrade handlers (each network upgrade adds a handler here).
- `app/forks.go`, `app/unblockable.go`, `app/block_address.go` — block-level address blocking / forks.
- `app/mempool/` — a custom app-side mempool with lock-free admission (`preverify.go`), gossip,
  encode/decode caches, and panic recovery (`recover.go`). Concurrency-sensitive; changes here must pass `make test-race-mempool`.

### Custom store backends (the performance core)
Cronos does **not** use the vanilla IAVL store for production. Two swappable subsystems, both wired in
`app/app.go` and selected by app options / CLI flags:
- **memiavl** — an optimized IAVL replacement (from `github.com/crypto-org-chain/cronos-store`).
  Set up via `memiavlstore.SetupMemIAVL(...)`. Note: memiavl's in-memory cache is only enabled when
  neither block-stm nor optimistic execution is active (it is not concurrency-safe).
- **versiondb** — a separate historical-state store fed by a `StreamingService` (enabled with
  `versiondb.enable`). When on, a custom store loader (`app/storeloader.go`) constrains the loaded IAVL
  version to not exceed the versiondb version to avoid gaps. Managed via `cronosd changeset`
  (`cmd/cronosd/cmd/versiondb.go`, only in `rocksdb` builds).
DB opening / migration lives in `cmd/cronosd/opendb/` and `cmd/cronosd/dbmigrate/`.

### `x/cronos` — the glue module (`x/cronos/`)
The core custom module. It "glues IBC, gravity bridge, and Ethermint together through hooks and token
mapping" (see `x/cronos/spec/`). Key responsibilities:
- **Token mapping**: converts IBC / gravity assets to CRC20 (ERC20) contracts on arrival, and handles
  the 8↔18 decimal conversion for the CRO gas token. State layout is in `x/cronos/spec/02_state.md`.
- **EVM hooks** (`keeper/evm_hooks.go`): `LogProcessEvmHook` translates specific contract event logs
  into native Cosmos module calls (e.g. sending tokens over IBC from a contract).
- **Stateful precompiles** (`keeper/precompiles/`): `bank`, `ica`, `relayer` precompiled contracts that
  let EVM contracts call native modules. They use `ExtStateDB.ExecuteNativeAction` to run SDK logic
  inside EVM execution. `keeper/permissions.go` gates who can call what.
- **Middleware** (`middleware/`) and IBC callback wiring (`keeper/ibc.go`).

### `x/e2ee` — end-to-end encryption module (`x/e2ee/`)
Lets users register encryption public keys on-chain and exchange encrypted messages. Includes a keyring
integration (`x/e2ee/keyring/`) and `autocli` command wiring.

### Entry point & CLI (`cmd/cronosd/`)
`main.go` → `cmd/root.go` builds the root command. Custom subcommands beyond the standard SDK set, under
`cmd/cronosd/cmd/`: `changeset` (versiondb tooling, `rocksdb` builds only) and `database` (alias `db`)
with `migrate` and `patch` for DB maintenance.
Address bech32 prefixes are network-dependent (`cmd/cronosd/config/prefix_{mainnet,testnet}.go`),
selected by the `NETWORK` build tag.

## Dependencies & security-review scope

Most of Cronos's attack surface is **not in this repo** — it lives in a handful of large upstream
dependencies, and for the most important ones Cronos runs **`crypto-org-chain` forks pinned via
`replace` directives in `go.mod`, not the upstream versions**. When reviewing code, auditing behavior,
or scanning for vulnerabilities, you MUST read the forked source (the `replace` target), not the
upstream project on GitHub — the fork can and does differ. Resolve the actual code with
`go list -m -f '{{.Dir}}' <module>` (there is no `vendor/` directory).

| Concern | Module (import path) | Actual source after `replace` | Pinned version |
|---|---|---|---|
| Cosmos SDK (app framework, auth/bank/gov/staking, ante handlers, baseapp) | `github.com/cosmos/cosmos-sdk` (and `store/v2`, kept on the same commit) | **`github.com/crypto-org-chain/cosmos-sdk`** (fork) | `v0.50.6-...20261224134722-29ea97cceb41` (crypto-org-chain/cosmos-sdk#1912) |
| EVM execution & JSON-RPC (`x/evm`, `x/feemarket`, statedb) | `github.com/evmos/ethermint` | **`github.com/JayT106/ethermint`** (fork) | `v0.4.2-0.20261224140550-a3a7318fb13c` (crypto-org-chain/ethermint#1130) |
| Consensus / networking / mempool | `github.com/cometbft/cometbft` | **`github.com/crypto-org-chain/cometbft`** (fork) | `v0.0.0-...20261208050512-6b7f855dc4d1` (v0.40 line) |
| IAVL tree (non-memiavl stores) | `github.com/cosmos/iavl` | **`github.com/crypto-org-chain/iavl`** (fork) | `v0.0.0-...20261209163303-fce793f358c5` (release/v1.2.x) |
| Custom store: memiavl, versiondb, store | `github.com/crypto-org-chain/cronos-store/{memiavl,versiondb,store}` | **`crypto-org-chain/cronos-store`** (fork target pins) | `...20261202224826-e972919f9ff9` |
| EVM crypto / core types | `github.com/ethereum/go-ethereum` | **`github.com/crypto-org-chain/go-ethereum`** (fork) | `v1.10.20-...20261029080720-43022f1730ed` (v1.17 line) |
| IBC | `github.com/cosmos/ibc-go/v11` | upstream | `v11.2.1-rc1` |

`x/params` is removed; ethermint's `types/legacyparams` keeps `ParameterChangeProposal` decode-only for
stored gov proposals (registered by `evmenc.MakeConfig`). The `params` store stays mounted and frozen (no
module writes it) because historical queries still read it: feemarket before consensus version 4 reads
it entirely; evm at version 3 or earlier reads it entirely, and at version 4 reads the v4 per-key
layout first, falling back to `params` only for keys v4 left empty (false bools, empty denom, no extra
EIPs). See `GetParams` in ethermint's `x/evm/keeper/params.go` and `x/feemarket/keeper/params.go`.

**Security-review scope, in priority order:**
1. **`x/cronos` (this repo)** — precompiles, EVM hooks, token mapping, permissions: the bespoke,
   highest-risk custom logic (see architecture section).
2. **cosmos-sdk fork** — ante handlers, baseapp CheckTx/mempool path, module keepers. The fork diverges
   from upstream (e.g. mempool insert-before-commit, staking end-block changes — see CHANGELOG); audit
   the fork's diff, not upstream.
3. **ethermint fork** — EVM state transition, gas/fee logic (EIP-1559 floor-data-gas, EIP-7702), signer
   pre-verification. Consensus- and value-critical.
4. **cronos-store fork (memiavl/versiondb)** — state commitment and historical state; correctness bugs
   here corrupt state or break determinism.
5. **cometbft, go-ethereum, ibc-go** — larger blast radius but less Cronos-specific customization.

When checking whether a known CVE applies, compare against the **pinned fork commit**, not the nominal
upstream version string — the `v0.50.6`/`v1.10.20` prefixes are base tags; the real code is the pseudo-
version commit hash. `make vulncheck` (`govulncheck ./...`) scans the resolved module graph.

## Code style

Style is **enforced by `make lint`** (golangci-lint v2.1.6, config in `.golangci.yml`) — treat that
config as the source of truth and run `make lint-fix` before committing rather than hand-formatting.
The rules below are the ones the linters actually enforce here:

- **Formatting: `gofumpt` (with `extra-rules`) + `gci`.** Stricter than `gofmt`; let the tool format.
- **Import grouping (`gci`, custom order).** Four blocks, in this exact order, each separated by a blank
  line: (1) standard library; (2) third-party — this includes `github.com/crypto-org-chain/...`,
  `evmos/ethermint`, `ibc-go`, and `ethereum/go-ethereum`; (3) `cosmossdk.io/*`;
  (4) `github.com/cosmos/cosmos-sdk/*`. See `x/cronos/keeper/keeper.go` for the canonical layout.
- **Errors — sentinel + wrap.** Register module errors in `types/errors.go` with
  `errors.Register(ModuleName, code, msg)`, where `code` comes from a private `iota` block (code 1 is
  reserved for internal errors). Wrap at call sites with `errorsmod.Wrap`/`Wrapf`, aliasing
  `cosmossdk.io/errors` as `errorsmod`. `errorlint` is on: wrap dynamic errors with `%w` and compare
  with `errors.Is`/`errors.As` — never `==` or a type assertion on an error.
- **Doc comments on exported identifiers.** `revive`'s `exported` rule runs at *error* severity, so
  exported funcs/consts need a doc comment (bare exported types without any comment are tolerated).
- **No repeated string literals** — extract a `const` (`goconst`).
- **Tests: table-driven with `testify` suites.** Use a `suite.Suite` (e.g. `CronosTestSuite`) and a
  `testCases` slice of anonymous structs carrying a `name` and a `malleate func()` plus expected
  outcomes. Test/setup helpers must call `t.Helper()` (`thelper`).
- **Other enforced linters:** `misspell` (US spelling), `unconvert` (no redundant conversions),
  `nakedret` (avoid naked returns), `ineffassign`, `copyloopvar`, and `nolintlint` — every `//nolint`
  must be used and target a specific linter (`allow-unused: false`). `gosec` runs but G101/G107/G404
  (math/rand) and G115 (integer-overflow conversion) are intentionally excluded.

The canonical written style reference for this repo is the **Uber Go Style Guide**
(https://github.com/uber-go/guide/blob/master/style.md). Treat **Go Code Review Comments**
(https://go.dev/wiki/CodeReviewComments) as the assumed baseline, since much of it is already encoded in
the linters (e.g. `revive`'s exported-doc-comment rule). `.golangci.yml` remains the actual source of
truth for enforcement; the Uber guide just explains the intent behind those rules.

## Code comments

Default to no comment. Write one only when the code cannot say it: a non-obvious *why*, an invariant, a
consensus/determinism or security constraint, a workaround for an external bug, or a surprising edge
case. One or two lines, plain and direct.

- Never restate the code (`// loop over txs`, `// return error`).
- Never narrate the change (`// added for X`, `// moved from Y`, `// now checks Z`); that belongs in the
  commit message.
- No ticket, PR or review references unless the surrounding code already uses them.
- Only state what you have verified in the code. No guesses about callers, inputs or intent.
- Exported identifiers get a short doc comment starting with the identifier's name (see Code style);
  don't repeat the signature.
- When you change code, fix or remove comments it makes wrong. Otherwise leave existing comments alone.

## Conventions

- ABCI / consensus-affecting changes generally must be gated behind an upgrade handler in
  `app/upgrades.go` — do not change deterministic behavior unconditionally.
- Ethermint is a pinned fork; bumping it uses `scripts/go-update-ethermint.sh`. After any Go dep change,
  regenerate `gomod2nix.toml`.

## PR titles and changelog

Full rules: [`CONTRIBUTING.md`](./CONTRIBUTING.md#pr-titles). In short:

- PR title (it becomes the commit on `main`): Conventional Commits, `type(scope): summary`, `!` for
  consensus- or client-breaking changes; one lowercase imperative sentence stating the intent, no period.
- PR body: the problem, then the solution.
- Changelog: one entry per PR under `## UNRELEASED` in `CHANGELOG.md`, only when users of the chain,
  node or RPC see a change, in `State Machine Breaking`, `Client Breaking`, `Features`, `Improvements`
  or `Bug fixes`: `* [#N](https://github.com/crypto-org-chain/cronos/pull/N) <PR title>.` Don't touch
  existing entries.
