# Read BIND configuration tolerantly, but evaluate access rules strictly

ShadowDNS reads an existing `named.conf` so operators can migrate from BIND without rewriting it. BIND supports far more statements than ShadowDNS, so an allowlist of statements to ignore would always be incomplete. ShadowDNS skips well-formed statements it does not recognize and logs them according to their operational impact.

Client matching rules are the exception: skipping a rule can change who sees a view. If a view uses an ACL that is undefined or refers back to itself, ShadowDNS refuses the configuration, as BIND does. It first tried to start anyway and reject every client the broken rule could affect. That depended on how the list was used, and an operator could miss that a misspelled name had closed a view.

## Consequences

- A configuration that starts successfully is not necessarily fully enforced. Operators must review the warnings, especially for access directives ShadowDNS does not implement.
- A broken ACL that no view uses only logs a warning, because it cannot affect access.
- Some mistakes still stop startup: syntax errors, malformed geo rules, geo rules without a GeoIP directory, and supported zones declared outside views when views exist. Continuing would leave the intended view selection unclear.
- Without any declared view, all zones belong to the default view, matching BIND.
