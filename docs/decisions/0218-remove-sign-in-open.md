# 0218 - CLI sign-in asks and sign_in_open go

Date: 2026-12-13
Status: Built. The owner approved it as item 3 of Tier 0 of the audit's removal plan on 2026-12-12. It supersedes the sign-in part of decision 0132 and decision 0196.

## Context

Decision 0132 added sign-in asks. When a quota reading said a CLI needed the owner's login, the machine raised an ask. The owner opened it in the TUI, and the login ran in a pane on the machine the ask named. Decision 0196 later replaced the Desk ask with one message to the chief of staff and an owner-gated `cto_op` `sign_in_open {machine, provider, owner_words}`. That path grew a provider allowlist, a prepare frame, an encrypted token transfer, a second import command and a pane watch.

The owner reads quotas in the TUI. A login that is missing shows in the quota row. He can run his CLI's own login on the machine that needs it. The extra path carried an argv allowlist and a credential relay for one provider, and no caller needed it.

## Decision

The whole feature is removed:

- `internal/protocol/signin.go`, `internal/daemon/signin.go` and `internal/gateway/signin.go`, with their tests;
- the operator methods `sign_in_open` and `sign_in_complete`, and the CTO operations `sign_in_raise` and `sign_in_open`;
- the frames `signin.owner_open`, `node.sign_in_prepare`, `node.sign_in_import`, `sign_in.raise` and `sign_in.close`, and the `query.sign_in_transfer` relay;
- the ask and pane state in the daemon, the TUI handover of a sign-in pane, and the `sign_in_ask_id` fields on `UIRequest` and `EnterPlan`;
- the CTO brief line, the CTO skill line, the tool catalog entry and the docs.

`protocol.IsNetworkError` stays. The quota reader still uses it to tell a bl network failure from a CLI error.

## What stays

Quota rows keep bl's own error text, so a missing login still shows in the TUI. The Alibaba reading and the network failure message are unchanged. Harness sign-in probes, the OAuth app consent flow and macOS code signing are other features and stay.

## Upgrade

No migration is needed. The feature stored no table. Its messages to the chief of staff were ordinary `messages` rows and stay as history.
