# Explicit Blog/CV owner link to OneAPI root

This is a source-only staged operator procedure. It preserves one independently
verified historical Blog user identity as the canonical SSO identity of the
existing OneAPI `root` username. It is not an account merger, password reset,
login alias, or automatic whole-store cutover.

## Preconditions

- Preserve the existing legacy SSO UID and Blog author ObjectID, and independently
  verify that UID is already in the actual CV owner allowlist. Verify the expected
  root UUID through an authorized identity source. Do not infer an association
  from matching email, display name or possession of an API key.
- This explicit case requires a separate existing ordinary-role OneAPI account
  for the legacy email. That SQL user remains separate and unchanged: its email,
  role, password, tokens, quota, balance and identity are not transferred. The
  root role, password, token rows and all other OneAPI account data are likewise
  unchanged. The root uses its existing OneAPI authentication.
- The tool never reads or imports legacy password hashes, TOTP, passkeys or OIDC
  credentials. Re-enroll additional authentication methods separately after
  authorized root sign-in if needed. Do not use the old email/password to log in
  to root.
- Use the existing independently authorized DB connection mechanism, and keep
  credential values out of the command line, logs and reports. For initial
  preflight use a read-only role for the exact projected metadata.

## Targeted preflight (default, no schema mutation)

The `migrate sso-root-link` command is an operator tool separate from the
general email-matching `migrate sso-oneapi` command. Supply all six exact
assertions using the actual independently verified values; the following are
placeholders, not credentials:

```sh
graphql migrate sso-root-link --config= \
  --legacy-account '<normalized historical account>' \
  --target-username root \
  --expected-root-uuid '<verified OneAPI root UUID>' \
  --expected-legacy-uid '<verified historical SSO UID>' \
  --expected-blog-object-id '<verified historical Blog ObjectID>' \
  --expected-cv-owner-uid '<existing CV allowlist UID>'
```

The targeted Mongo query returns at most two matching rows and projects only
account, UID, author ID and active status. SQL checks the exact two relevant
accounts and collision keys in a read-only transaction, selecting no credential
fields. Output is booleans and aggregate counts only. No missing UID is
generated. Missing SSO schema is reported without preparing it.

The other legacy-account aggregate is deliberately conservative: every other
row is *unverified by this targeted operation*, even if a different tool may
have linked it. No unrelated identities or credentials are enumerated here.
If there are other rows, the whole-store identity coverage flag remains false;
perform an independently approved mapping/coverage audit before switching
authority. Do not mistake the targeted plan or its successful apply for global
readiness.

## Schema and single-link stages

1. Obtain separately authorized, encrypted, verified recovery for relevant SQL
   and legacy Mongo state; prove restoration before the first live write.
2. Run the same targeted command with `--prepare-schema` explicitly to invoke
   the existing SSO-owned schema preparation (no user link) and recheck the
   plan. Run it separately from apply. Review schema/index and DB privileges.
3. Verify the historical identity remains active, and arrange a real bounded
   legacy identity mutation freeze. The same tool with `--apply
   --quiesced-until '<RFC3339 UTC verified freeze deadline>'` requires a future
   deadline no more than five minutes away. It rechecks the exact legacy row
   before application, then rereads/latches root identity and checks all collision
   keys inside a serializable SQL transaction before inserting exactly one side
   table row. Replay of an identical existing link is successful; a conflicting
   link, disabled/demoted root, wrong UUID or conflicting author key fails closed.
   Independently verify the resulting identity mapping after commit.
4. Leave the ordinary SSO store selector unchanged during all these stages.
   Separate lower-privilege email accounts continue to own only their own SQL
   identity. The general migration command matches legacy identities by email;
   do not run its apply blindly. A reviewed mapping plan must explicitly handle
   the root exception and every other legacy account. The general dry-run no
   longer auto-prepares schema, but still scans legacy rows and is not a
   targeted operator read.

## Full authority switch is a separate release gate

The targeted link alone is insufficient. In this source version, ordinary
login JWTs carry an optional issuer-signed `auth_store` claim. Successful
credential authentication assigns the actual store, and OneAPI root admission
requires both a verified ordinary EdDSA SSO token and `auth_store=oneapi`
with the resolved canonical UID. Old ordinary tokens without provenance (or
signed for Mongo) do not gain OneAPI root authority just because the UID is
preserved. Non-root and Mongo paths retain prior behavior. Ordinary code
issuance/redemption and named-key list/select share the same live authority
check. Redemption never re-signs or upgrades the original token. Pending
GitHub binds also include store provenance and a legacy-started bind cannot
complete against OneAPI root. Scoped API-key grants use their independent
issuer and key identity; the ordinary-root check does not change them.
This is store provenance, not a monotonic session epoch: it is suitable for
the first switch from Mongo, but a later rollback/re-switch or an installation
which previously issued OneAPI-root tokens needs an explicit targeted
invalidation/epoch strategy so previously issued OneAPI tokens cannot revive.

Before a selector change:
- Qualify the deployed issuer's root provenance guard for all fresh supported
  authentication paths and actual consumers. CV verifies live WhoAmI and the
  owner UID; YT ordinary sessions also call WhoAmI (scoped sessions separately
  introspect the key). Blog writes/WhoAmI and ordinary SSO named-key operations
  use the shared live check. The GPTChat ownership gateway and Ramjet private
  owner routes document live WhoAmI distinct from model/API keys. MCP raw-key
  authorization is independent; it must stay so.
- Accounting uses local EdDSA validation for external JWT identity and then its
  own local session. Inventory any still-permitted direct bearer admission,
  cached/local sessions and other offline consumers before the selector flip.
  Existing same-UID local data ownership is not equivalent to OneAPI root
  privilege, but a consumer that grants migrated root privileges on a stale
  legacy JWT needs explicit targeted invalidation or live revalidation. Do not
  claim globally revoked sessions from the central guard. Verify all callbacks,
  pending credential setup flows, and required root-specific local sessions;
  if a flow can bypass live validation, fix or drain it before cutover. Do not
  rotate the global signing key or invalidate unrelated sessions without a
  separate coordinated rollout.
- Account for every other legacy row, with independently verified nonconflicting
  mappings and migration of intended security factors. The root mapping
  exception must not be overwritten by a bulk email-matching import.
- Verify the existing OneAPI schema, production connection permissions, backup
  and restore, frozen mutations, and exact source/image plus health before
  selecting the OneAPI backend.
- Native synthetic acceptance must prove a new root sign-in resolves the old
  UID and historical Blog author ID; Blog edit permission and CV authenticated
  owner checks pass; separate normal OneAPI email identity cannot read or edit
  the owner's protected data; old legacy tokens cannot select/manage root keys;
  logout/revocation and API-key isolation remain sound.
- Release only after authorized live account confirmation with no sensitive
  data in logs. Validate both fresh root and separate ordinary account behavior.

Rollback before switching can leave a staged side-table mapping inert under
Mongo authority. Any removal after staging requires checking the exact link
has not changed or acquired dependent writes. After enabling SQL authority and
accepting mutations, do not simply flip back to Mongo; freeze and reconcile
new authoritative writes with verified recovery and reviewed rollback.
