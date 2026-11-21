# Sticky Chat quota failover

Sticky quota failover is disabled by default. Enable it for the lifetime of a
Bifrost process with:

```sh
BIFROST_ENABLE_STICKY_KEY_QUOTA_FAILOVER=true
```

Bootstrap rejects a non-boolean value before loading Bifrost configuration.
The flag is read at startup and is not changed by configuration reloads or
request headers.

The feature applies to unary and streaming Chat requests that carry an active
session ID, use Bifrost's native session affinity, have a self-contained typed
Chat payload, and have at least two eligible keys for the primary provider and
model. A quota or rate-limit failure can select another key only when the
request has configured retry budget remaining. The pool filter still controls
which keys may be selected. After a successful move, the process-local
conditional write keeps the winning key in a separate namespace from native
session affinity.

The request stays on the existing selection path when affinity is switched off
with `x-bf-session-affinity: false`, when a custom affinity implementation is
configured, or when the KV store is absent, delegated, or lacks process-local
conditional writes. Caller-pinned keys, direct keys, raw bodies, fallback
routes, Responses requests, and opaque Chat state such as reasoning, remote
files, MCP tools, provider-specific parameters, Azure context, or generated
images do not enter sticky quota migration. Existing permanent credential
failure walks remain available.

This guarantee is process-local. It does not coordinate quota migration across
multiple Bifrost processes.
