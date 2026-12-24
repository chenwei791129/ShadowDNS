# Derive backup zone answers from the root zone at query time

ShadowDNS rewrites a backup query name into the root zone, looks it up there, then rewrites the answer back. Loading a copy of the root zone for each backup would spend most of the memory on duplicate records in deployments with many backups. The trade-off is rewriting each backup answer and zone transfer.

A backup zone may supply its own TXT, MX and SRV records because mail and verification records often differ by domain. For the same reason it may supply a CNAME at a name with a label that starts with an underscore, such as a certificate validation record, but not at a wildcard. Everything else comes from the root zone. Loading every CNAME of the backup zones would give up most of the memory savings.

## Consequences

- ShadowDNS always rewrites the owner name. By default, it rewrites names in record data only if they fall within the root zone, leaving third-party targets intact. An alias group can also rewrite the root name in the middle of a target when a third party requires that pattern.
- TXT content is opaque and never rewritten.
- If ShadowDNS cannot rewrite a name in a record, it withholds the record from backup answers and transfers and logs a warning. An empty answer is safer than revealing the root zone. This also applies to new name-bearing record types until ShadowDNS supports them.
- A backup zone inherits the root zone's SOA serial. A root change therefore reaches secondaries of the backup zone, but a change limited to backup overrides does not raise the serial by itself.
