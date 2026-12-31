# SSO API key display

The existing ordinary-SSO named-key list responds with its verified UID and the
same non-secret token IDs, names and availability. The SSO browser can remember
a preferred key and optional alias scoped to that verified UID and token UUID.
The preference is browser-local only, does not rename the authoritative OneAPI
token, does not synchronize across devices, and does not switch an already
issued client session. Selecting a key at a client's SSO handoff still uses the
existing owner-checked select route.

The existing scoped introspection response may additionally contain `key_name`
from the current authorized token's display-name column. The value is optional,
freshly resolved on introspection, and is not persisted in grants or JWTs.
No raw key is selected for this metadata or returned. There is no separate
stored masked-prefix/suffix column, so the browser shows a labeled suffix of
the **token ID**, not a prefix/suffix of the key secret. Clients may instead
derive a display fingerprint from that verified token ID. Key-origin scoped
credentials still cannot list or select other keys, and the existing owner,
client, expiration, revocation and quota checks are unchanged.
