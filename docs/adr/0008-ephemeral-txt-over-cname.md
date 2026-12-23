# Let ephemeral TXT records override a CNAME

ACME DNS-01 validation is often delegated by pointing `_acme-challenge` at another provider with a CNAME. Under RFC 1034 §3.6.2, a TXT query at that name follows the CNAME, so a TXT record written through the ephemeral API would never be seen. ShadowDNS deliberately departs from the RFC here: a live ephemeral TXT record answers before the CNAME is followed.

Adding the TXT record to the zone file would also work, but requires an edit and a reload for every challenge. The override lasts only as long as the ephemeral record. It needs no opt-in setting because the API depends on it for this main use case.

## Consequences

- Only TXT queries are affected. Answers to all other queries stay the same.
- An exact TXT record in the zone still wins over an ephemeral record.
- Until the ephemeral record expires or is deleted, TXT and CNAME answers for the same name are inconsistent under the RFC. Standard behavior returns immediately afterward.
- Root zones and backup zones behave the same way.
