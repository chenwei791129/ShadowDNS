# Use HTTP-01 to obtain short-lived IP certificates for DoH

DoH clients connect to ShadowDNS by IP address, and the certificate must be publicly trusted. Let's Encrypt issues IP certificates only under its short-lived profile, and validates them over HTTP-01 or TLS-ALPN-01, not DNS-01. ShadowDNS uses HTTP-01 and renews certificates itself.

TLS-ALPN-01 needs no second port, but validation requests come from addresses that cannot be listed in advance. Port 443 would have to be open to the Internet. With HTTP-01, only port 80 needs public access, so a firewall can restrict DoH to known clients.

## Consequences

- Port 80 must be publicly reachable. It answers only requests for an active challenge and drops every other connection without a response.
- Certificates last about six days, so renewal is routine. Monitor expiry: prolonged renewal failures interrupt DoH.
- The ACME account key is kept on disk, so restarts reuse the same account instead of exhausting the registration limit. A damaged key file is reported, not silently replaced.
- A challenge exists only in the process that requested it. Behind a load balancer, validation must reach that same instance.
