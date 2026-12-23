# Read BIND configuration tolerantly, but evaluate access rules strictly

ShadowDNS reads an existing `named.conf` so operators can migrate from BIND without rewriting it. BIND supports far more statements than ShadowDNS, so an allowlist of statements to ignore would always be incomplete. ShadowDNS skips well-formed statements it does not recognize and logs them according to their operational impact.

Client matching rules are the exception: skipping a rule can change who sees a view. A rule that cannot be evaluated never matches. If the rule is an exclusion, evaluation stops there and the client is rejected. Otherwise, a later `any` could admit everyone.

## Consequences

- A configuration that starts successfully is not necessarily fully enforced. Operators must review the warnings, especially for access directives ShadowDNS does not implement.
- An unknown rule or an unresolvable exclusion makes a view harder to reach, not easier. This holds only within one list. A broken rule inside a list that is itself used as an exclusion, such as a negated ACL or nested group, can shrink the exclusion and admit more clients.
- Some mistakes still stop startup: syntax errors, malformed geo rules, geo rules without a GeoIP directory, and supported zones declared outside views when views exist. Continuing would leave the intended view selection unclear.
- Without any declared view, all zones belong to the default view, matching BIND.
