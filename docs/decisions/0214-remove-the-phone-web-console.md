# 0214 - The phone web console goes

Date: 2026-12-13
Status: Built. The owner approved it as item 2 of Tier 0 of the audit's removal plan on 2026-12-12.

## Context

Decision 0006 planned one owner surface for the terminal and the phone. Decision 0122 made a web console on the connected apps listener and called it the phone app. It grew a second set of pages, templates, static files, pairing routes and a Tailscale sign-in door. It also kept an `owner_app` kind of connected app alive only for that console.

The owner reads the network in the TUI. The public listener is still needed for Cursor's OAuth MCP path (`kind='bot'`, `/mcp`, `/oauth/*`) and for `apps.public.on/off/url/restore`.

## Decision

The phone web console and phone pairing are removed. That removes:

- `internal/phone/`, its templates, static files, manifest and icon;
- `gateway/phone_auth.go`, `gateway/phone_pairing.go` and `gateway/phone_tailnet.go`;
- the `/`, `/phone/status`, `/events`, `/action`, `/session/{id}`, `/sessions`, `/graph`, `/changes`, `/messages` and `/static/` routes on the apps listener;
- owner-app approval, the `kind` argument on `apps.approve` and `app_ask`, and the phone cookie and token purpose;
- the `phone` origin label, the phone branches of the TUI Connected apps screen, the CTO brief line and the phone only docs.

## What stays

- Cursor's OAuth MCP path: dynamic client registration, owner approval as a bot, `/mcp` and `/oauth/*`.
- The public listener and `apps.public.on/off/url/restore`, including Funnel and the owner's own Tailscale node.
- Connected apps in the TUI for bots and their shared MCP server grants.

## Upgrade

No migration is needed. Phone rows in `apps` and `app_tokens` stay in old databases and do nothing: no route reads a phone token and an `owner_app` row cannot pass the bot check on `/mcp`. A new owner app cannot be created.
