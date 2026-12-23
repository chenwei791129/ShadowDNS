# Apply a reload completely or not at all, and share unchanged zones

ShadowDNS prepares the new configuration, zones, GeoIP databases, rate limiter and query log before replacing the running state. If any step fails, the old state stays in service. A partial reload would leave a combination no configuration file describes.

Building a full second copy of every zone would roughly double zone memory during a reload. Zones whose files have not changed are therefore shared between the old and new state. By default, a change is detected from file size and a content hash, because deployment tools can rewrite a file while preserving its modification time.

## Consequences

- A loaded zone must never be modified, since both states and in-flight queries may be reading it.
- By default, each reload reads every zone file but misses changes confined to included files. When modification times are reliable, `--reload-verify=size` avoids reading file contents to check for changes. `--reload-verify=none` reparses everything.
- ShadowDNS never explicitly closes a replaced GeoIP database. Unmapping the file while a query is reading it would crash the process. The database is reclaimed once nothing refers to it, so old and new databases can coexist for a while.
- Listening addresses and DoH listener settings are not changed by a reload. ShadowDNS reports the difference and applies it after a restart.
- A successful reload resets rate-limit accounting and clears ephemeral records. A failed one does neither.
