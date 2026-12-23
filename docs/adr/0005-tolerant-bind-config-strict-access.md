# Read BIND configuration tolerantly, but evaluate access rules strictly

ShadowDNS reads an existing `named.conf` so operators can migrate from BIND without rewriting it. BIND supports far more statements than ShadowDNS, so an allowlist of statements to ignore would always be incomplete. ShadowDNS skips well-formed statements it does not recognize and logs them according to their operational impact.

Client matching rules are the exception: skipping a rule can change who sees a view. A rule that cannot be evaluated must never widen access. For example, a missing ACL in `! blocked; any;` must reject clients who reach the exclusion. Otherwise, the following `any` would admit everyone.

## Consequences

- A configuration that starts successfully is not necessarily fully enforced. Operators must review the warnings, especially for access directives ShadowDNS does not implement.
- A list that admits clients must accept only those it certainly matches. A list used as an exclusion must cover everyone it might match. Each negation swaps these roles.
- Some mistakes still stop startup: syntax errors, malformed geo rules, geo rules without a GeoIP directory, and supported zones declared outside views when views exist. Continuing would leave the intended view selection unclear.
- Without any declared view, all zones belong to the default view, matching BIND.
