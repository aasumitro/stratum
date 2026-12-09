# 05 · Authentication & Authorization

Stratum never implements its own authentication. Identity is delegated to Supabase Auth; Stratum validates the tokens they issue and layers its own authorization on top.

## Authentication

Users sign in against Supabase and receive a JWT. Every API request carries that token, and the auth middleware validates it against the provider's published **JWKS** (JSON Web Key Set) — Stratum holds no shared secret. Validation pins the accepted signing algorithms (`RS256/384/512`, `ES256/384/512`) to prevent algorithm-confusion attacks, and checks the issuer and audience. The verified claims are injected into the request context; the `sub` claim becomes `auth_sub`, the only identity reference Stratum stores.

**Revocation.** Each token is checked against a Redis blocklist on every request, keyed by `SessionIdentifier(claims)` — Supabase's `session_id` claim, checked first, with `jti` only as a fallback for other JWKS-publishing IdPs. This matters: real Supabase access tokens carry no `jti` claim at all, so a `jti`-only check would silently never match. Signing out everywhere (`POST /me/sessions/revoke-all`) invalidates Supabase's refresh tokens via the Admin API and adds the current session's identifier to the blocklist with a TTL matching the token's remaining life.

## MFA

Multi-factor auth is TOTP-only and handled entirely client-side against Supabase — the backend never touches factors. `POST /me/mfa/sync` re-checks the user's factors via the Admin API and stores an authoritative `mfa_enabled` flag (it never trusts a client-supplied value). Sensitive routes — ownership transfer, plan change, add-on changes, account/organization deletion — require an MFA-verified session, but only for users who have actually enrolled MFA.

Email and password changes work the same way: they happen client-side against Supabase, and Stratum only reacts (a Supabase Database Webhook syncs the new email; a small audit-marker endpoint records the password change).

## Authorization

Once a user is authenticated, three layers decide what they can do:

- **Organization scoping** — the organization middleware resolves the active tenant and rejects non-active ones. (A soft-deleted organization returns 403, not 404, because the record is found but not active. Only a missing organization is 404 and only a non-member 403; if the lookup itself fails, the answer is a retryable 503 `ORGANIZATION_UNAVAILABLE` or `MEMBERSHIP_UNAVAILABLE`.)
- **RBAC** — three built-in roles, `owner > admin > member`, plus custom roles. A custom role is a named set of capabilities from a short grantable list (`auditLog.view`, `billing.view`, `webhooks.view`, `webhooks.manage`). The owner grants it to a member, either on the whole organization or on one webhook endpoint. A custom role only adds to the member's built-in role. Owner-only powers can never be granted. Each gated route names the capabilities it requires (most need one), and middleware checks them against the caller's access, which is cached in Redis for 10 seconds and cleared when a membership, role or grant changes, so a change reaches the API within 10 seconds. The web app picks it up when it refetches the organization. A per-endpoint grant opens only that endpoint's routes. On the frontend, RBAC is UI-only (hiding or locking controls); the backend is always the real gate.
- **Row-level security** — enabled on the `billing`, `organization`, and `notification` schemas at the database level using `FORCE ROW LEVEL SECURITY`. The API runs each operation in a transaction that sets its scope: the organization (`app.organization_id`) for tenant data, or the caller (`app.auth_sub`) for their own memberships, notifications, and preferences. A row outside that scope is invisible, and a write outside it is rejected. Roles split access: `stratum_app` for the API (enforced by RLS), `stratum_worker` for background jobs, `stratum_webhook` for payment webhooks, `stratum_app_unscoped` for the API's organization paths that have no tenant to scope to (authorization lookups, cross-org invite/join) — the last three bypass RLS — and `stratum` (the owner) for migrations.

A few authorization rules worth internalizing: every billing `GET` is visible to any member while every mutation is owner-only; self-service unsuspend only reverses a self-service suspension (a billing hold or a support suspension can't be waved away); and saving an IP allowlist that would lock out the caller is rejected outright.

## Audit

Authorization events are observable: every mutation — and every failed request, including anonymous 401/403s recorded as `actor="anonymous"` — is written to an append-only audit log automatically by middleware, with sensitive fields (passwords, tokens, secrets) redacted from the stored copy while the handler still receives the real body.
