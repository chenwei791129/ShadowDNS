# Derive backup zone answers from the root zone at query time

ShadowDNS rewrites a backup query name into the root zone, looks it up there, then rewrites the answer back. Loading a copy of the root zone for each backup would spend most of the memory on duplicate records in deployments with many backups. The trade-off is rewriting each backup answer and zone transfer.

A backup zone may supply its own TXT, MX and SRV records because mail and verification records often differ by domain. For the same reason it may supply a CNAME at a name with a label that starts with an underscore, such as a certificate validation record, but not at a wildcard. If both zones have address or CNAME records at the same name and they differ after the rewrite, the operator meant them to differ, so the backup zone's are used. The same applies to a name that only the backup zone file contains, if it leads to other addresses or another external name than the root zone's answer. Names that a wildcard's CNAME chain passes through are loaded too, because the wildcard depends on them. Everything else comes from the root zone. That includes the other names that lead to the same place: there can be millions of them, and loading them would give up most of the memory savings. The price is that their answers can lack a CNAME.

## Consequences

- ShadowDNS always rewrites the owner name. By default, it rewrites names in record data only if they fall within the root zone, leaving third-party targets intact. An alias group can also rewrite the root name in the middle of a target when a third party requires that pattern.
- TXT content is opaque and never rewritten.
- If ShadowDNS cannot rewrite a name in a record, it withholds the record from backup answers and transfers and logs a warning. An empty answer is safer than revealing the root zone. This also applies to new name-bearing record types until ShadowDNS supports them.
- A backup zone inherits the root zone's SOA serial. A root change therefore reaches secondaries of the backup zone, but a change limited to backup overrides does not raise the serial by itself.
- A backup zone file that is not updated together with the root zone file keeps its old addresses and CNAMEs.
- Which records of a backup zone are loaded depends on its root zone, so a reload that changes a root zone also parses its backup zones again.
