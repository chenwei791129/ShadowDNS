# Do not let client-supplied addresses pass access rules

View selection can use two addresses: the real source of the connection, and the subnet a resolver reports through EDNS Client Subnet (ECS). A public resolver hides the user's location, so ECS improves geographic answers. But any client can send any ECS value. ShadowDNS therefore uses ECS only for geo rules and evaluates access rules against the real source address.

Replacing the source address with the ECS address everywhere would be simpler, but a forged subnet could then select a view meant for an internal network.

## Consequences

- Geo rules steer traffic and do not protect data. A view that must stay private needs an access rule.
- ECS processing is off by default.
- DoH uses the TCP source address and ignores `X-Forwarded-For` and `Forwarded`. Behind a reverse proxy, all clients appear to come from the proxy. Trusting forwarded addresses would require an explicit list of trusted proxies.
- DoH clients can still report a subnet through ECS under the same limits as UDP and TCP.
