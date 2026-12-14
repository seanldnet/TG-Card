# TG-Card security audit — phase one

Audit date: 2026-12-14  
Repository baseline: `main@d8c0484e1a58b410491e867de16f176a9bb492cf`  
Scope: payment-provider identity, TRC20 transfer ownership, wallet/order reconciliation boundaries, Telegram multi-step delivery recovery, Go dependency vulnerabilities.

## Resolved findings

| Finding | Resolution | Evidence |
|---|---|---|
| Reachable Go standard-library and `golang.org/x/net` vulnerabilities | Upgrade CI/security/Docker Go toolchain to Go 1.26.12 and x/net to v0.64.0 | PR #187 merged; govulncheck passed |
| Provider trade IDs were globally unique despite independent merchant namespaces | Enforce uniqueness on `(provider, provider_trade_id)` | PR #185 merged; cross-provider duplicate-ID regression test |
| An uncertain file-card order could be claimed with incomplete step evidence | Require exactly `file` and `card_message`; each must be `succeeded` or `failed` | PR #186 merged; missing/unverified-step regression tests |
| Automatic TRC20 classification could overwrite a review transfer's order association | Permit classification only when unassigned or already assigned to the same order | PR #189 merged; ownership and unpaid-order regression test |

All four PRs passed PR-level Go Backend CI (backup/restore integration, gofmt, go vet, full tests and static build), Admin Frontend CI and Security Scan before merge. Main post-merge CI and image publication are tracked separately in GitHub Actions.

## Invariants now enforced

1. A hosted payment intent is bound to one immutable provider for its order lifecycle.
2. Provider trade IDs are unique within each provider namespace.
3. A TRC20 transaction cannot be reassigned between orders or between an order and a wallet recharge.
4. A `delivery_uncertain` `file_card` order cannot be reclaimed unless both expected step records exist and each has an explicit manual/remote outcome of `succeeded` or `failed`.
5. Telegram delivery remains at-least-once. Ambiguous remote acceptance requires manual verification; no database lease can manufacture Telegram exactly-once semantics.

## Known operational limits — not represented as completed capabilities

- The TRC20 watcher uses a bounded two-hour lookback and caps a scan at 25 pages (5,000 records). Reaching the cap is logged; a persistent scan cursor/deep backfill and explicit missed-range reconciliation remain future improvements.
- The current TRON confirmation gate is TronGrid `only_confirmed=true`; a configurable additional N-confirmation policy is not implemented.
- Unmatched, underpaid, overpaid, expired and ambiguous transfers are not automatically refunded or credited. They require reconciliation; no wallet signing, sweeping, withdrawal or refund automation is provided.
- A late payment to an expired order requires operator verification and a note. A transfer detected after expiry is not silently credited.
- Telegram `sendMessage`/document sends do not expose a general idempotency key. The delivery model remains at-least-once and uncertain outcomes stay quarantined.
- Real merchant collection, public callback reachability, live chain deposits, production PostgreSQL concurrency and Telegram end-to-end delivery require acceptance in the target deployment environment. CI and GHCR publication are not production acceptance.

## Validation policy

- Do not downgrade or disable the vulnerability scan to obtain a green build.
- Do not auto-credit or auto-refund ambiguous transfers.
- Do not retry uncertain Telegram side effects without explicit remote-outcome verification.
- Keep this document and `docs/PROJECT_STATUS.md`, `docs/ROADMAP.md`, `docs/CHANGELOG.md` aligned with the merged code and actual workflow results.
